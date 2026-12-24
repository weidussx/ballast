#!/bin/sh
# usage: scripts/build-release-binaries.sh <version> <commit>
#
# Cross-compiles ./cmd/ballast for linux/amd64 and linux/arm64 into
# dist/linux-<arch>/ballast, which Dockerfile.prebuilt packages into one
# multi-arch image. Compiling here rather than inside docker buildx means the
# arm64 binary needs no emulation.
#
# Static binaries (CGO_ENABLED=0) with paths trimmed and symbols stripped;
# <version> and <commit> are stamped into internal/version.
#
# No CA bundle is built or copied into the image: Ballast only talks to the
# in-cluster API server, and client-go trusts that through the service account
# CA (/var/run/secrets/kubernetes.io/serviceaccount/ca.crt), not the system
# trust store. The webhook serves a certificate the controller issues itself.
#
# Env: DIST_DIR (default dist), RELEASE_ARCHES (default "amd64 arm64").
#
# `go mod verify` checks every module directory and zip in the build list
# against the recorded hash, and `go build` with -mod=readonly checks go.sum.
set -eu

if [ "$#" -ne 2 ]; then
  echo "usage: scripts/build-release-binaries.sh <version> <commit>" >&2
  exit 2
fi
version="$1"
commit="$2"
# The values go into -ldflags -X unquoted; refuse anything that would split.
for value in "$version" "$commit"; do
  case "$value" in
    '' | *[!A-Za-z0-9._+-]*)
      echo "ERROR: version and commit may only contain letters, digits and ._+- (got '$value')" >&2
      exit 2
      ;;
  esac
done

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
dist_dir="${DIST_DIR:-$repo_root/dist}"
arches="${RELEASE_ARCHES:-amd64 arm64}"
version_pkg="github.com/weidussx/ballast/internal/version"
ldflags="-s -w -X ${version_pkg}.Version=${version} -X ${version_pkg}.Commit=${commit}"

CGO_ENABLED=0
GOWORK=off
GOFLAGS=-mod=readonly
export CGO_ENABLED GOWORK GOFLAGS

cd "$repo_root"
go version
echo "GOCACHE=$(go env GOCACHE) GOMODCACHE=$(go env GOMODCACHE)"
go mod verify
for arch in $arches; do
  echo "Compiling ballast $version ($commit) for linux/$arch"
  started="$(date +%s)"
  mkdir -p "$dist_dir/linux-$arch"
  GOOS=linux GOARCH="$arch" go build \
    -trimpath \
    -buildvcs=false \
    -ldflags="$ldflags" \
    -o "$dist_dir/linux-$arch/ballast" \
    ./cmd/ballast
  echo "Compiled linux/$arch in $(($(date +%s) - started))s"
done
ls -l "$dist_dir"/linux-*/ballast

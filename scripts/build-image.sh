#!/bin/sh
# Build a local or multi-platform Ballast image. For a registry push, log in
# with Docker first, then set PUSH=1 and IMAGE_REPOSITORY.
set -eu

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$repo_root"

version="${VERSION:-dev}"
commit="${COMMIT:-$(git rev-parse HEAD 2>/dev/null || echo unknown)}"
image_repository="${IMAGE_REPOSITORY:-ghcr.io/weidussx/ballast}"
image_tag="${IMAGE_TAG:-$version}"
image="${IMAGE:-$image_repository:$image_tag}"
platforms="${PLATFORMS:-linux/$(go env GOARCH)}"
push="${PUSH:-0}"

case "$push" in
  0 | 1) ;;
  *) echo "ERROR: PUSH must be 0 or 1 (got '$push')" >&2; exit 2 ;;
esac
if ! printf '%s\n' "$commit" | grep -Eq '^[A-Za-z0-9._+-]+$'; then
  echo "ERROR: COMMIT contains unsupported characters" >&2
  exit 2
fi

sh scripts/build-release-binaries.sh "$image_tag" "$commit"

buildkit_image="moby/buildkit:v0.34.2@sha256:c5f8862f52499773af85bc07695b2379ef08e8002352b0df2c4864c91d78dabe"
builder="ballast-$$"
cleanup() {
  docker buildx rm "$builder" >/dev/null 2>&1 || true
}
trap cleanup EXIT HUP INT TERM

docker buildx create --name "$builder" --driver docker-container --driver-opt "image=$buildkit_image"
docker buildx inspect --bootstrap "$builder"

set -- docker buildx build \
  --builder "$builder" \
  --platform "$platforms" \
  --file Dockerfile.prebuilt \
  --build-arg "VERSION=$image_tag" \
  --build-arg "COMMIT=$commit" \
  --provenance=mode=min \
  --sbom=true \
  --tag "$image"
if [ "$push" = 1 ]; then
  set -- "$@" --push
else
  set -- "$@" --load
fi
"$@" .

echo "Built $image for $platforms"

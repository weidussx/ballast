#!/bin/sh
# Print KUBEBUILDER_ASSETS for the Kubernetes version pinned in the Makefile.
# The setup-envtest tool downloads upstream controller-tools release assets.
set -eu

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
# shellcheck source=scripts/lib.sh
. "$repo_root/scripts/lib.sh"

k8s_version="${ENVTEST_K8S_VERSION:-$(makefile_var ENVTEST_K8S_VERSION)}"
bin_dir="${ENVTEST_BIN_DIR:-$repo_root/bin/envtest}"
mkdir -p "$bin_dir"

if [ -n "${SETUP_ENVTEST:-}" ]; then
  # A path, possibly with arguments; split on spaces on purpose.
  # shellcheck disable=SC2086
  set -- $SETUP_ENVTEST
else
  set -- go run "sigs.k8s.io/controller-runtime/tools/setup-envtest@$(makefile_var SETUP_ENVTEST_VERSION)"
fi

if assets="$("$@" use -i "$k8s_version" --bin-dir "$bin_dir" -p path 2>/dev/null)" && [ -n "$assets" ]; then
  printf '%s\n' "$assets"
  exit 0
fi

echo "envtest $k8s_version is not in $bin_dir; downloading it" >&2
if [ -n "${ENVTEST_INDEX_URL:-}" ]; then
  set -- "$@" --index "$ENVTEST_INDEX_URL"
fi
assets="$("$@" use "$k8s_version" --bin-dir "$bin_dir" -p path)"
if [ -z "$assets" ] || [ ! -x "$assets/kube-apiserver" ]; then
  echo "ERROR: setup-envtest did not produce kube-apiserver for $k8s_version (got '$assets')" >&2
  exit 1
fi
printf '%s\n' "$assets"

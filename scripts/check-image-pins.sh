#!/bin/sh
# Require every base and BuildKit image used for builds to be pinned by digest.
set -eu

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$repo_root"

refs="$(
  sed -n -E 's/^FROM[[:space:]]+(--platform=[^[:space:]]+[[:space:]]+)?([^[:space:]]+).*/\2/p' Dockerfile Dockerfile.prebuilt
  sed -n -E 's/^buildkit_image="([^"]+)"/\1/p' scripts/build-image.sh
)"

status=0
count=0
for ref in $refs; do
  count=$((count + 1))
  if printf '%s\n' "$ref" | grep -Eq '^[^@[:space:]]+:[^@:/[:space:]]+@sha256:[0-9a-f]{64}$'; then
    echo "pinned: $ref"
  else
    echo "ERROR: image not pinned as <image>:<tag>@sha256:<digest>: $ref" >&2
    status=1
  fi
done
if [ "$count" -lt 4 ]; then
  echo "ERROR: expected builder, runtime, prebuilt runtime and BuildKit image pins; found $count" >&2
  status=1
fi

builder="$(sed -n -E 's/^FROM[[:space:]]+(--platform=[^[:space:]]+[[:space:]]+)?([^[:space:]]+)[[:space:]]+AS[[:space:]]+builder.*/\2/p' Dockerfile | head -n 1)"
if [ -z "$builder" ]; then
  echo "ERROR: no pinned builder image found in Dockerfile" >&2
  status=1
fi

runtime="$(sed -n -E 's/^FROM[[:space:]]+([^[:space:]]+)[[:space:]]*$/\1/p' Dockerfile | tail -n 1)"
prebuilt="$(sed -n -E 's/^FROM[[:space:]]+([^[:space:]]+)[[:space:]]*$/\1/p' Dockerfile.prebuilt | tail -n 1)"
if [ -z "$runtime" ] || [ "$runtime" != "$prebuilt" ]; then
  echo "ERROR: Dockerfile and Dockerfile.prebuilt must use the same runtime image" >&2
  status=1
fi

exit "$status"

#!/bin/sh
# Run repository checks using tool versions pinned in the Makefile.
set -eu

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$repo_root"

phase_started="$(date +%s)"
phase() {
  now="$(date +%s)"
  echo "--- (previous phase took $((now - phase_started))s) $1"
  phase_started="$now"
}

phase "image digest pins"
sh scripts/check-image-pins.sh

phase "go mod tidy -diff"
go mod tidy -diff

phase "go vet"
go vet ./...

phase "golangci-lint"
make lint
phase "done"

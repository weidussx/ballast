#!/bin/sh
# Run unit and envtest suites with coverage. Set up-envtest through the
# Makefile-pinned tool version and Kubernetes version.
set -eu

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$repo_root"

KUBEBUILDER_ASSETS="$(sh scripts/envtest-assets.sh)"
BALLAST_REQUIRE_ENVTEST=1
export KUBEBUILDER_ASSETS BALLAST_REQUIRE_ENVTEST
echo "KUBEBUILDER_ASSETS=$KUBEBUILDER_ASSETS"
"$KUBEBUILDER_ASSETS/kube-apiserver" --version

go test ./... -coverprofile=coverage.out -covermode=atomic
go tool cover -func=coverage.out | tail -n 1

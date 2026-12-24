#!/bin/sh
# `make helm-lint` and automated checks: lint charts/ballast and
# renders it with 1, 2 and 3 replicas (the PodDisruptionBudget and leader
# election settings change with the replica count). The chart requires
# image.tag, so every call sets it. Rendered manifests go to helm-rendered/
# for review.
#
# HELM_KUBE_VERSION (default 1.36.0) is the cluster version helm template
# assumes; the chart's kubeVersion constraint is checked against it.
set -eu

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
chart="${CHART_DIR:-$repo_root/charts/ballast}"
kube_version="${HELM_KUBE_VERSION:-1.36.0}"
out_dir="${HELM_RENDER_DIR:-$repo_root/helm-rendered}"

helm version --short

echo "--- helm lint"
helm lint "$chart" --strict --set image.tag=ci

rm -rf "$out_dir"
mkdir -p "$out_dir"
for replicas in 1 2 3; do
  echo "--- helm template replicaCount=$replicas"
  helm lint "$chart" --strict --set image.tag=ci --set "replicaCount=$replicas" >/dev/null
  helm template ballast "$chart" \
    --namespace ballast \
    --kube-version "$kube_version" \
    --set image.tag=ci \
    --set "replicaCount=$replicas" \
    > "$out_dir/replicas-$replicas.yaml"
  printf 'rendered %s (%s documents)\n' "$out_dir/replicas-$replicas.yaml" \
    "$(grep -c '^kind:' "$out_dir/replicas-$replicas.yaml")"
done

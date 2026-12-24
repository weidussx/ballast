# ballast

Helm chart for Ballast, a controller plus mutating webhook that keeps a floor of
On-Demand Pods per Deployment on clusters that mix Spot and On-Demand capacity.

The webhook adds the scheduling gate `ballast.io/capacity` to new Pods of
opted-in Deployments; the Lease leader releases them with On-Demand or Spot node
affinity. Every replica serves the webhook. The webhook uses `failurePolicy: Ignore`,
so if Ballast is down Pods are admitted ungated.

## Install

```sh
helm upgrade --install ballast charts/ballast \
  --namespace kube-system \
  --set image.repository=ghcr.io/weidussx/ballast \
  --set image.tag=<tag>
```

`image.tag` is required. Requires Kubernetes 1.31 or newer (webhook `matchConditions`,
PDB `unhealthyPodEvictionPolicy`, ValidatingAdmissionPolicy).

Set `image.repository` to the Ballast image in your registry and make sure the cluster
can pull it. Use `imagePullSecrets` if the registry requires authentication.

## Resource names

All names derive from `fullnameOverride` (default `ballast`, independent of the release
name because several resources are cluster-scoped). The chart passes each name to the
binary as a flag, so they always match.

| Resource | Default name | Flag |
|---|---|---|
| Deployment, ServiceAccount, ClusterRole(Binding), Role(Binding), PDB | `ballast` | |
| MutatingWebhookConfiguration | `ballast` | `--webhook-config-name` |
| Webhook Service (port 443 -> 9443) | `ballast-webhook` | `--webhook-service-name` |
| Metrics Service (port 8080, HTTPS when `metrics.secure`) | `ballast-metrics` | |
| ClusterRole allowing GET `/metrics` (when `metrics.secure`) | `ballast-metrics-reader` | |
| ValidatingAdmissionPolicy + Binding, one per resource Ballast writes | `ballast-pods`, `ballast-leases` (plus `ballast-secrets`, `ballast-webhook-config` in `self-managed` TLS mode) | |
| NetworkPolicy | `ballast` | |
| Lease (created by the controller) | `ballast-leader` | `--leader-election-id` |
| Serving cert Secret (created by the controller in `self-managed` TLS mode) | `ballast-webhook-cert` | `--cert-secret-name` |

In the default `self-managed` TLS mode, the chart does not create the Secret or set `caBundle`.
The controller generates a self-signed CA, stores it in the Secret and patches the
MutatingWebhookConfiguration on start and every 30 s. Set `webhook.tls.mode=external` with
`webhook.tls.secretName` (and optionally `webhook.tls.webhookAnnotations`, e.g. for cert-manager)
to mount an externally managed TLS Secret at `/etc/ballast/tls` (`--cert-dir`) and omit Secret and
MutatingWebhookConfiguration write RBAC.

## Argo CD

Because the controller owns `caBundle`, add this to the Application:

```yaml
spec:
  ignoreDifferences:
    - group: admissionregistration.k8s.io
      kind: MutatingWebhookConfiguration
      name: ballast
      jsonPointers:
        - /webhooks/0/clientConfig/caBundle
  syncPolicy:
    syncOptions:
      - RespectIgnoreDifferences=true
```

## Opting a Deployment in

Annotate the Pod template (`spec.template.metadata.annotations`):

```yaml
ballast.io/on-demand: "2"          # required: count, or "30%" of spec.replicas (rounded up)
ballast.io/others: spot-preferred  # optional: spot-preferred (default) | spot-only
```

## Values

| Key | Type | Default | Description |
|---|---|---|---|
| `nameOverride` | string | `""` | Overrides the `app.kubernetes.io/name` label value, which the webhook objectSelector uses to skip Ballast's own Pods. |
| `fullnameOverride` | string | `""` | Base name for all resources (default `ballast`). Only change it to run a second copy side by side. |
| `replicaCount` | int | `2` | Replicas. 1, 2 and 3 are supported. Leader election is always on. |
| `image.repository` | string | `ghcr.io/weidussx/ballast` | Image repository. |
| `image.tag` | string | `""` | **Required.** Image tag. Rendering fails if empty. |
| `image.digest` | string | `""` | Optional `sha256:...` digest. When set the image is `repository@digest`. |
| `image.commit` | string | `""` | Optional git commit (7-40 hex) the image was built from. Also set as the Deployment annotation `ballast.io/app-commit`. |
| `image.pullPolicy` | string | `IfNotPresent` | Image pull policy. |
| `imagePullSecrets` | list | `[]` | Image pull secrets for a private container registry. |
| `strategy` | object | RollingUpdate, `maxUnavailable: 0`, `maxSurge: 1` | Deployment update strategy. |
| `serviceAccount.create` | bool | `true` | Create the ServiceAccount. |
| `serviceAccount.name` | string | `""` | ServiceAccount name (defaults to the fullname). Required when `create` is false. |
| `serviceAccount.annotations` | object | `{}` | ServiceAccount annotations. |
| `controller.gateTimeout` | duration | `120s` | `--gate-timeout`. Pods gated longer are released with no capacity constraint. |
| `controller.gateWarnAfter` | duration | `60s` | `--gate-warn-after`. GateSlow Event and metric after this long. Keep it below `gateTimeout`. |
| `controller.existingAffinityProvisioner` | string | `eks` | `--existing-affinity-provisioner`: `eks` or `karpenter`. Anything else fails rendering. |
| `controller.onDemandDeletionCost` | int | `100` | `--on-demand-deletion-cost`, written to `controller.kubernetes.io/pod-deletion-cost` on On-Demand Pods. |
| `controller.maxConcurrentReconciles` | int | `4` | `--max-concurrent-reconciles`: workers for each of the Deployment and gate controllers. |
| `controller.kubeAPIQPS` | number | `50` | `--kube-api-qps`: maximum QPS to the Kubernetes API server. |
| `controller.kubeAPIBurst` | int | `100` | `--kube-api-burst`: maximum burst for throttle to the Kubernetes API server. |
| `controller.logLevel` | string | `info` | `--zap-log-level`: `debug`, `info`, `error`, `panic`, or an integer > 0. |
| `controller.logEncoder` | string | `json` | `--zap-encoder`: `json` or `console`. |
| `controller.extraArgs` | list | `[]` | Extra arguments appended to the container args. |
| `webhook.tls.mode` | string | `self-managed` | Webhook TLS mode: `self-managed` (controller manages Secret and caBundle) or `external` (mounts `webhook.tls.secretName` at `/etc/ballast/tls` via `--cert-dir` and omits Secret and MutatingWebhookConfiguration write RBAC). |
| `webhook.tls.secretName` | string | `""` | **Required when `webhook.tls.mode=external`.** Secret in the release namespace containing `tls.crt` and `tls.key`. |
| `webhook.tls.webhookAnnotations` | object | `{}` | Optional annotations on the `MutatingWebhookConfiguration` (for example `cert-manager.io/inject-ca-from`). |
| `webhook.namespaceSelector` | object | `kubernetes.io/metadata.name NotIn [kube-system]` | namespaceSelector of the webhook. Replaced as a whole when set. |
| `resources` | object | requests `cpu: 100m`, `memory: 128Mi`, `ephemeral-storage: 64Mi`; limits `memory: 512Mi`, `ephemeral-storage: 256Mi` | Container resources. No CPU limit on purpose. Raise memory for large clusters; see "Sizing" in docs/operations.md. |
| `goMemLimit` | string | `""` | `GOMEMLIMIT` (e.g. `460MiB`). Empty = 90% of `resources.limits.memory` when it's in `Mi` or `Gi` (other units fail rendering; set this then). An explicit value must be changed together with the limit. |
| `pdb.enabled` | bool | `true` | Create a PodDisruptionBudget. |
| `pdb.maxUnavailable` | int or string | `1` | PDB maxUnavailable. Used instead of minAvailable so that 1 replica can still be drained and the value needs no retuning for 2 or 3 replicas. |
| `pdb.unhealthyPodEvictionPolicy` | string | `AlwaysAllow` | Lets NotReady Pods be evicted. Readiness depends on a live leader, so without this a leaderless deployment would block drains. Set `""` to omit. |
| `podLabels` | object | `{}` | Extra Pod labels. |
| `podAnnotations` | object | `resource.opentelemetry.io/service.name: ballast` | Pod annotations. The default gives OpenTelemetry metrics a service name. Added keys merge with it; set the key to `null` to drop it. |
| `podSecurityContext` | object | `runAsNonRoot`, UID/GID/fsGroup `65532`, seccomp `RuntimeDefault` | Pod security context. |
| `securityContext` | object | `runAsNonRoot`, UID/GID `65532`, `readOnlyRootFilesystem`, no privilege escalation, drop `ALL`, seccomp `RuntimeDefault` | Container security context. |
| `nodeSelector` | object | `{}` | Node selector. |
| `tolerations` | list | `[]` | Tolerations. |
| `priorityClassName` | string | `""` | Priority class (empty = cluster default). |
| `defaultPodAntiAffinity` | bool | `true` | Preferred anti-affinity on `kubernetes.io/hostname` (weight 100), used when `affinity` is empty. |
| `preferOnDemandNodes` | bool | `true` | Preferred node affinity (weight 50 each) for `karpenter.sh/capacity-type=on-demand` and `eks.amazonaws.com/capacityType=ON_DEMAND`, used when `affinity` is empty. Still schedules on Spot-only clusters. |
| `affinity` | object | `{}` | Pod affinity. Replaces the default anti-affinity and On-Demand preference when set. |
| `defaultTopologySpread` | bool | `true` | Spread across `kubernetes.io/hostname` and `topology.kubernetes.io/zone`, `maxSkew: 1`, `ScheduleAnyway` each, used when `topologySpreadConstraints` is empty. |
| `topologySpreadConstraints` | list | `[]` | Replaces the default spread when set. Rendered through `tpl`. |
| `terminationGracePeriodSeconds` | int | `30` | Pod termination grace period. |
| `preStopSleepSeconds` | int | `5` | Native `lifecycle.preStop.sleep.seconds` duration before `SIGTERM` stops the webhook server, allowing EndpointSlice removal to propagate (`0` disables). |
| `metrics.secure` | bool | `true` | `--metrics-secure`: HTTPS (self-signed) and TokenReview + SubjectAccessReview on `/metrics`. Adds `tokenreviews`/`subjectaccessreviews` create to the ClusterRole and creates `ballast-metrics-reader`. |
| `metrics.service.port` | int | `8080` | Port of the `ballast-metrics` Service (port name `https-metrics`, or `http-metrics` when not secure). |
| `metrics.readerSubjects` | list | `[]` | Subjects bound to `ballast-metrics-reader` (only when `metrics.secure`). Not needed if the scraper's own ClusterRole already allows GET `/metrics`. |
| `serviceMonitor.enabled` | bool | `false` | Create a Prometheus Operator ServiceMonitor for `ballast-metrics`. |
| `serviceMonitor.labels` | object | `{}` | Extra ServiceMonitor labels (e.g. the one your Prometheus selects). |
| `serviceMonitor.interval` | duration | `30s` | Scrape interval. |
| `serviceMonitor.scrapeTimeout` | duration | `10s` | Scrape timeout. |
| `serviceMonitor.metricRelabelings` | list | `[]` | Metric relabelings. |
| `serviceMonitor.relabelings` | list | `[]` | Relabelings. |
| `serviceMonitor.tlsConfig` | object | `insecureSkipVerify: true` | Scrape TLS settings when `metrics.secure` (the metrics certificate is self-signed). |
| `serviceMonitor.authorization` | object | `{}` | Prometheus Operator `authorization` block for the scrape. Empty = `bearerTokenFile` with Prometheus' own ServiceAccount token. |
| `admissionPolicy.enabled` | bool | `true` | Create the ValidatingAdmissionPolicies that limit what Ballast's ServiceAccount may change (Pods: only its gate, `spec.affinity.nodeAffinity`, the capacity label and the deletion-cost annotation; only its own Lease, and in `self-managed` TLS mode its own Secret and caBundle). |
| `admissionPolicy.validationActions` | list | `[Deny]` | Binding actions. `[Audit]` or `[Warn, Audit]` only report. |
| `networkPolicy.enabled` | bool | `true` | Create a NetworkPolicy. Inert unless the CNI enforces NetworkPolicy. |
| `networkPolicy.webhook.allowedCIDRs` | list | `["0.0.0.0/0", "::/0"]` | Sources allowed on TCP 9443. The EKS control plane can only be matched by CIDR. |
| `networkPolicy.metrics.from` | list | `[]` | NetworkPolicy peers allowed on TCP 8080. Empty = any source. |
| `networkPolicy.probes.from` | list | `[]` | NetworkPolicy peers allowed on TCP 8081. Empty = any source. |
| `networkPolicy.apiServer.allowedCIDRs` | list | `["0.0.0.0/0", "::/0"]` | Egress destinations for the API server ports. |
| `networkPolicy.apiServer.ports` | list | `[443, 6443]` | API server ports allowed for egress. |
| `networkPolicy.extraIngress` | list | `[]` | Extra ingress rules. |
| `networkPolicy.extraEgress` | list | `[]` | Extra egress rules. DNS (53 UDP/TCP) is always allowed. |

Fixed by the chart (not configurable, per the v1 contract): ports 9443/8080/8081, leader
election on, webhook name `pods.ballast.io`, `failurePolicy: Ignore`,
`timeoutSeconds: 5`, `sideEffects: None`, `reinvocationPolicy: Never`, the objectSelector
and the two `matchConditions`.

## Checking readiness

```sh
kubectl -n kube-system rollout status deployment/ballast
kubectl -n kube-system get lease ballast-leader -o jsonpath='{.spec.holderIdentity}'
kubectl get mutatingwebhookconfiguration ballast -o jsonpath='{.webhooks[0].clientConfig.caBundle}' | wc -c
```

A replica is Ready only when its serving cert is loaded and the leader Lease is fresh.

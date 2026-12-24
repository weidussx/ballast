# Operating Ballast

This page is for whoever installs, upgrades, monitors or removes Ballast. How Ballast decides is in
[behaviour.md](behaviour.md); why it's built this way is in [design.md](design.md).

## Install and upgrade

Prerequisites:

- Kubernetes 1.31 or newer (the chart's `kubeVersion`). Ballast uses scheduling gates and webhook
  `matchConditions`, both GA since 1.30, and PDB `unhealthyPodEvictionPolicy`, GA since 1.31.
- Nodes labelled by Karpenter (`karpenter.sh/capacity-type`) or by EKS managed node groups
  (`eks.amazonaws.com/capacityType`). Both are set automatically by those provisioners.
- The API server can reach Ballast's Pods on TCP 9443. On EKS that means the node security group
  allows 9443 from the cluster security group.
- Ballast runs in `kube-system`. The chart's resource names are fixed to `ballast` (see
  "Resource names" in [charts/ballast/README.md](../charts/ballast/README.md).
- Whoever scrapes `/metrics` needs RBAC for it (see "Scraping with RBAC" under Metrics).

Install or upgrade with Helm:

```sh
helm upgrade --install ballast charts/ballast -n kube-system \
  --set image.repository=ghcr.io/weidussx/ballast \
  --set image.tag=<tag>
```

Set `image.repository` to the registry path for your Ballast image and give the cluster permission
to pull it. Use `imagePullSecrets` if the registry requires authentication.

Then check it:

```sh
kubectl -n kube-system rollout status deployment/ballast
kubectl -n kube-system get lease ballast-leader -o jsonpath='{.spec.holderIdentity}{"\n"}'
kubectl get mutatingwebhookconfiguration ballast -o jsonpath='{.webhooks[0].clientConfig.caBundle}' | wc -c
```

The Lease holder should be one of the Ballast Pods, and the caBundle length should be well above 0
(the controller fills it in within a few seconds of starting).

### Argo CD

If Argo CD manages this chart, Ballast writes the webhook's `caBundle` itself and the chart leaves
it out, so to Argo CD the live value is drift.
Without the settings below, Argo CD can keep the MutatingWebhookConfiguration OutOfSync, and a sync
that overwrites the object blanks the caBundle. That turns the webhook off (fail-open) for up to
30 s, until Ballast writes it back:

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

`ignoreDifferences` alone only hides the diff. `RespectIgnoreDifferences=true` makes a sync leave the
field alone too.

### What an upgrade does

The chart's update strategy is `maxUnavailable: 0`, `maxSurge: 1`: each new replica must be Ready
(serving certificate loaded and leader Lease fresh) before an old one stops. When the old leader
stops it releases the Lease, and a remaining replica takes over within about 2 s. Pods created in
that gap see no fresh Lease and are admitted ungated
(`ballast_webhook_requests_total{result="stale-leader"}`).
Pods that were gated before the handoff are released by the new leader. If a few seconds of
unmanaged Pods matter, don't upgrade Ballast during a large rollout of an opted-in Deployment.

All settings are chart values; see "Values" in [charts/ballast/README.md](../charts/ballast/README.md).
The ones you're most likely to change:

| Value | Flag | Default | Change it when |
|---|---|---|---|
| `replicaCount` | | `2` | See below |
| `controller.existingAffinityProvisioner` | `--existing-affinity-provisioner` | `eks` | The cluster runs its On-Demand and Spot nodes with Karpenter: set `karpenter` ([behaviour rule 15](behaviour.md)) |
| `controller.gateTimeout` | `--gate-timeout` | `120s` | Rarely. It bounds how long Ballast can delay a Pod |
| `controller.gateWarnAfter` | `--gate-warn-after` | `60s` | Must stay below `gateTimeout`, or Ballast won't start |
| `controller.onDemandDeletionCost` | `--on-demand-deletion-cost` | `100` | Workloads already use pod-deletion-cost for something else; `0` turns it off |
| `controller.maxConcurrentReconciles` | `--max-concurrent-reconciles` | `4` | Many opted-in Deployments roll out at once and Pods wait for release. Each reconcile sends at most 100 release patches, then requeues, so one large Deployment can't hold a worker for long |
| `controller.kubeAPIQPS`, `controller.kubeAPIBurst` | `--kube-api-qps`, `--kube-api-burst` | `50`, `100` | Large clusters where release bursts hit client-side API throttling |
| `preStopSleepSeconds` | | `5` | Graceful drain window (`lifecycle.preStop.sleep.seconds`) before `SIGTERM` stops the webhook server so EndpointSlice updates propagate (`0` disables) |
| `metrics.secure` | `--metrics-secure` | `true` | Never in a cluster; `false` serves `/metrics` as plain HTTP without auth |
| `webhook.namespaceSelector` | | excludes `kube-system` | To exclude more namespaces. It's replaced as a whole |
| `serviceMonitor.enabled` | | `false` | Your Prometheus uses the Prometheus Operator |
| `metrics.readerSubjects` | | `[]` | Your scraper's ClusterRole doesn't already allow GET `/metrics` (see "Scraping with RBAC") |
| `resources`, `goMemLimit` | | 128Mi request, 512Mi limit, GOMEMLIMIT 90% of the limit | Large clusters; see "Sizing" |
| `networkPolicy.metrics.from` | | any source | Restrict scraping to your monitoring namespace (see "NetworkPolicy") |
| `podAnnotations` | | `resource.opentelemetry.io/service.name: ballast` | Rarely. The OpenTelemetry Collector uses this as the service name for Ballast's container metrics |

## Replicas and the PodDisruptionBudget

Every replica serves the webhook; one of them (the leader) does the work. The webhook isn't on the
critical path for Pod creation (it fails open), so replica count decides how often Pods go
unmanaged, not whether Pods can be created.

| `replicaCount` | During a node drain or Pod restart | Leader failover | Use for |
|---|---|---|---|
| 1 | No replica serves the webhook until the replacement is Ready, and no leader releases gated Pods until it acquires the Lease. Pods created meanwhile are unmanaged | None: waits for the replacement Pod | Test clusters |
| 2 (default) | The other replica keeps serving | Within about 2 s after a clean shutdown, up to 15 s after a crash | Most clusters |
| 3 | Survives a drain and a crash at the same time | Same as 2 | Clusters where unmanaged Pods during maintenance are a problem |

The chart creates a PodDisruptionBudget with `maxUnavailable: 1` and
`unhealthyPodEvictionPolicy: AlwaysAllow`:

- `maxUnavailable: 1` lets a drain evict one Ballast Pod at a time for any replica count. With
  `minAvailable: 1` a single-replica install would block every drain.
- `AlwaysAllow` lets NotReady Ballast Pods be evicted. Readiness depends on a live leader, so when no
  leader is alive every replica is NotReady; without this setting the PDB would block drains in
  exactly that situation.

Placement, when `affinity` and `topologySpreadConstraints` are left empty:

- Topology spread with `maxSkew: 1`, `ScheduleAnyway`, on `kubernetes.io/hostname` and on
  `topology.kubernetes.io/zone`, so the two default replicas land on different nodes and, when the
  node pools allow it, in different AZs. One AZ outage then leaves a serving replica.
- Preferred pod anti-affinity on `kubernetes.io/hostname` (weight 100).
- Preferred node affinity for On-Demand nodes (`preferOnDemandNodes`, weight 50 for
  `karpenter.sh/capacity-type=on-demand` and 50 for `eks.amazonaws.com/capacityType=ON_DEMAND`).
  A single Spot reclaim (often several nodes of one instance pool at once) shouldn't take both
  replicas. It's a preference, so Ballast still schedules on a Spot-only cluster.

Two things the chart deliberately doesn't do:

- Required anti-affinity. With `maxSurge: 1` and `maxUnavailable: 0`, a rollout needs a third node
  for the surge Pod; on a small or tainted node pool a required rule leaves that Pod Pending and the
  rollout stuck. The preferred rule plus the spread gets the same result whenever there's room.
- A priority class. `system-cluster-critical` would let Ballast preempt application Pods to get
  scheduled, and an unscheduled Ballast costs little: the webhook fails open, so Pods are only
  admitted ungated. Set `priorityClassName` yourself if your cluster's policy says otherwise.

## What fail-open means for you

When no Ballast replica can gate a Pod (all replicas down, no leader, certificate mismatch, network
problem between the API server and Ballast), the API server admits the Pod unchanged because the
webhook has `failurePolicy: Ignore`. The Pod is created and scheduled as if Ballast weren't
installed.

Consequences:

- Deployments keep working. Rollouts, scale-ups and replacements are never blocked by Ballast.
- Pods created during the outage are unmanaged for their whole life: no label, no constraint, and
  they don't count towards the floor ([behaviour rule 20](behaviour.md)). They may all land on
  Spot.
- Ballast doesn't go back and fix them. After an outage, list them (recipe below) and delete them
  if the floor matters; their replacements go through the webhook.

The one case that isn't fail-open: Pods already gated when the last leader died stay gated until a
leader comes back (the safety valve also runs on the leader). See the failure modes table.

## Failure modes

| Failure | New Pods | Pods already gated | How you notice | What to do |
|---|---|---|---|---|
| Leader crashes, another replica alive | Gated while the old Lease is still fresh (up to 15 s), then released by the new leader | Released by the new leader after it takes over | Lease `holderIdentity` changes; brief rise in `ballast_gate_wait_seconds` | Nothing |
| All replicas down (controller down) | Admitted ungated (no ready endpoints, `failurePolicy: Ignore`) | Stay gated (Pending, `SchedulingGated`) until a leader returns | No Ready Pods in `deployment/ballast`; `kubectl get pods -A -l ballast.io/capacity=pending` not empty | Bring Ballast back. If it can't come back soon, ungate the stuck Pods by hand (recipe below) |
| Webhook unreachable, leader alive (NetworkPolicy, security group, broken Service) | Admitted ungated; the API server logs `failed calling webhook "pods.ballast.io"` | Released normally | `ballast_webhook_requests_total` stops growing while opted-in Pods are still being created; API server metric `apiserver_admission_webhook_request_total{name="pods.ballast.io"}` shows non-200 codes | Fix the path from the API server to the Pods on 9443 |
| API server slow | If the webhook call takes over 5 s (`timeoutSeconds`) the Pod is admitted ungated | Release patches slow down; `GateSlow` at 60 s; released with no constraint at 120 s (`GateTimeout`) | `ballast_gate_wait_seconds` p99 up; `ballast_gate_slow_total` and `ballast_pods_released_total{reason="timeout"}` rising | Fix the API server. Ballast caps the delay at 120 s on its own |
| Certificate Secret `ballast-webhook-cert` deleted | Each replica recreates or reloads it on its next 30 s sync and patches the caBundle. Until all match, TLS fails and Pods are admitted ungated | Released normally (the leader doesn't need the certificate) | Ballast logs `updated webhook caBundle`; a short burst of ungated Pods | Nothing, or `kubectl -n kube-system rollout restart deployment/ballast` to shorten the window. This, or emptying the Secret's `data`, is how you rotate the CA (see "Certificate Secret" below) |
| Argo CD sync (or `helm upgrade --force`, which replaces the object) blanks the caBundle | TLS fails until Ballast re-patches it, within 30 s. Pods admitted ungated meanwhile | Released normally | Argo CD shows MutatingWebhookConfiguration `ballast` OutOfSync; caBundle length is 0 right after a sync | Add `ignoreDifferences` on `/webhooks/0/clientConfig/caBundle` and `RespectIgnoreDifferences=true` (see "Argo CD" above) |
| MutatingWebhookConfiguration `ballast` deleted | Never gated | Released normally | Ballast logs `read MutatingWebhookConfiguration ballast` errors every 30 s | Re-sync or reinstall the chart |
| Not enough On-Demand capacity | Floor Pods stay Pending with required On-Demand affinity. No fallback ([behaviour rule 21](behaviour.md)) | | `FailedScheduling` Events on floor Pods; Karpenter or Cluster Autoscaler events | Fix capacity (NodePool limits, node group max size, instance availability). Remember rollouts need up to 2 × floor |
| Not enough Spot capacity | `spot-only` Pods stay Pending; `spot-preferred` Pods run on On-Demand | | `FailedScheduling` on `capacity=spot` Pods | Expected behaviour; see [behaviour rule 9](behaviour.md) |
| Invalid annotation on a Deployment | Gated, then released with no constraint | | Warning Event `InvalidAnnotation` on the Deployment | Fix the annotation |
| Admission policy `ballast-pods` rejects the release patch (a Ballast change the policy doesn't allow yet) | Gated | Stay gated, the safety valve fails too | Ballast logs `release pod` errors naming `ValidatingAdmissionPolicy 'ballast-pods'`; `ballast_gate_slow_total` rising | Set `admissionPolicy.validationActions: [Audit]` or `admissionPolicy.enabled: false`, then ungate stuck Pods (recipe below). See "RBAC and admission policies" |
| Leader OOM-killed (cache larger than the memory limit) | Gated while the Lease is fresh, then admitted ungated | Released when a leader stays up; every replica can hit the same limit | `OOMKilled` last-terminated reason; restarts on all replicas | Raise `resources.limits.memory` (GOMEMLIMIT follows); see "Sizing" |

## Certificate Secret

By default (`webhook.tls.mode: self-managed`), Ballast creates `kube-system/ballast-webhook-cert`
itself (type `Opaque`, holding the CA and the serving certificate) and renews the serving
certificate 90 days before it expires. Rules worth knowing:

- You may pre-create the Secret (for example to own it in GitOps), but it must be type `Opaque`.
  Empty `data` is fine: Ballast fills it in. A Secret of any other type under that name is refused
  and left untouched, and Ballast logs an error until you delete it; the `ballast-secrets` admission
  policy also stops Ballast from creating anything but an `Opaque` Secret with exactly this name.
- To force an immediate CA rotation, delete the Secret or empty its `data`. Each replica generates
  or reloads the new material on its next 30 s sync (and retries with short exponential backoff on
  transient races or errors) and patches the caBundle; Pods created until every replica serves the
  new certificate are admitted ungated. Automatic rotation of an expiring CA 90 days before expiry
  is zero-downtime: Ballast appends the still-valid previous CA to `ca.crt` and `caBundle` until
  the old CA expires, so replicas keep serving without TLS verification failures during rollover.

To avoid granting Ballast write permissions on `secrets` and `mutatingwebhookconfigurations`, use
an external certificate manager (for example cert-manager) with `webhook.tls.mode: external`:

```yaml
webhook:
  tls:
    mode: external
    secretName: ballast-webhook-tls
    webhookAnnotations:
      cert-manager.io/inject-ca-from: kube-system/ballast-webhook-cert
```

In `external` mode the chart mounts `webhook.tls.secretName` read-only at `/etc/ballast/tls`,
passes `--cert-dir=/etc/ballast/tls` (controller-runtime watches the files for rotation), and omits
the `secrets` and `mutatingwebhookconfigurations` RBAC rules along with the `ballast-secrets` and
`ballast-webhook-config` ValidatingAdmissionPolicies.

## Sizing

Every replica caches all ReplicaSets in the cluster; the leader also caches all Deployments. Both are
cut down to a few fields before they're stored (name, UID, controller owner, revision, replica
counts, the two Ballast annotations). Pods are cached only if they carry the
`ballast.io/capacity` label, and are kept whole (minus managedFields). So memory grows
with the number of ReplicaSets and Deployments in the cluster and with the number of managed Pods,
not with the total number of Pods.

Rough working-set estimates (not measured; check them against your cluster):

| Part | Estimate |
|---|---|
| Baseline (Go runtime, clients, webhook server, metrics) | about 50-60 MiB |
| Per ReplicaSet or Deployment (trimmed, with indexes) | about 1-2 KiB |
| Per managed Pod (full object) | about 5-10 KiB |

A cluster with 20,000 ReplicaSets, 3,000 Deployments and 5,000 managed Pods comes to roughly
60 + 35 + 50 = 145 MiB live heap on the leader. With the default `GOGC=100` the heap can grow to
about twice the live data between collections, which is why the defaults are:

| Setting | Default | Why |
|---|---|---|
| `requests.memory` | `128Mi` | Typical steady state of a standby on a mid-size cluster. Once Ballast has run for a week, set it to the leader's p95 `container_memory_working_set_bytes`, so the scheduler reserves what it really uses |
| `limits.memory` | `512Mi` | About 3x the example above, so a burst of new ReplicaSets or a relist doesn't OOM-kill every replica at once |
| `GOMEMLIMIT` | 90% of the limit (`460MiB`) | The GC works harder as the heap nears it, instead of the kernel killing the container at the limit. The chart computes it from `limits.memory` when that is in `Mi` or `Gi`; if you set `goMemLimit` explicitly, change it with the limit |
| `requests.cpu` | `100m` | The webhook is cheap per request; the leader's release patches come in bursts during rollouts |
| CPU limit | none | CFS throttling would add latency to the webhook (5 s timeout) and slow the release bursts. The request still guarantees a share |
| `ephemeral-storage` | request `64Mi`, limit `256Mi` | The root filesystem is read-only and there are no volumes, so this is container logs only. The kubelet rotates them at 10Mi x 5 files by default |

For larger clusters, scale `limits.memory` with the table above (for example `1Gi` from about 100,000
ReplicaSets, which also makes GOMEMLIMIT `921MiB`) and raise `requests.memory` to match what you
measure. Tenants keeping fewer old ReplicaSets (`revisionHistoryLimit`) shrink the cache directly. Watch
`go_memstats_heap_inuse_bytes` and `container_memory_working_set_bytes` on the leader, and the
`kube_pod_container_status_last_terminated_reason{reason="OOMKilled"}` metric for Ballast.

## Metrics

Ballast serves Prometheus metrics on port 8080 at `/metrics` (Service `ballast-metrics`; set
`serviceMonitor.enabled=true` for a Prometheus Operator ServiceMonitor). The standard
controller-runtime, workqueue and Go runtime metrics are there too.

### Scraping with RBAC

With `metrics.secure: true` (the default, flag `--metrics-secure`), `/metrics` is served over HTTPS
with a certificate that controller-runtime self-signs for `localhost` in memory at start. It
changes on every restart and doesn't name the Pod IP, so scrapers skip verification. Every request needs a bearer token. Ballast checks it
with a TokenReview and then a SubjectAccessReview for `get` on the non-resource URL `/metrics`, and
caches the answers (1 min for the token, 5 min for an allow, 30 s for a deny). No token gives 401, a
token without the permission gives 403.

The scraper's identity needs a ClusterRole with `nonResourceURLs: ["/metrics"]`, verb `get`. Use
either:

- its own ClusterRole, if it already allows `nonResourceURLs: ["/metrics"]` `get`
  (kube-prometheus-stack's Prometheus ClusterRole does), or
- `metrics.readerSubjects`, which binds the chart's `ballast-metrics-reader` ClusterRole:

  ```yaml
  metrics:
    readerSubjects:
      - kind: ServiceAccount
        name: kube-prometheus-stack-prometheus
        namespace: monitoring
  ```

The chart's ServiceMonitor scrapes with `scheme: https`, `tlsConfig.insecureSkipVerify: true` and
`bearerTokenFile` (Prometheus' own ServiceAccount token). If your Prometheus Operator forbids
`bearerTokenFile`, set `serviceMonitor.authorization` to a Secret-backed `authorization` block
instead. A non-Operator scrape config needs the same three things: https, skip verify, and the
Prometheus ServiceAccount token as bearer token.

`--metrics-secure=false` (`metrics.secure: false`) serves plain HTTP without auth and drops the
review permissions from the ClusterRole; it's for local runs, not clusters.

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `ballast_floor_target` | gauge | `namespace`, `deployment` | Floor F: On-Demand Pods wanted in the newest ReplicaSet |
| `ballast_floor_on_demand_pods` | gauge | `namespace`, `deployment` | Live floor Pods in the newest ReplicaSet (D) after the last reconcile |
| `ballast_floor_deficit` | gauge | `namespace`, `deployment` | Floor slots the newest ReplicaSet can't fill with its existing Pods. Not self-healed in v1 |
| `ballast_pods_released_total` | counter | `namespace`, `capacity` (`on-demand`, `spot`, `none`), `reason` (`floor`, `others`, `timeout`, `invalid-annotation`, `opted-out`, `unsupported-owner`) | Pods whose gate Ballast removed |
| `ballast_gate_wait_seconds` | histogram | none | Time from Pod creation to gate removal |
| `ballast_gate_slow_total` | counter | `namespace` | Pods still gated after `--gate-warn-after` (60 s) |
| `ballast_webhook_requests_total` | counter | `result` (`gated`, `skipped`, `stale-leader`, `error`) | Admission requests the webhook handled |

The floor gauges, the release counter, the histogram and the slow counter come from the leader only;
standby replicas don't export them. The webhook counter comes from every replica. Aggregate with
`max by` or `sum by` so the queries keep working across leader changes. Per-Deployment gauges are
removed when the Deployment is deleted or opts out.

Useful queries:

```promql
# Deployments below their floor right now
max by (namespace, deployment) (ballast_floor_deficit) > 0

# Floor vs actual, per Deployment
max by (namespace, deployment) (ballast_floor_target)
max by (namespace, deployment) (ballast_floor_on_demand_pods)

# p99 time a Pod waits for Ballast
histogram_quantile(0.99, sum by (le) (rate(ballast_gate_wait_seconds_bucket[10m])))

# Releases by decision
sum by (capacity, reason) (rate(ballast_pods_released_total[10m]))

# Share of candidate Pods the webhook let through ungated
sum(rate(ballast_webhook_requests_total{result=~"stale-leader|error"}[10m]))
  / sum(rate(ballast_webhook_requests_total{result=~"gated|stale-leader|error"}[10m]))
```

Example alerts (PrometheusRule):

```yaml
groups:
  - name: ballast
    rules:
      - alert: BallastFloorDeficit
        expr: max by (namespace, deployment) (ballast_floor_deficit) > 0
        for: 10m
        labels: {severity: warning}
        annotations:
          summary: "{{ $labels.namespace }}/{{ $labels.deployment }} has fewer On-Demand Pods than its Ballast floor"
          description: "Ballast doesn't self-heal in v1. Delete one capacity=spot Pod of the Deployment or run kubectl rollout restart. See docs/behaviour.md rule 22."
      - alert: BallastGateTimeouts
        expr: sum by (namespace) (rate(ballast_pods_released_total{reason="timeout"}[15m])) > 0
        labels: {severity: warning}
        annotations:
          summary: "Ballast released Pods in {{ $labels.namespace }} with no capacity constraint after the 120 s gate timeout"
      - alert: BallastGateSlow
        expr: sum(rate(ballast_gate_slow_total[15m])) > 0
        for: 15m
        labels: {severity: info}
        annotations:
          summary: "Pods are waiting more than 60 s for Ballast"
      - alert: BallastWebhookFailingOpen
        expr: sum(rate(ballast_webhook_requests_total{result=~"stale-leader|error"}[5m])) > 0
        for: 5m
        labels: {severity: warning}
        annotations:
          summary: "Ballast webhook is admitting opted-in Pods without a gate (no fresh leader or handler errors)"
      - alert: BallastDown
        # needs kube-state-metrics
        expr: kube_deployment_status_replicas_available{namespace="kube-system", deployment="ballast"} == 0
        for: 5m
        labels: {severity: warning}
        annotations:
          summary: "No Ballast replica is Ready; new Pods are not managed and gated Pods are stuck"
```

`BallastWebhookFailingOpen` can't see the case where the API server can't reach any replica at all
(no request arrives, so nothing is counted). `BallastDown` covers the common cause; for the rest,
watch the API server's `apiserver_admission_webhook_request_total`.

## Events

Ballast records Events with reporting controller `ballast`. Read them with `kubectl get events` or
`kubectl events`.

| Reason | Type | On | When | Example message |
|---|---|---|---|---|
| `Released` | Normal | Pod | Ballast removed the gate | `on-demand (floor 2 of 4 replicas from ballast.io/on-demand=2; newest ReplicaSet checkout-7d9c5b8f6)` or `spot (others=spot-preferred; floor 2 of 4 replicas is 2)` |
| `GateSlow` | Warning | Pod | Gated for `--gate-warn-after` (60 s), once per Pod per leader | `gated for 1m0s; Ballast releases it with no capacity constraint at 2m0s` |
| `GateTimeout` | Warning | Pod | Released with no constraint after `--gate-timeout` (120 s) | `still gated after 2m0s (limit 2m0s); released with no capacity constraint so the Pod can run` |
| `FloorDeficit` | Warning | Deployment | When a deficit has lasted 30 s; repeated at most every 10 min | `newest ReplicaSet checkout-7d9c5b8f6 has 1 On-Demand Pods, floor is 2; 1 existing Pods are not on On-Demand ...` |
| `InvalidAnnotation` | Warning | Deployment | `ballast.io/on-demand` can't be parsed (Pods released with no constraint), or `ballast.io/others` is unknown (treated as `spot-preferred`) | `ballast.io/on-demand="two": must be a non-negative whole number such as "2" or a percentage such as "30%"; gated Pods are released with no capacity constraint` |

Pods released because of an invalid annotation, an opt-out or an unsupported owner get a Normal
`Released` Event whose message names the reason.

## kubectl recipes

List every gated Pod in the cluster:

```sh
kubectl get pods -A -l ballast.io/capacity=pending
```

See where a Deployment's Pods went, and on which capacity their nodes are:

```sh
kubectl -n payments get pods -l app=checkout -L ballast.io/capacity -o wide
kubectl get nodes -L karpenter.sh/capacity-type -L eks.amazonaws.com/capacityType
```

See one Pod's decision (label, constraint, deletion cost and the `Released` Event):

```sh
NS=payments POD=checkout-7d9c5b8f6-x2k4p
kubectl -n "$NS" get pod "$POD" -L ballast.io/capacity
kubectl -n "$NS" get pod "$POD" -o jsonpath='{.spec.affinity.nodeAffinity}{"\n"}'
kubectl -n "$NS" get pod "$POD" -o jsonpath='{.metadata.annotations.controller\.kubernetes\.io/pod-deletion-cost}{"\n"}'
kubectl -n "$NS" get events --field-selector involvedObject.name="$POD"
```

Find opted-in Pods that Ballast doesn't manage (created while the webhook was down; needs `jq`):

```sh
kubectl get pods -A -o json | jq -r '.items[]
  | select(.metadata.annotations["ballast.io/on-demand"] != null)
  | select(.metadata.labels["ballast.io/capacity"] == null)
  | "\(.metadata.namespace)/\(.metadata.name)"'
```

Manually ungate one stuck Pod. The `test` operation makes the patch fail instead of removing the
wrong gate if the list changed; the label is set to `none`, the same value the safety valve writes:

```sh
NS=payments POD=checkout-7d9c5b8f6-x2k4p
IDX=$(kubectl -n "$NS" get pod "$POD" -o json \
  | jq '.spec.schedulingGates | map(.name) | index("ballast.io/capacity")')
kubectl -n "$NS" patch pod "$POD" --type=json -p "[
  {\"op\": \"test\",    \"path\": \"/spec/schedulingGates/$IDX/name\", \"value\": \"ballast.io/capacity\"},
  {\"op\": \"remove\",  \"path\": \"/spec/schedulingGates/$IDX\"},
  {\"op\": \"replace\", \"path\": \"/metadata/labels/ballast.io~1capacity\", \"value\": \"none\"}
]"
```

Ungate every stuck Pod (only when Ballast can't come back soon; a running leader does this itself):

```sh
kubectl get pods -A -l ballast.io/capacity=pending \
  -o jsonpath='{range .items[*]}{.metadata.namespace}{" "}{.metadata.name}{"\n"}{end}' |
while read -r NS POD; do
  IDX=$(kubectl -n "$NS" get pod "$POD" -o json \
    | jq '.spec.schedulingGates // [] | map(.name) | index("ballast.io/capacity")')
  [ "$IDX" = "null" ] && continue
  kubectl -n "$NS" patch pod "$POD" --type=json -p "[
    {\"op\": \"test\",    \"path\": \"/spec/schedulingGates/$IDX/name\", \"value\": \"ballast.io/capacity\"},
    {\"op\": \"remove\",  \"path\": \"/spec/schedulingGates/$IDX\"},
    {\"op\": \"replace\", \"path\": \"/metadata/labels/ballast.io~1capacity\", \"value\": \"none\"}
  ]"
done
```

Deleting a stuck Pod also works: its ReplicaSet creates a replacement, which the webhook gates
again (if Ballast is up) or admits ungated (if it isn't).

Check the leader, the certificate and the caBundle:

```sh
kubectl -n kube-system get lease ballast-leader -o yaml
kubectl -n kube-system get secret ballast-webhook-cert -o jsonpath='{.data.tls\.crt}' \
  | base64 -d | openssl x509 -noout -subject -enddate
kubectl -n kube-system get secret ballast-webhook-cert -o jsonpath='{.data.ca\.crt}' \
  | base64 -d | openssl x509 -noout -subject -enddate
```

Read the leader's metrics (the floor gauges exist only on the leader). `/metrics` wants a token
allowed to GET it, so borrow one from a ServiceAccount that has that permission (here the
Prometheus one; creating a token for it needs `serviceaccounts/token` create in its namespace):

```sh
LEADER=$(kubectl -n kube-system get lease ballast-leader -o jsonpath='{.spec.holderIdentity}' | cut -d_ -f1)
TOKEN=$(kubectl -n monitoring create token kube-prometheus-stack-prometheus --duration=10m)
kubectl -n kube-system port-forward "pod/$LEADER" 8080:8080 &
curl -sk -H "Authorization: Bearer $TOKEN" https://localhost:8080/metrics | grep '^ballast_'
```

controller-runtime writes the holder identity as `<pod name>_<random suffix>`, hence the `cut`.

## RBAC and admission policies

| Kind | Scope | Resources | Verbs | Why |
|---|---|---|---|---|
| ClusterRole `ballast` | cluster | `pods` | get, list, watch, patch | Watch managed Pods; release patch (a JSON merge patch, so no `update`) |
| | | `apps/deployments`, `apps/replicasets` | get, list, watch | Floor and newest-ReplicaSet decisions |
| | | `events`, `events.k8s.io/events` | create, patch, update | Events listed above |
| | | `admissionregistration.k8s.io/mutatingwebhookconfigurations`, `resourceNames: [ballast]` | get, patch, update | Read and write the caBundle, only on Ballast's own configuration (read with a direct GET, so no list or watch). Omitted when `webhook.tls.mode: external` |
| | | `authentication.k8s.io/tokenreviews`, `authorization.k8s.io/subjectaccessreviews` | create | Authenticate and authorize `/metrics` callers (only with `metrics.secure`) |
| ClusterRole `ballast-metrics-reader` | cluster | `nonResourceURLs: [/metrics]` | get | Bound to `metrics.readerSubjects`; nothing is bound by default |
| Role `ballast` | `kube-system` | `coordination.k8s.io/leases` | create | Create the leader Lease (create can't be limited by name) |
| | | same, `resourceNames: [ballast-leader]` | get, update, patch | Leader election and the webhook's freshness check, only on Ballast's own Lease |
| | | `secrets` | create | Create the certificate Secret (create can't be limited by name). Omitted when `webhook.tls.mode: external` |
| | | `secrets`, `resourceNames: [ballast-webhook-cert]` | get, update, patch | Read and renew only its own Secret. Omitted when `webhook.tls.mode: external` |

RBAC can't say "only these fields of a Pod" or "create only this name", and Ballast's
cluster-wide Pod `patch` would otherwise be enough to take over the cluster: a running Pod's
container images can be changed, so a compromised Ballast could swap the image of a privileged
Pod in `kube-system`. So the chart also installs four ValidatingAdmissionPolicies
(`admissionregistration.k8s.io/v1`, GA since 1.30) with `failurePolicy: Fail`. Each matches only
requests whose user is `system:serviceaccount:kube-system:ballast`; nobody else's requests,
including Helm's and Argo CD's, are evaluated. The webhook isn't affected either: gating a Pod is a
mutation the API server applies at CREATE, not a request Ballast makes.

| Policy | Ballast may | Everything else is denied, for example |
|---|---|---|
| `ballast-pods` (Pod UPDATE) | Remove its own gate `ballast.io/capacity` (other gates stay); change `spec.affinity.nodeAffinity`, only while the Pod carries that gate; set the label `ballast.io/capacity` to `pending`, `on-demand`, `spot` or `none`; set the annotation `controller.kubernetes.io/pod-deletion-cost` to an integer | Container, init or ephemeral container changes (images), `podAffinity` / `podAntiAffinity` (even while gated), tolerations, nodeSelector, activeDeadlineSeconds, terminationGracePeriodSeconds, any other label or annotation, ownerReferences, finalizers |
| `ballast-secrets` (Secret CREATE, UPDATE; `self-managed` TLS only) | Write `kube-system/ballast-webhook-cert`, type `Opaque` | Any other name or namespace; a `kubernetes.io/service-account-token` Secret, which the token controller would fill with another ServiceAccount's token |
| `ballast-leases` (Lease CREATE, UPDATE) | Write `kube-system/ballast-leader` | Taking over another component's leader Lease (kube-scheduler, Karpenter and so on) |
| `ballast-webhook-config` (MutatingWebhookConfiguration UPDATE; `self-managed` TLS only) | Change `clientConfig.caBundle` of `ballast` | Changing rules, selectors, matchConditions, failurePolicy or the target, which would let it mutate every new Pod |

If a policy ever rejects a legitimate release (for example after a Ballast change that writes
something new), gated Pods stay gated, and the safety valve can't release them either because it
uses the same patch. Ballast logs `release pod ...` errors with
`ValidatingAdmissionPolicy 'ballast-pods' ... denied request`, and `ballast_gate_slow_total` rises.
To back out quickly, set `admissionPolicy.validationActions: [Audit]` (the API server audit log
records what would have been denied) or `admissionPolicy.enabled: false`, then fix the policy or
the code. A change to what Ballast writes must update `templates/admissionpolicy.yaml` in the same
release.

Ballast can't delete anything, can't read other Secrets, and can't change any webhook
configuration but its own. Its Pods run as UID/GID 65532 with a read-only root filesystem, no
privilege escalation and all capabilities dropped.

## NetworkPolicy

The chart creates a NetworkPolicy for the Ballast Pods by default (`networkPolicy.enabled: true`).
It does nothing unless the cluster enforces NetworkPolicy; on EKS that means the VPC CNI with
`enableNetworkPolicy: "true"` (or another enforcing CNI).

| Direction | Port | Allowed | Value |
|---|---|---|---|
| Ingress | TCP 9443 (webhook) | `0.0.0.0/0` and `::/0` | `networkPolicy.webhook.allowedCIDRs` |
| Ingress | TCP 8080 (metrics) | any source | `networkPolicy.metrics.from` |
| Ingress | TCP 8081 (probes) | any source | `networkPolicy.probes.from` |
| Egress | TCP 443, 6443 (API server) | `0.0.0.0/0` and `::/0` | `networkPolicy.apiServer.allowedCIDRs`, `networkPolicy.apiServer.ports` |
| Egress | UDP and TCP 53 (DNS) | any destination | always |

Why it's on by default with these rules: the defaults can't break Ballast. The EKS control plane
calls the webhook from cross-account ENIs in the cluster VPC, which no pod or namespace selector
can match, so 9443 is restricted by port only; an over-tight CIDR would silently turn the webhook
off (fail-open). What the defaults do add is an egress lockdown: Ballast can reach the API server
and DNS and nothing else, so a compromised Ballast can't reach IMDS (169.254.169.254:80) for the
node's IAM role or open arbitrary connections, and every port other than the three above is
closed. If you want more, set:

- `networkPolicy.metrics.from` to your monitoring namespace, for example
  `[{namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: monitoring}}}]`. It's open by
  default because the Prometheus namespace differs between clusters and `/metrics` already needs
  an authorized token; a wrong selector would only show up as a down scrape target.
- `networkPolicy.webhook.allowedCIDRs` and `networkPolicy.apiServer.allowedCIDRs` to the VPC CIDR
  (plus the Service CIDR for the `kubernetes` Service IP), if the cluster's API endpoint is private.
  With a public-only endpoint the API server addresses are public, so keep `0.0.0.0/0` there.

Kubelet probes come from the node's own IP, which a NetworkPolicy can only match by CIDR. The EKS
network policy documentation says the VPC CNI allows the local node's IP for kubelet health
probes, and Calico and Cilium allow host-to-local-Pod traffic by default too. The chart doesn't
rely on that: `networkPolicy.probes.from` is open by default (8081 serves only `/healthz` and
`/readyz`), so probes work on any CNI without guessing node CIDRs. If you restrict it, include the
node subnets, or every replica goes NotReady and the webhook stays failed open.

With the VPC CNI in standard enforcing mode a new Pod starts allow-all until its policies are
programmed; in strict mode (`NETWORK_POLICY_ENFORCING_MODE=strict`) it starts deny-all, so a fresh
Ballast Pod may need a few extra seconds to reach the API server and become Ready. Strict mode
also needs a policy on CoreDNS that admits DNS from Ballast. Rules on the same CIDR count towards
the VPC CNI limit of 24 port/protocol combinations per CIDR across all policies; the defaults use
five on `0.0.0.0/0`.

Webhook calls are inbound connections, so their responses need no egress rule, and neither do
Prometheus scrapes. The NetworkPolicy doesn't replace the EKS security group rule: the node
security group must still allow 9443 from the cluster security group (see Prerequisites).

## Uninstall

The order matters. If the webhook still runs after the controller is gone, new Pods get gated and
nobody releases them.

1. If Argo CD manages Ballast, turn off automated sync (or self-heal) for the application first,
   otherwise it recreates what you delete.
2. Stop new gating by deleting the webhook configuration:

   ```sh
   kubectl delete mutatingwebhookconfiguration ballast
   ```

3. Let the controller drain the Pods it already gated. Wait until this prints nothing (normally
   seconds; at most `--gate-timeout`, 120 s):

   ```sh
   kubectl get pods -A -l ballast.io/capacity=pending
   ```

4. Remove the release (or delete the Argo CD application):

   ```sh
   helm uninstall ballast -n kube-system
   ```

5. Delete what the controller created and Helm doesn't own:

   ```sh
   kubectl -n kube-system delete secret/ballast-webhook-cert lease.coordination.k8s.io/ballast-leader
   ```

6. If step 3 was skipped or any Pod still shows `capacity=pending`, ungate it by hand or delete it
   (see "kubectl recipes" above). Without Ballast, nothing else will.

What stays behind: Pods Ballast already released keep their node affinity, label and deletion cost
until their ReplicaSet replaces them. That's harmless. The `ballast.io/*` annotations on
Deployments do nothing without Ballast; remove them at your next change if you like (removing them
starts a rollout).

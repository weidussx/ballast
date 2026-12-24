# Ballast design

Ballast keeps a minimum number of each opted-in Deployment's Pods on On-Demand nodes and sends the
rest to Spot. It makes the decision after the Pod exists and before the scheduler sees it, using a
Kubernetes scheduling gate. This page explains the architecture and the reasons behind it. The
rules themselves are in [behaviour.md](behaviour.md).

## Architecture

```text
 ReplicaSet controller
        │ create Pod
        ▼
 kube-apiserver ──AdmissionReview──► Service ballast-webhook:443 ──► any Ballast replica :9443
        ▲          (only if the         (kube-system)                  webhook: add gate and
        │          matchConditions                                     label capacity=pending
        │          pass)
        │
        │ watch labelled Pods, ReplicaSets, Deployments
        │ release: one merge patch per Pod
        │
 Ballast leader (holder of Lease ballast-leader)
   Deployment reconciler: floor decisions
   safety valve: GateSlow at 60 s, release with no constraint at 120 s

 Ungated Pod ──► kube-scheduler ──► node (Karpenter or Cluster Autoscaler adds one if none fits)

 Every replica: webhook, certificate Secret ballast-webhook-cert, caBundle upkeep.
 Only the leader: the two reconcilers.
```

A Pod's path through Ballast:

1. The ReplicaSet controller creates a Pod. The API server calls the mutating webhook
   `pods.ballast.io` only if the Pod has the `ballast.io/on-demand` annotation and
   a ReplicaSet controller owner (`matchConditions`, evaluated in the API server).
2. The webhook checks that the leader Lease is fresh, then adds the scheduling gate
   `ballast.io/capacity` and the label `ballast.io/capacity=pending`. The scheduler
   skips gated Pods.
3. The leader's Deployment reconciler sees the new Pod (its cache only holds Pods with the label),
   computes the floor for the Deployment and decides On-Demand or "others" for each gated Pod.
4. It releases each Pod with one JSON merge patch that removes the gate, writes the node affinity,
   sets the label to `on-demand`, `spot` or `none`, and sets the deletion cost on floor Pods.
5. The scheduler places the Pod under the new constraint. Karpenter or Cluster Autoscaler adds a
   node if none fits.

A separate per-Pod reconciler (the safety valve) watches how long each Pod has been gated and
releases it with no constraint after `--gate-timeout` (120 s).

## Why scheduling gates

The decision "is this Pod a floor Pod?" depends on the other Pods of the same ReplicaSet: how many
floor Pods are already live, and which gated Pods are oldest. Several designs were rejected:

| Option | Why not |
|---|---|
| Decide in the webhook at CREATE | The webhook would have to count the ReplicaSet's Pods on every call. Concurrent CREATEs to different webhook replicas race and both pick On-Demand, and a slow webhook delays every Pod creation. |
| Evict and recreate Pods that landed on the wrong capacity | Disruptive (a restart per correction), and the replacement can land wrong again. |
| Two Deployments per service (On-Demand and Spot) | Doubles manifests, splits HPA, and makes rollouts two rollouts. |
| `topologySpreadConstraints` on the capacity-type label | Spreads by ratio (`maxSkew`), it can't express "at least 2", and it uses only one provisioner's label key. |
| Provisioner features (Karpenter NodePool weights, separate node groups) | Cluster-wide, not per workload, and tied to one provisioner. |

Scheduling gates (GA since Kubernetes 1.30) give a window between "the Pod exists" and "the
scheduler may place it". In that window the API server still allows adding node affinity and
`nodeSelector` to the Pod (see "Patch strategy" below). A single leader with a full view
of the ReplicaSet makes every decision, so there is no race between webhook replicas, and the
webhook itself stays trivial: add a gate and a label, nothing else.

The cost is latency: a Pod waits for the leader to release it. In normal operation that's well
under a second. The safety valve bounds the worst case at 120 s.

## Leader election and fail-open

Every replica serves the webhook. Only the holder of the Lease `ballast-leader` (in the release
namespace; `--leader-election-id` and `--leader-election-namespace`) runs the reconcilers. Leader
election uses controller-runtime's Lease lock with its default timings (15 s lease duration, 10 s
renew deadline, 2 s retry period). That Lease is the only one Ballast creates or updates. A replica that shuts
down cleanly releases the Lease, so another replica takes over within a few seconds instead of
waiting for the 15 s to run out.

The webhook must never gate a Pod that no leader will release. Ballast ties webhook readiness to the
Lease:

- `/readyz` passes only if the serving certificate is loaded and the Lease is fresh:
  `holderIdentity` is set and `renewTime + leaseDurationSeconds` is in the future.
- If no leader is alive, the Lease goes stale, every replica turns NotReady, the Service
  `ballast-webhook` has no endpoints, the API server can't reach the webhook, and
  `failurePolicy: Ignore` admits the Pod unchanged. That's fail-open: Pods are created ungated and
  schedule as if Ballast weren't installed.
- Readiness probes lag (the chart probes every 5 s and needs 3 failures), so the webhook handler
  also checks the Lease on every request and skips gating if it's stale
  (`ballast_webhook_requests_total{result="stale-leader"}`). Each replica caches the Lease read for
  2 s, so a burst of Pod creations costs one API read.
- Any error inside the handler (a Pod it can't decode, a Lease it can't read) also admits the Pod
  unchanged. The webhook never rejects a Pod.

There is one window this doesn't cover. If the leader dies without releasing the Lease, the Lease
stays fresh until `leaseDurationSeconds` after its last renewal. Pods created in that window are
gated, and a new leader releases them once it takes over. If no replica comes back at all, those
Pods stay gated until someone removes the gate by hand (see "kubectl recipes" in
[operations.md](operations.md)).

The webhook's other settings follow the same principle: `timeoutSeconds: 5`, `sideEffects: None`,
`reinvocationPolicy: Never`, and an `objectSelector` that excludes Ballast's own Pods
(`app.kubernetes.io/name NotIn [ballast]`) so Ballast can always start. By default the
`namespaceSelector` also excludes `kube-system`.

## Webhook certificate

By default the chart doesn't ship a certificate and Ballast doesn't need cert-manager: the
controller manages its own TLS (`webhook.tls.mode: self-managed`). Clusters that prefer to drop
Ballast's `secrets` and `mutatingwebhookconfigurations` write RBAC can instead pass `--cert-dir`
(chart `webhook.tls.mode: external` with `webhook.tls.secretName` and optional
`webhook.tls.webhookAnnotations`, e.g. for cert-manager), in which case controller-runtime loads
and watches `tls.crt`/`tls.key` from disk and Ballast does not start `certs.Manager`.

In self-managed mode:

| Item | Value |
|---|---|
| Storage | Opaque Secret `ballast-webhook-cert` in the release namespace (`--cert-secret-name`), keys `ca.crt`, `ca.key`, `tls.crt`, `tls.key`. Ballast creates it if it's missing; if it exists with no usable data (for example created empty by the chart) Ballast fills it in. It's the only Secret Ballast reads or writes, always as type `Opaque`; a Secret of any other type under that name is left alone and the sync fails until it's removed. |
| Keys | ECDSA P-256 |
| CA | Self-signed, CN `ballast-webhook-ca`, valid 10 years |
| Serving certificate | Signed by that CA, valid 1 year, DNS names `ballast-webhook`, `ballast-webhook.<ns>`, `ballast-webhook.<ns>.svc` and `ballast-webhook.<ns>.svc.cluster.local` (from `--webhook-service-name`) |
| Who does it | Every replica, not only the leader. The first replica to start creates the Secret; replicas that lose a concurrent `Create` immediately re-read the winning Secret, and transient sync failures retry with short exponential backoff. |
| Reload | Every replica reads the Secret at start and every 30 s, and serves whatever it holds. |
| Renewal | The serving certificate is reissued with the same CA when it's within 90 days of expiry or no longer matches the Service names. When the CA itself is within 90 days of expiry, Ballast generates a new CA and serving certificate while retaining the still-valid previous CA in `ca.crt` and `caBundle` until it expires (zero-downtime rollover). An unparseable CA is replaced from scratch. |
| caBundle | Every replica writes the CA into MutatingWebhookConfiguration `ballast` (`--webhook-config-name`) at start and every 30 s, so a reset by Helm or Argo CD is repaired within 30 s |

To force an immediate manual CA rotation, delete the Secret (or empty its `data`, which works without `create` permission)
and restart the Deployment
(`kubectl -n kube-system delete secret ballast-webhook-cert` then
`kubectl -n kube-system rollout restart deployment/ballast`). Ballast creates a new CA and serving
certificate and patches the caBundle. Without the restart the replicas pick up the new Secret on
their next 30 s sync; the restart makes it immediate. Because manual deletion removes the old CA,
expect up to about 30 s of fail-open unmanaged Pods until every replica serves the new certificate.
By contrast, the automatic CA replacement 90 days before expiry keeps both the new and still-valid
old CA in `caBundle` during rollover, avoiding TLS disruption. See "Failure modes" in
[operations.md](operations.md).

## Patch strategy

The release must do several things: remove the gate, write node affinity, set a label, and on
floor Pods set the deletion cost. If the gate came off in one write and the affinity followed in
another, the scheduler could place the Pod in between, and (case 4 below) the API server refuses
affinity changes once the gate is gone anyway. So the experiment behind v1 asked: which of these
does the API server allow on a gated Pod, and can they go in one patch?

The test `internal/apisemantics/gated_pod_test.go` creates Pods on a real kube-apiserver (envtest)
and applies JSON merge patches. Results on Kubernetes 1.32 and 1.36 API servers:

| # | Case | Result | Consequence for Ballast |
|---|---|---|---|
| 1 | Remove the gate and set required node affinity in one patch | Allowed | The release of a floor Pod (and a `spot-only` Pod) is a single write |
| 2 | Remove the gate and set preferred node affinity in one patch | Allowed | The release of a `spot-preferred` Pod is a single write |
| 3 | Append to an existing preferred affinity list while gated | Allowed | Ballast keeps the workload's own preferred terms and adds its two |
| 4 | Set preferred affinity after the gate is gone | Rejected | Affinity must be written in the same patch that removes the gate, never after |
| 5 | Add a `nodeSelector` key while gated | Allowed | `nodeSelector` would also work; Ballast uses affinity because a selector can't express an OR of two provisioners' labels |
| 6 | Add an OR term to a gated Pod's non-empty required `nodeSelectorTerms` | Rejected: "no additions/deletions to non-empty NodeSelectorTerms list are allowed" | When the Pod already has required affinity, Ballast can't add the Karpenter/EKS OR. It appends one expression for one provisioner instead (`--existing-affinity-provisioner`, behaviour rule 15) |
| 7 | Add an expression to an existing required term while gated | Allowed | The fallback in case 6 works |
| 8 | Add a `nodeSelector` key after the gate is gone | Rejected | Once released, a Pod's placement is final. No fallback is possible (behaviour rule 21) |
| 9 | Set `controller.kubernetes.io/pod-deletion-cost` on an ungated Pod | Allowed | The annotation can be set at release or any time later |

Once a Pod is ungated, the only spec fields the API server still lets you change are container
`image`, `activeDeadlineSeconds`, additions to `tolerations`, and `terminationGracePeriodSeconds`.
Node selection isn't among them.

### One merge patch with an optimistic lock

Ballast releases a Pod with a single JSON merge patch that includes `metadata.resourceVersion`. A
merge patch replaces lists wholesale, so the patch carries the full new `schedulingGates` list
(every gate except Ballast's, or `null` if none remain) and the full new `nodeSelectorTerms` list.
Without a lock, a concurrent change to either list between Ballast's read and its write would be
silently overwritten. With `resourceVersion` in the patch, the API server rejects the write with a
409 Conflict if the Pod changed, and the controller requeues and decides again from fresh state.

A strategic merge patch or server-side apply wasn't used: `schedulingGates` merges by name under
strategic merge, but node selector terms don't have a merge key, and the lock is needed for those
anyway. One code path with one lock is simpler to reason about.

### Rerunning the experiment

The test fails if a Kubernetes release changes any of these rules, before the controller misbehaves.
It runs in `make test` and `scripts/ci-unit-test.sh` (where `BALLAST_REQUIRE_ENVTEST=1` makes a
missing envtest a failure, not a skip).

```sh
# Everything, with the envtest assets the Makefile downloads (Kubernetes 1.36.2):
make test

# Everything against another API server version:
make test ENVTEST_K8S_VERSION=1.32.0

# Only this test, against a specific API server version:
export KUBEBUILDER_ASSETS="$(bin/setup-envtest use 1.32.0 --bin-dir bin/envtest -p path)"
go test ./internal/apisemantics/ -run TestGatedPodPatchSemantics -v
```

`bin/setup-envtest` is installed by `make test` (or `make envtest-assets`). It downloads the
binaries from the upstream controller-tools release the first time; after that the cached copy in
`bin/envtest` is used offline.

With `-v`, each case logs the API server's error message (`patch error: ...`), so you can see the
exact wording of each rejection.

## Scope and scale

- The controller's Pod cache holds only Pods with the label `ballast.io/capacity`, so
  Pod memory grows with the number of managed Pods, not with cluster size. Deployments and
  ReplicaSets are cached cluster-wide (ReplicaSets on every replica, because of the field index;
  Deployments on the leader), and a cluster keeps up to 10 old ReplicaSets per Deployment, so the
  cache trims both before storing them (`controller.CacheOptions`). A Deployment keeps its
  identity, `spec.replicas` and only the two Ballast annotations of its Pod template; a ReplicaSet
  keeps its identity, its controller owner reference, the `deployment.kubernetes.io/revision`
  annotation, `spec.replicas` and `status.replicas`. Pod templates, labels and every other
  annotation are dropped, so a tenant can't fill the cache with large templates. A Ballast
  annotation value over 256 bytes is invalid anyway and only a 64-byte prefix is kept.
  `managedFields` are stripped from everything cached.
- Each controller (Deployment and gate) runs `--max-concurrent-reconciles` workers (default 4).
  controller-runtime never gives the same object to two workers; the per-Deployment Event and
  deficit bookkeeping is shared under a mutex and holds one entry per opted-in Deployment and
  reason, dropped when the Deployment is deleted or opts out. One reconcile sends at most 100
  release patches and requeues the rest at once at the back of the queue, so one huge Deployment
  can't hold a worker while other Deployments' Pods age towards the safety valve.
- Event notes and errors quote at most 64 bytes of any annotation value, so a hostile value can't
  push a note past the API server's 1 KiB limit.
- The API server evaluates `matchConditions` before calling the webhook, so Pods without the
  annotation or without a ReplicaSet owner cost no webhook round trip.
- Deployments, ReplicaSets and Pods are read from the cache; the only writes are Pod patches,
  Events, the Lease, the certificate Secret and the caBundle.
- The webhook (9443) and the metrics endpoint (8080) speak HTTP/1.1 only; HTTP/2 is turned off
  (rapid reset, CVE-2023-44487). With `--metrics-secure` (default) `/metrics` is HTTPS with a
  self-signed certificate generated in memory at start (nothing is written to disk), and every
  request needs a bearer token that passes a TokenReview and a SubjectAccessReview for `get` on the
  non-resource URL `/metrics`. `--metrics-secure=false` serves plain, unauthenticated HTTP for local
  runs. Probes on 8081 stay plain HTTP.

## Not in v1

| Feature | Status |
|---|---|
| StatefulSet support | Planned for the next release. The webhook doesn't gate StatefulSet Pods in v1. |
| Self-heal (replace Pods to restore the floor) | Not in v1. v1 reports a deficit metric and a `FloorDeficit` Event instead. |
| Fallback to the other capacity type after release | Impossible for the released Pod: node selection is immutable once the gate is gone (case 8). An opt-in fallback that replaces the Pod instead is on the roadmap. |

## Roadmap

Each item says why it isn't in v1 and what would make it worth doing.

### StatefulSet support (planned)

v1 decides per ReplicaSet: the webhook's `matchConditions` only match Pods owned by a ReplicaSet,
and the floor rules (behaviour rules 10 and 11) are written in terms of the newest ReplicaSet. A
StatefulSet has no ReplicaSet, so those rules need a StatefulSet equivalent (its update revision).
That's a separate change with its own envtest coverage, kept out of v1 so the Deployment path could
ship first. It's planned for the next release.

### Opt-in fallback for floor Pods that can't schedule (v2)

Today a floor Pod that finds no On-Demand capacity stays Pending (behaviour rule 21). The fallback
would, after a timeout, have Ballast delete the stuck Pod. The ReplicaSet creates a replacement, and
Ballast releases it without the required On-Demand term (at most a preferred On-Demand term), so it
can land on Spot and the workload keeps its replica count. OpenKruise WorkloadSpread's adaptive
reschedule works the same way.

Why not in v1:

- It breaks v1's rule that Ballast never deletes, evicts or moves a Pod (behaviour rule 22), and
  needs `delete` on Pods, which the RBAC deliberately leaves out. So it can only be opt-in, per
  Deployment.
- It needs per-Deployment cooldown memory: without it, the replacement is the oldest gated Pod and
  gets assigned On-Demand again, and the loop repeats. The memory has to survive a leader change, or
  the new leader starts the loop over.
- During the cooldown the floor is knowingly not met, so the deficit metric and Events need a way to
  say "below floor on purpose".

Trigger: a team on EKS managed node groups hits Pending floor Pods during an On-Demand shortage
(node group at max size, or no capacity for the instance type) and would rather run on Spot than
not run. With Karpenter a NodePool usually creates the On-Demand node, so the fallback matters much
less there.

### Ordered capacity subsets

A list of capacity tiers filled in order, each with its own count, for example On-Demand, then Spot,
then a third tier such as Fargate or reserved capacity. OpenKruise WorkloadSpread's subsets are the
model. v1 has two tiers, and "a floor on one, the rest on the other" covers them, so a general
subset list would add configuration and code paths nobody uses yet. Trigger: a third capacity tier
that workloads need to place a share of their Pods on.

### Floor check after a Spot interruption burst (low priority)

Floor Pods run on On-Demand, so a Spot reclaim doesn't remove them, and any deficit already shows in
`ballast_floor_deficit` and the `FloorDeficit` Event. The idea is a check after a burst of Spot
interruptions that confirms the floor still holds for every opted-in Deployment and records that as
an Event and a metric, so an incident review has a direct answer. Trigger: an incident where it
wasn't clear from the existing metrics whether the floor held during a Spot interruption.

# Ballast behaviour rules

This page lists every rule Ballast applies, with an example for each. If Ballast does something to
your Pods that this page doesn't explain, that's a bug: please report it.

Terms used throughout:

| Term | Meaning |
|---|---|
| Floor (F) | How many Pods of the Deployment's newest ReplicaSet must run on On-Demand capacity. Set by `ballast.io/on-demand`. |
| Floor Pod | A Pod Ballast released with a required On-Demand constraint. Label `ballast.io/capacity=on-demand`. |
| Other Pod | Any managed Pod that isn't a floor Pod. Its placement is set by `ballast.io/others`. Label `ballast.io/capacity=spot`. |
| Gated Pod | A Pod that still carries the scheduling gate `ballast.io/capacity`. The scheduler ignores it until the gate is removed. Label `ballast.io/capacity=pending`. |
| Release | The single patch in which Ballast removes its gate and writes the capacity constraint. See "Patch strategy" in [design.md](design.md). |
| Newest ReplicaSet | The Deployment's ReplicaSet with the highest `deployment.kubernetes.io/revision` annotation. |

The `ballast.io/capacity` label tells you where a Pod is in this lifecycle:

| Label value | Set by | Meaning |
|---|---|---|
| `pending` | webhook, at Pod CREATE | Gated, waiting for the controller |
| `on-demand` | controller, at release | Floor Pod, required On-Demand node affinity |
| `spot` | controller, at release | Other Pod, Spot affinity per the `others` annotation |
| `none` | controller, at release | Released with no capacity constraint (safety valve, invalid annotation, opt-out, unsupported owner) |

The label records Ballast's decision, not where the Pod ended up. A `spot-preferred` Pod that the
scheduler put on an On-Demand node is still labelled `spot`. To see the actual capacity, look at the
node (see "kubectl recipes" in [operations.md](operations.md)).

## Opting in

### Rule 1. The annotations go on the Pod template, not on the Deployment

Ballast reads `spec.template.metadata.annotations`. Annotations on the Deployment's own `metadata`
are ignored.

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: checkout
  # annotations here do nothing for Ballast
spec:
  replicas: 4
  template:
    metadata:
      annotations:
        ballast.io/on-demand: "2"          # required: "2" (count) or "30%" (percent of replicas)
        ballast.io/others: spot-preferred   # optional: spot-preferred (default) or spot-only
```

Because the annotations are part of the Pod template, adding, changing or removing either of them
starts a rolling update of the Deployment. There is no way to change the floor without a rollout.
Changing `spec.replicas` (by hand or by an HPA) does not start a rollout; the floor is recomputed on
the next reconcile (rules 4 and 12).

### Rule 2. `ballast.io/on-demand` is required and takes a count or a percentage

Without this annotation Ballast does nothing. It accepts two forms:

| Form | Example | Floor |
|---|---|---|
| Whole number `N` (0 or more) | `"2"` | `min(N, replicas)` |
| Whole percentage `P%` (0 to 100) | `"30%"` | `ceil(replicas × P / 100)` |

Spaces around the value are ignored (`" 2 "` and `"30 %"` are accepted). Quote the value in YAML:
annotation values must be strings, and `on-demand: 2` (unquoted) fails Kubernetes validation.

### Rule 3. A percentage is of `spec.replicas`, rounded up

| `spec.replicas` | Annotation | Floor |
|---|---|---|
| 4 | `"30%"` | `ceil(1.2)` = 2 |
| 10 | `"30%"` | `ceil(3.0)` = 3 |
| 1 | `"1%"` | `ceil(0.01)` = 1 |
| 3 | `"50%"` | `ceil(1.5)` = 2 |
| 6 | `"100%"` | 6 (every Pod On-Demand) |

Rounding up means any non-zero percentage puts at least one Pod on On-Demand.

### Rule 4. An absolute count is capped at `spec.replicas`

`"5"` on a Deployment with `replicas: 3` gives a floor of 3, not 5. Ballast never asks for more
floor Pods than the Deployment wants Pods. If the Deployment later scales to 8, the floor becomes 5.

### Rule 5. A floor of 0 is valid

`"0"` and `"0%"` give a floor of 0. Every Pod is an other Pod, so `others` decides where all of them
go. Use `on-demand: "0"` with `others: spot-only` to keep a whole Deployment on Spot.

### Rule 6. `spec.replicas` unset counts as 1; `replicas: 0` gives a floor of 0

Kubernetes defaults an unset `spec.replicas` to 1, and Ballast does the same. A Deployment scaled to
0 has a floor of 0 (and no Pods to place).

### Rule 7. An invalid `on-demand` value releases the Pods with no constraint

Values Ballast rejects:

| Value | Why |
|---|---|
| `""` | empty |
| `"-1"` | negative |
| `"+2"`, `"+30%"` | sign not allowed |
| `"1.5"`, `"2.0"` | not a whole number |
| `"two"` | not a number |
| `"150%"` | percentage above 100 |
| `"12.5%"` | percentage not a whole number |
| anything longer than 256 bytes | too long, even if it would parse (for example zero-padded) |

When the value is invalid, Ballast does not guess. It releases every gated Pod of that Deployment
with no capacity constraint (label `capacity=none`, counter reason `invalid-annotation`) and records a
Warning Event `InvalidAnnotation` on the Deployment. The Pods schedule wherever the scheduler puts
them, exactly as if Ballast weren't installed.

Note that the webhook still gates these Pods at CREATE, because it only checks that the annotation
exists. They are released on the controller's next reconcile, normally within a second.

Events and logs quote at most the first 64 bytes of an invalid value, followed by `…`.

### Rule 8. `ballast.io/others` is optional; an invalid value falls back to `spot-preferred`

| Value | Meaning |
|---|---|
| absent or `""` | `spot-preferred` (the default) |
| `spot-preferred` | Other Pods prefer Spot nodes but may run on On-Demand |
| `spot-only` | Other Pods must run on Spot nodes |
| anything else, including `Spot-Only` or `spot` | Warning Event on the Deployment, then treated as `spot-preferred` |

Values are case-sensitive. An invalid `others` value doesn't block anything: the floor still
applies, and other Pods get the default.

## What happens to the other Pods

### Rule 9. `spot-preferred` and `spot-only` behave as follows

| | `spot-preferred` (default) | `spot-only` |
|---|---|---|
| Constraint written | Preferred node affinity, weight 100, on `karpenter.sh/capacity-type=spot` and `eks.amazonaws.com/capacityType=SPOT` | Required node affinity on Spot (`karpenter.sh/capacity-type=spot` OR `eks.amazonaws.com/capacityType=SPOT`) |
| Spot capacity exists | Pod normally lands on a Spot node | Pod lands on a Spot node |
| Spot capacity unavailable | Pod runs on On-Demand. It stays there after Spot comes back; Ballast never moves a running Pod | Pod stays Pending until a Spot node with room exists |
| Choose it when | The workload must run first and cost second. Most services. | Running on On-Demand above the floor is worse than not running, for example a batch-style consumer that can wait |

Details behind the table:

- Preferred affinity is a score, not a filter. kube-scheduler adds it to the other scoring plugins,
  so on an existing cluster a Spot node with room usually wins, but not always.
- Karpenter treats preferred affinity as a requirement first and relaxes it only when it can't
  launch a matching node, so with Karpenter a `spot-preferred` Pod that needs a new node gets a
  Spot node if the NodePool allows Spot.
- Cluster Autoscaler on EKS managed node groups chooses which group to grow with its expander, not
  with preferred affinity. A `spot-preferred` Pod that triggers a scale-up can get an On-Demand
  node.
- With `spot-only`, a Karpenter NodePool must allow `spot` in its `karpenter.sh/capacity-type`
  requirement, or an EKS cluster must have a Spot managed node group, otherwise the other Pods
  never schedule.

Example: `replicas: 5`, `on-demand: "2"`, `others: spot-only`, and the Spot node group can't launch
nodes in any zone. Two Pods run on On-Demand. Three Pods stay Pending with `capacity=spot` until
Spot capacity returns. Ballast doesn't change them to On-Demand (rule 21).

## Choosing the floor Pods

### Rule 10. Only gated Pods of the newest ReplicaSet can become floor Pods, oldest first

On every reconcile of a Deployment, Ballast:

1. Computes the floor F (rules 2 to 6).
2. Finds the newest ReplicaSet (highest `deployment.kubernetes.io/revision`).
3. Counts D, the live floor Pods already in the newest ReplicaSet. Live means not terminating and not
   in phase `Succeeded` or `Failed`. A floor Pod that's still Pending (for example waiting for an
   On-Demand node) counts as live.
4. Sorts the newest ReplicaSet's gated Pods by `creationTimestamp`, then by name, and releases the
   first `F - D` of them as floor Pods. The rest are released as other Pods.
5. Releases gated Pods of any older ReplicaSet as other Pods.

Example: `replicas: 3`, `on-demand: "2"`, a fresh Deployment. The ReplicaSet creates `web-a`, `web-b`
and `web-c` at the same second. D is 0, so the two Pods first by name, `web-a` and `web-b`, become
floor Pods and `web-c` becomes an other Pod.

Example: one floor Pod of the same Deployment is deleted. D drops to 1, the ReplicaSet creates a
replacement, and the replacement becomes a floor Pod because `F - D` is 1.

### Rule 11. During a rolling update the newest ReplicaSet must reach the floor on its own

Floor Pods of older ReplicaSets don't count towards the newest ReplicaSet's floor. The new version
gets its own On-Demand Pods from the start, instead of depending on Pods that are about to be
removed. The cost is that a rollout can run up to 2 × F On-Demand Pods at once.

Worked example: `replicas: 4`, `on-demand: "2"`, default strategy (`maxSurge: 25%` and
`maxUnavailable: 25%`, which are 1 Pod each at 4 replicas). Old ReplicaSet A runs 2 floor Pods and
2 other Pods. You change the image.

| Step | What the Deployment controller does | Ballast | A (floor + other) | B (floor + other) | On-Demand Pods |
|---|---|---|---|---|---|
| 0 | Steady state | | 2 + 2 | 0 + 0 | 2 |
| 1 | Creates B's first Pod, removes one A Pod. Deletion cost picks an other Pod (rule 13) | B has D = 0, so B's Pod is a floor Pod | 2 + 1 | 1 + 0 | 3 |
| 2 | B's Pod is ready: creates B's second Pod, removes an A other Pod | `F - D` = 1, so another floor Pod | 2 + 0 | 2 + 0 | 4 (= 2 × F) |
| 3 | Creates B's third Pod, removes an A floor Pod | D = F, so an other Pod | 1 + 0 | 2 + 1 | 3 |
| 4 | Creates B's fourth Pod, removes the last A Pod | other Pod | 0 + 0 | 2 + 2 | 2 |

The exact order depends on readiness timing, but the peak stays at 2 × F: the old ReplicaSet never
has more than F floor Pods and the new one never gets more than F. Size On-Demand capacity (or
NodePool limits) for 2 × F of every opted-in Deployment that may roll at the same time.

A rollback (`kubectl rollout undo`) makes the Deployment controller give the restored ReplicaSet a
new, higher revision, so the restored ReplicaSet becomes the newest one and follows this same rule.

## Scaling

### Rule 12. Scaling up fills the floor first

New Pods are gated and go through rule 10. If F grew (percentage floor, or count floor that was
capped by replicas), the new Pods fill the gap before any of them become other Pods.

Example: `on-demand: "50%"`, scaled from 2 to 6 replicas by an HPA. Before: F = 1, D = 1. After: F = 3,
so the first two of the four new Pods become floor Pods and the other two become other Pods.

Ballast never changes a Pod that's already released. If F grows but the ReplicaSet can't create
the new Pods (for example a ResourceQuota blocks them), nothing is gated and nothing changes; the
floor counts only the Pods that exist (rule 22).

### Rule 13. Scaling down prefers to remove other Pods, but it's best-effort

Ballast sets `controller.kubernetes.io/pod-deletion-cost: "100"` on every floor Pod (the value is
the controller flag `--on-demand-deletion-cost`). Other Pods have no cost, which Kubernetes treats as
0. When the ReplicaSet controller scales down, it removes lower-cost Pods first, so other Pods go
before floor Pods.

Deletion cost is one of several sort keys, and not the first. The ReplicaSet controller ranks Pods
for deletion in this order:

1. Not yet scheduled before scheduled.
2. Pending, then Unknown, then Running.
3. Not ready before ready.
4. Lower `pod-deletion-cost` before higher.
5. Then more Pods on the same node, shorter time ready, more restarts, newer Pod.

So readiness beats cost. Example: `replicas: 4`, `on-demand: "2"`, one floor Pod is not ready
(failing its readiness probe) and all other Pods are ready. Scaling to 3 removes the not-ready floor
Pod, not an other Pod. D drops to 1, the remaining 3 Pods hold 1 floor Pod, and Ballast reports a
deficit of 1 (rule 22). Nothing replaces it until the newest ReplicaSet creates another Pod.

Deletion cost only orders Pods inside one ReplicaSet. During a rollout the Deployment controller
decides how many Pods each ReplicaSet keeps; cost then picks which Pods inside each one go.

## The constraint Ballast writes

### Rule 14. Required constraints use both provisioners' labels, OR'd

Ballast doesn't know or care which provisioner made a node. It writes constraints that match both
label conventions:

| Provisioner | Label key | On-Demand value | Spot value |
|---|---|---|---|
| Karpenter | `karpenter.sh/capacity-type` | `on-demand` | `spot` |
| EKS managed node groups | `eks.amazonaws.com/capacityType` | `ON_DEMAND` | `SPOT` |

For a floor Pod (and a `spot-only` other Pod) that has no required node affinity of its own, Ballast
writes two node selector terms. Kubernetes ORs terms, so the Pod can run on a node from either
provisioner:

```yaml
affinity:
  nodeAffinity:
    requiredDuringSchedulingIgnoredDuringExecution:
      nodeSelectorTerms:
        - matchExpressions:
            - {key: karpenter.sh/capacity-type, operator: In, values: [on-demand]}
        - matchExpressions:
            - {key: eks.amazonaws.com/capacityType, operator: In, values: [ON_DEMAND]}
```

For a `spot-preferred` other Pod, Ballast appends two preferred terms, one per label key, each with
weight 100. Any preferred terms the Pod already has are kept.

### Rule 15. A Pod that already has required node affinity gets one label key only

The API server refuses to add a term to a gated Pod's non-empty `nodeSelectorTerms` list (verified,
see "Patch strategy" in [design.md](design.md)). It does allow adding an expression to an
existing term. So when the Pod template already has required node affinity, Ballast appends one
expression, for one label key, to every existing term. The key comes from the controller flag
`--existing-affinity-provisioner`:

| Flag value | Expression appended for a floor Pod |
|---|---|
| `eks` (default) | `eks.amazonaws.com/capacityType In [ON_DEMAND]` |
| `karpenter` | `karpenter.sh/capacity-type In [on-demand]` |

Example: the template requires `kubernetes.io/arch In [arm64]`. With the default flag the floor Pod
ends up with:

```yaml
nodeSelectorTerms:
  - matchExpressions:
      - {key: kubernetes.io/arch, operator: In, values: [arm64]}
      - {key: eks.amazonaws.com/capacityType, operator: In, values: [ON_DEMAND]}
```

Consequence: on a cluster with both provisioners, such a Pod can only land on nodes of the one
provisioner the flag names. If the flag names a provisioner whose nodes don't exist in the cluster,
the Pod stays Pending forever (rule 21). Set `--existing-affinity-provisioner` to the provisioner
that runs your On-Demand and Spot capacity. On a Karpenter-only cluster, set it to `karpenter`.

The flag applies only to Pods with existing required node affinity. A `nodeSelector` in the
template isn't node affinity and doesn't trigger this rule.

### Rule 16. The release is one patch, and it keeps everything else on the Pod

The release patch, applied with an optimistic lock on `resourceVersion`:

- removes the `ballast.io/capacity` scheduling gate and keeps any other gates,
- writes the node affinity from rules 14 and 15 (nothing for `capacity=none`),
- sets the label `ballast.io/capacity` to `on-demand`, `spot` or `none`,
- on floor Pods, sets `controller.kubernetes.io/pod-deletion-cost: "100"`,
- leaves every other field alone.

A Normal Event `Released` on the Pod records the decision, for example:

```text
on-demand (floor 2 of 4 replicas from ballast.io/on-demand=2; newest ReplicaSet checkout-7d9c5b8f6)
spot (others=spot-preferred; floor 2 of 4 replicas is 2)
```

If the patch fails with a 409 Conflict (the Pod changed since Ballast read it), nothing is written;
Ballast reads the Pod again about a second later and decides from the new state.

A Deployment with more than 100 gated Pods is released 100 Pods per pass, oldest first, each pass
straight after the previous one, so other Deployments aren't kept waiting behind it. The decisions
are the same as in one pass. The floor in the Event is written in canonical form (`"007"` shows as
`7`).

`--on-demand-deletion-cost=0` turns the deletion cost off.

If another scheduling gate is still on the Pod after the release (added by another webhook), the
Pod stays unschedulable until that gate's owner removes it. Ballast's decision is already written.

## Safety valve

### Rule 17. A Pod gated for 60 s raises a warning; at 120 s it's released with no constraint

A separate per-Pod check runs alongside the Deployment logic:

| Gated for | What Ballast does |
|---|---|
| 60 s (`--gate-warn-after`) | Warning Event `GateSlow` on the Pod and `ballast_gate_slow_total` +1, once per Pod per leader |
| 120 s (`--gate-timeout`) | Releases the Pod with no constraint (`capacity=none`, reason `timeout`) and a Warning Event `GateTimeout` |

Time is measured from the Pod's `creationTimestamp`. A Pod normally waits well under a second.
Long waits mean the leader is overloaded, the API server is slow, or the release patch keeps
failing. While a leader is running, the safety valve makes sure Ballast can delay a Pod by at most
about two minutes, never block it. The safety valve runs on the leader too, so if no replica is
running at all, gated Pods wait until one comes back (see "Failure modes" in
[operations.md](operations.md)).

The safety valve also releases (with no constraint, reason `unsupported-owner`) any gated Pod whose
owner chain doesn't lead to a Deployment, after a 10 s grace period that lets a new ReplicaSet or
Deployment reach the controller's cache: see rule 19.

`--gate-warn-after` must be greater than 0 and less than `--gate-timeout`, or Ballast refuses to
start.

## Opting out

### Rule 18. Removing the `on-demand` annotation releases the remaining gated Pods with no constraint

Removing `ballast.io/on-demand` from the template starts a rollout (rule 1). New Pods have
no annotation, so the webhook doesn't gate them. Any Pods of older ReplicaSets that are still gated
at that moment are released with no constraint (`capacity=none`, reason `opted-out`).

Pods released before the opt-out keep the constraint and label Ballast wrote, until the rollout
replaces them. Ballast doesn't edit them (it couldn't: rule 21).

## Which Pods Ballast manages

### Rule 19. Only Pods of a Deployment, owned through a ReplicaSet, are managed

| Pod's controller owner | Gated by the webhook? | What happens |
|---|---|---|
| ReplicaSet owned by a Deployment | Yes | Managed by the rules on this page |
| ReplicaSet with no Deployment owner (a bare ReplicaSet, or one owned by something else such as an Argo Rollouts `Rollout`) | Yes (the webhook only sees the ReplicaSet) | Released with no constraint about 10 s after creation, reason `unsupported-owner` |
| StatefulSet | No | Ignored, even with the annotation. StatefulSet support is planned for the next release |
| Job, CronJob | No | Ignored, even with the annotation |
| DaemonSet | No | Ignored, even with the annotation |
| None (bare Pod) | No | Ignored, even with the annotation |

The webhook checks two things before it gates a Pod: the `ballast.io/on-demand` annotation
is present, and the Pod's controller owner reference is an `apps/v1` ReplicaSet. The API server
evaluates both as `matchConditions` first, so for any other Pod the webhook isn't even called.

### Rule 20. Pods the webhook didn't gate are never managed

Ballast only manages Pods that carry its label, and only the webhook adds the label. These Pods are
never managed:

- Pods created before the Deployment opted in. In practice the opt-in rollout replaces them.
- Pods created while the webhook was unavailable or the leader Lease was stale (the webhook fails
  open, see "Leader election and fail-open" in [design.md](design.md)). They run wherever the
  scheduler puts them until something replaces them.
- Pods in namespaces the webhook's `namespaceSelector` excludes. By default that's `kube-system`.

Unmanaged Pods don't count as floor Pods. If the floor matters during an incident, check for them
with `kubectl get pods -n <ns> -L ballast.io/capacity` (an empty column means unmanaged)
and delete them so the ReplicaSet recreates them through the webhook.

## Limits in v1

### Rule 21. Once a Pod is released, its placement can't change, and there is no fallback

After the gate is gone, Kubernetes forbids changes to `nodeSelector` and node affinity (verified, see
"Patch strategy" in [design.md](design.md)). So Ballast's decision is final for the Pod's lifetime:

- If On-Demand capacity is short, floor Pods stay Pending. Ballast doesn't fall back to Spot.
- If Spot capacity is short, `spot-only` other Pods stay Pending. Ballast doesn't fall back to
  On-Demand.
- A `spot-preferred` Pod that landed on On-Demand stays there.

The only way to change a released Pod's placement is to delete it. Its replacement goes through
the webhook and the rules again.

### Rule 22. No self-heal: a deficit is reported, not repaired

Ballast never deletes, evicts or moves a Pod. That covers both directions: it doesn't recreate Pods
to restore the floor, and it doesn't move a `spot-preferred` Pod from On-Demand back to Spot after a
Spot interruption is over. If the newest ReplicaSet has fewer live floor Pods than it should,
Ballast reports it and waits for the next Pod the ReplicaSet creates.

Deficit = `max(0, min(F, size of the newest ReplicaSet) - D)`, computed after each reconcile. The
size is the larger of the newest ReplicaSet's `status.replicas` (which counts every Pod it owns,
labelled or not) and the number of live Ballast-labelled Pods Ballast sees in it. So unmanaged Pods
(rule 20) do count as Pods of the ReplicaSet, and since they are never On-Demand floor Pods they show
up as deficit.

Ways a deficit appears:

- A scale-down removed a not-ready floor Pod (rule 13).
- The safety valve released a Pod with no constraint (rule 17) when it should have been a floor Pod.
- Pods of the newest ReplicaSet were created while the webhook failed open, or before opt-in (rule 20).

When the deficit is above 0, Ballast sets `ballast_floor_deficit{namespace,deployment}` at once. If
the deficit is still there 30 s later (new Pods may simply not be in Ballast's cache yet), it
records a Warning Event `FloorDeficit` on the Deployment, and repeats the same Event at most every
10 minutes. `InvalidAnnotation` Events are rate-limited the same way. The deficit closes on its own when the ReplicaSet
next creates a Pod (scale-up, replacement, rollout). To close it now, either delete one of the
Deployment's other Pods (`capacity=spot`), whose replacement becomes a floor Pod, or run
`kubectl rollout restart deployment/<name>`, which builds a new ReplicaSet that reaches the floor on
its own (rule 11). See "Metrics" in [operations.md](operations.md).

## What the workload owns

### Rule 23. Don't set your own capacity-type selectors

Don't put `karpenter.sh/capacity-type` or `eks.amazonaws.com/capacityType` in the template's
`nodeSelector` or node affinity of an opted-in Deployment. Ballast adds its own requirement on top.
If yours says Spot and Ballast's says On-Demand, no node satisfies both and the floor Pods are
unschedulable forever. Let the two annotations express the capacity choice.

### Rule 24. Spot taints and tolerations are the workload's job

Ballast writes node affinity only. It doesn't add tolerations. If your Spot nodes are tainted (for
example a Karpenter NodePool with a `spot=true:NoSchedule` taint), add the matching toleration to
the Pod template yourself. Without it, `spot-only` Pods stay Pending and `spot-preferred` Pods end
up on On-Demand.

The same goes for any other placement rule (zones, architecture, topology spread): Ballast keeps
your rules and adds its own (rules 14 to 16).

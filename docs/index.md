# Ballast

Ballast keeps a minimum number of a Deployment's Pods on On-Demand nodes and puts the rest on Spot.
Ask for 2 of 6 Pods on On-Demand and a Spot interruption can't take the whole service down, while
the other 4 run on cheaper Spot nodes.

It works with Karpenter and with EKS managed node groups, and runs as one Deployment in
`kube-system`. Cluster operators run it; application teams only add annotations.

## Opt in

Add the annotations to `spec.template.metadata.annotations`, the Pod template, not the
Deployment's own metadata:

```yaml
spec:
  replicas: 6
  template:
    metadata:
      annotations:
        # Required. How many Pods must run on On-Demand:
        #   "2"   = 2 Pods (capped at spec.replicas)
        #   "30%" = 30% of spec.replicas, rounded up
        ballast.io/on-demand: "2"
        # Optional. Where the remaining Pods go:
        #   spot-preferred (default) = prefer Spot, run on On-Demand if no Spot capacity
        #   spot-only                = Spot only, stay Pending if no Spot capacity
        ballast.io/others: spot-preferred
```

With this, 2 Pods get required On-Demand node affinity and 4 Pods get a preference for Spot.

## Check where your Pods went

```sh
kubectl -n <namespace> get pods -l <your-selector> -L ballast.io/capacity
```

| `CAPACITY` | Meaning |
|---|---|
| `on-demand` | Counts toward the floor; required On-Demand affinity |
| `spot` | Above the floor; Spot preferred (or required with `spot-only`) |
| `pending` | Still gated; Ballast hasn't decided yet |
| `none` | Released with no constraint: invalid annotation, unsupported owner, or still gated after 120 s |

`kubectl -n <namespace> get events --field-selector reason=FloorDeficit` (or `InvalidAnnotation`,
`GateTimeout`) explains anything unexpected. Each Event is described in
[Rules and Examples](behaviour.md).

## How it works

1. A mutating webhook adds the scheduling gate `ballast.io/capacity` to each new Pod of an
   opted-in Deployment, so the scheduler waits.
2. The leader replica of the Ballast controller counts the Deployment's On-Demand Pods and decides,
   per gated Pod, On-Demand (floor) or Spot (others).
3. One patch removes the gate and writes node affinity on both `karpenter.sh/capacity-type` and
   `eks.amazonaws.com/capacityType`.
4. The scheduler, and Karpenter or Cluster Autoscaler, place the Pod under that constraint.
5. If Ballast is down, the webhook fails open and Pods are created ungated, as if Ballast weren't
   installed. A Pod still gated after 120 s is released with no constraint.

## What it manages

| Pod owner | Managed? |
|---|---|
| Deployment (through its ReplicaSet) | Yes |
| StatefulSet | No. Planned for the next release |
| ReplicaSet with no Deployment | No. Pods are released with no constraint |
| Job, CronJob, DaemonSet, bare Pod | No. Ignored even with the annotation |

## Where to read next

| Page | Read it for |
|---|---|
| [Rules and Examples](behaviour.md) | Every rule Ballast applies: annotation parsing, rollouts, scaling, deletion cost, safety valve, limits |
| [Design](design.md) | Architecture, why scheduling gates, leader election and fail-open, certificates, roadmap |
| [Operations](operations.md) | Install, upgrade, failure modes, metrics and alerts, Events, kubectl recipes, RBAC, uninstall |

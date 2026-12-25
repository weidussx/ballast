# Ballast

English | [简体中文](README.zh-CN.md)

Ballast keeps a minimum number of a Deployment's Pods on On-Demand nodes and puts the rest on Spot.
You add two annotations to the Pod template; Ballast makes sure that, for example, 2 of your 6
Pods always run on On-Demand capacity, so a Spot interruption can't take the whole service down,
while the other 4 run on cheaper Spot nodes.

It works with Karpenter and with EKS managed node groups, and runs as one Deployment in
`kube-system`.

## Why Ballast?

Balancing FinOps against availability (SLA) on Kubernetes has a longstanding gap: running stateless
services on Spot cuts compute spend, but preventing Spot interruptions from taking a service down
requires a guaranteed minimum floor of On-Demand Pods inside a single Deployment. Existing options
fall short:

| Approach | Limitation |
|---|---|
| **Karpenter NodePool weights / Cluster Autoscaler node groups** | Operate at the cluster or node-pool level; they cannot express a per-service minimum floor such as "at least 2 Pods or 30% on On-Demand". |
| **Splitting into two Deployments (On-Demand + Spot)** | Duplicates manifests, fragments HPA autoscaling, and doubles rollout and operational overhead. |
| **`topologySpreadConstraints`** | Balances proportionally via `maxSkew`, cannot guarantee an absolute minimum floor, and cannot target Karpenter (`karpenter.sh/capacity-type`) and EKS managed node group (`eks.amazonaws.com/capacityType`) labels together. |
| **Heavyweight workload suites (e.g. OpenKruise `WorkloadSpread`)** | Rely on custom CRDs and broader workload controllers, adding adoption and operational weight. |

Ballast closes this gap directly on standard Deployments with **zero CRDs** and **zero application
changes**—just two Pod template annotations—and **never evicts or restarts running Pods**, keeping
adoption and day-2 operational overhead minimal.

## Opt in

Add the annotations to `spec.template.metadata.annotations` (the Pod template, not the Deployment's
own metadata):

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: checkout
  namespace: payments
spec:
  replicas: 6
  selector:
    matchLabels: {app: checkout}
  template:
    metadata:
      labels: {app: checkout}
      annotations:
        # Required. How many Pods must run on On-Demand:
        #   "2"   = 2 Pods (capped at spec.replicas)
        #   "30%" = 30% of spec.replicas, rounded up
        ballast.io/on-demand: "2"
        # Optional. Where the remaining Pods go:
        #   spot-preferred (default) = prefer Spot, run on On-Demand if no Spot capacity
        #   spot-only                = Spot only, stay Pending if no Spot capacity
        ballast.io/others: spot-preferred
    spec:
      containers:
        - name: app
          image: example/checkout:1.4.2
```

With this Deployment, 2 Pods get required On-Demand node affinity and 4 Pods get a preference for
Spot. Check where they went:

```sh
kubectl -n payments get pods -l app=checkout -L ballast.io/capacity
```

The `CAPACITY` column shows `on-demand`, `spot`, `pending` (still being decided) or `none`
(released with no constraint, see [docs/behaviour.md](docs/behaviour.md)).

## How it works

```plantuml
@startuml
left to right direction
skinparam shadowing false
skinparam roundcorner 12
skinparam defaultFontName SansSerif
skinparam defaultFontSize 12
skinparam dpi 150
skinparam nodesep 30
skinparam ranksep 45
skinparam ArrowColor #475569
skinparam ArrowFontColor #334155
skinparam ArrowFontSize 11
skinparam ArrowThickness 1.3
skinparam PackageBorderColor #CBD5E1
skinparam PackageBackgroundColor #F8FAFC
skinparam PackageFontColor #0F172A
skinparam PackageFontStyle bold
skinparam RectangleBorderThickness 1.5
hide stereotype

skinparam rectangle<<workload>> {
  BackgroundColor #EEF2FF
  BorderColor #6366F1
  FontColor #1E1B4B
}
skinparam rectangle<<webhook>> {
  BackgroundColor #E0F2FE
  BorderColor #0284C7
  FontColor #0C4A6E
}
skinparam rectangle<<controller>> {
  BackgroundColor #DBEAFE
  BorderColor #2563EB
  FontColor #1E3A8A
}
skinparam rectangle<<scheduler>> {
  BackgroundColor #F1F5F9
  BorderColor #64748B
  FontColor #0F172A
}
skinparam rectangle<<ondemand>> {
  BackgroundColor #ECFDF5
  BorderColor #059669
  FontColor #064E3B
}
skinparam rectangle<<spot>> {
  BackgroundColor #FFFBEB
  BorderColor #D97706
  FontColor #78350F
}

package "Application Workload" {
  rectangle "**Deployment & ReplicaSet**\n<size:10>replicas: 6 | on-demand: 2\nothers: spot-preferred\nCreates new Pods</size>" as workload <<workload>>
}

package "Ballast (kube-system)" #F0F9FF {
  rectangle "**Mutating Webhook**\n<size:10>All replicas • Fail-open if Lease stale\nAdds scheduling gate & pending label</size>" as webhook <<webhook>>
  rectangle "**Leader Controller**\n<size:10>Lease holder • Counts newest RS floor\nAtomic patch: ungate + nodeAffinity + cost\nSafety valve: ungate at 120s timeout</size>" as controller <<controller>>
  webhook -down-> controller : "2. Watch gated Pod\n(scheduler waits)"
}

package "Kubernetes Placement" {
  rectangle "**kube-scheduler**\n<size:10>+ Karpenter / Cluster Autoscaler</size>" as scheduler <<scheduler>>
  rectangle "**On-Demand Nodes**\n<size:10>Floor Pods (required)\ne.g. 2 / 6 Pods</size>" as od <<ondemand>>
  rectangle "**Spot Nodes**\n<size:10>Other Pods (preferred / only)\ne.g. 4 / 6 Pods</size>" as spot <<spot>>
  scheduler -right-> od : "Floor not met\n(require On-Demand)"
  scheduler -right-> spot : "Floor met\n(Spot preferred / only)"
  spot .up.> od : "Fallback if spot-preferred\n(spot-only stays Pending)"
}

workload -right-> webhook : "1. Pod CREATE\n(AdmissionReview)"
controller -right-> scheduler : "3. Release Pod\n(one merge patch)"

@enduml
```

Ballast controls new Pods before they become schedulable; it does not evict or move running Pods.
If the webhook has no fresh leader, it fails open and admits the Pod ungated.

## Install

Ballast needs Kubernetes 1.31 or newer and runs in `kube-system`:

```sh
helm upgrade --install ballast charts/ballast -n kube-system \
  --set image.repository=ghcr.io/weidussx/ballast \
  --set image.tag=<tag>
```

`image.repository` must point to your container registry and `image.tag` is required. Build a
multi-platform image with `PUSH=1 IMAGE_REPOSITORY=<registry>/ballast PLATFORMS=linux/amd64,linux/arm64 sh scripts/build-image.sh`.
The registry credentials are supplied through Docker's normal login configuration. Argo CD needs
an `ignoreDifferences` entry for the webhook caBundle; see
"Argo CD" in [docs/operations.md](docs/operations.md). Every chart value is listed in
[charts/ballast/README.md](charts/ballast/README.md).

## Supported workloads

| Pod owner | Managed? |
|---|---|
| Deployment (through its ReplicaSet) | Yes |
| StatefulSet | No. Planned for the next release |
| ReplicaSet with no Deployment | No. Pods are released with no constraint |
| Job, CronJob, DaemonSet, bare Pod | No. Ignored even with the annotation |

What's planned after v1 (StatefulSets, an opt-in fallback for floor Pods stuck without On-Demand capacity, and more) is in "Roadmap" in [docs/design.md](docs/design.md#roadmap).

## Documentation

| Document | Read it for |
|---|---|
| [docs/behaviour.md](docs/behaviour.md) | Every rule Ballast applies, with examples: annotation parsing, rollouts, scaling, deletion cost, safety valve, limits |
| [docs/design.md](docs/design.md) | Architecture, why scheduling gates, leader election and fail-open, certificates, the patch strategy and the experiment behind it, roadmap |
| [docs/operations.md](docs/operations.md) | Install, upgrade, placement, sizing, metrics (with RBAC) and alerts, Events, kubectl recipes, RBAC and admission policies, NetworkPolicy, uninstall |
| [charts/ballast/README.md](charts/ballast/README.md) | Helm chart values |

## Development

Requires Go 1.27.4 or newer (`go.mod`). `make test` downloads the envtest binaries
(kube-apiserver and etcd, Kubernetes 1.36.2) into `bin/` through `bin/setup-envtest` and runs the
unit and envtest suites.

```sh
make test        # unit tests + envtest (real kube-apiserver), writes coverage.out
make vet         # go vet
make lint        # golangci-lint (.golangci.yml, version pinned in the Makefile)
make helm-lint   # helm lint --strict and helm template with 1, 2 and 3 replicas
make build       # bin/ballast for this machine
make image       # local image from Dockerfile (IMAGE, PLATFORMS, VERSION)
make help        # every target
```

Automated jobs can run `sh scripts/ci-go-checks.sh` and `sh scripts/ci-unit-test.sh`; both read
tool versions pinned in the Makefile.

`go test ./...` without `KUBEBUILDER_ASSETS` set skips the envtest tests instead of failing. Set
`BALLAST_REQUIRE_ENVTEST=1` to make a missing envtest a failure.

Layout:

| Path | Contents |
|---|---|
| `cmd/ballast` | The binary: flags, manager, webhook and reconciler wiring |
| `internal/policy` | Pure decision logic: annotation parsing, floor arithmetic, node affinity |
| `internal/webhook` | The Pod mutating webhook |
| `internal/controller` | Deployment reconciler, safety valve, release patch |
| `internal/certs` | Self-signed webhook certificate and caBundle |
| `internal/leader` | Lease freshness check used by the webhook and readiness |
| `internal/metrics` | Prometheus metrics |
| `internal/apisemantics` | envtest experiment pinning the API server rules Ballast relies on |
| `charts/ballast` | Helm chart |

## License

Ballast is available under the PolyForm Noncommercial License 1.0.0. Personal and other
noncommercial use is permitted under the terms in [LICENSE](LICENSE). Commercial use requires a
separate written license from the author; contact the repository owner through their GitHub profile.

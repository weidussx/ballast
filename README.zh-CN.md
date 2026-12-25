# Ballast

[English](README.md) | 简体中文

Ballast 为每个 Deployment 保持最低数量的 Pod 运行在 On-Demand（按需）节点上，其余 Pod 运行在 Spot（竞价）节点上。
只需在 Pod 模板中添加两个注解，Ballast 就能确保例如 6 个副本中始终有 2 个运行在 On-Demand 容量上，避免 Spot 中断导致整个服务不可用，同时让另外 4 个副本运行在更低成本的 Spot 节点上。

Ballast 同时支持 Karpenter 与 EKS Managed Node Groups，作为单个 Deployment 运行在 `kube-system` 命名空间中。

## 为什么需要 Ballast？

在 Kubernetes 中平衡 FinOps（成本优化）与高可用（SLA）长期存在一个空白：将无状态服务部署到 Spot 节点可以大幅降低计算成本，但为了防止 Spot 中断拖垮整个服务，需要在**同一个 Deployment 内**保证最低数量的 On-Demand 保底副本。现有方案各有局限：

| 方案 | 局限性 |
|---|---|
| **Karpenter NodePool 权重 / Cluster Autoscaler 节点组** | 作用在集群或节点池级别，无法精确表达单个微服务的保底要求（例如“至少 2 个或 30% 的副本运行在 On-Demand”）。 |
| **拆分为两个 Deployment（On-Demand + Spot）** | 配置清单翻倍、割裂 HPA 弹性伸缩，并使每次发布与运维成本翻倍。 |
| **`topologySpreadConstraints`** | 仅通过 `maxSkew` 按比例分散，无法保证绝对最小保底数，也无法同时兼容 Karpenter（`karpenter.sh/capacity-type`）和 EKS 托管节点组（`eks.amazonaws.com/capacityType`）两套标签体系。 |
| **重型工作负载套件（如 OpenKruise `WorkloadSpread`）** | 依赖自定义 CRD 和更庞杂的工作负载控制器栈，增加了落地与日常运维负担。 |

Ballast 直接基于标准 Deployment 填补了这一空白：**零 CRD**、**零应用代码改造**（仅需两个 Pod 模板注解），且**绝不驱逐或重启运行中的 Pod**，将接入与长期运维心智负担降到最低。

## 快速接入

将以下注解添加到 `spec.template.metadata.annotations`（即 Pod 模板中，而不是 Deployment 外层的 `metadata`）：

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
        # 必填。需要运行在 On-Demand 上的 Pod 保底数量：
        #   "2"   = 2 个 Pod（不超过 spec.replicas）
        #   "30%" = spec.replicas 的 30%，向上取整
        ballast.io/on-demand: "2"
        # 可选。其余 Pod 的调度策略：
        #   spot-preferred（默认）= 优先调度到 Spot，无 Spot 容量时可回退至 On-Demand
        #   spot-only             = 仅允许调度到 Spot，无 Spot 容量时保持 Pending
        ballast.io/others: spot-preferred
    spec:
      containers:
        - name: app
          image: example/checkout:1.4.2
```

在这个示例中，2 个 Pod 会获得 On-Demand 硬亲和（required），其余 4 个 Pod 会获得 Spot 软亲和（preferred）。可以通过以下命令查看分配结果：

```sh
kubectl -n payments get pods -l app=checkout -L ballast.io/capacity
```

`CAPACITY` 列会显示 `on-demand`、`spot`、`pending`（等待决策中）或 `none`（无约束放行，详见 [docs/behaviour.md](docs/behaviour.md)）。

## 工作原理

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

package "应用工作负载" {
  rectangle "**Deployment & ReplicaSet**\n<size:10>replicas: 6 | on-demand: 2\nothers: spot-preferred\n创建新 Pod</size>" as workload <<workload>>
}

package "Ballast (kube-system)" #F0F9FF {
  rectangle "**Mutating Webhook**\n<size:10>全副本运行 • Lease 过期时自动 Fail-Open\n注入调度门控与 pending 标签</size>" as webhook <<webhook>>
  rectangle "**Leader Controller**\n<size:10>Lease 主节点 • 统计最新 RS 保底数\n单次原子 Patch：摘门控 + 写 nodeAffinity + 写删除成本\n安全阀：超时 120s 无约束放行</size>" as controller <<controller>>
  webhook -down-> controller : "2. 监听受门控 Pod\n（调度器暂不调度）"
}

package "Kubernetes 调度与容量" {
  rectangle "**kube-scheduler**\n<size:10>+ Karpenter / Cluster Autoscaler</size>" as scheduler <<scheduler>>
  rectangle "**On-Demand 节点**\n<size:10>保底 Pod（硬约束）\n如 2 / 6 个 Pod</size>" as od <<ondemand>>
  rectangle "**Spot 节点**\n<size:10>其余 Pod（软约束 / 硬约束）\n如 4 / 6 个 Pod</size>" as spot <<spot>>
  scheduler -right-> od : "保底未满足\n（要求 On-Demand）"
  scheduler -right-> spot : "保底已满足\n（优先 / 仅限 Spot）"
  spot .up.> od : "spot-preferred 无 Spot 时回退\n（spot-only 保持 Pending）"
}

workload -right-> webhook : "1. Pod CREATE\n(AdmissionReview)"
controller -right-> scheduler : "3. 放行 Pod\n（单次 Merge Patch）"

@enduml
```

Ballast 仅在新 Pod 进入调度前进行决策与约束，不会驱逐或迁移正在运行的 Pod。
如果 Webhook 检测到当前没有存活的 Leader，会自动 Fail-Open 直接放行未加门控的 Pod。

## 安装

Ballast 需要 Kubernetes 1.31 及以上版本，默认安装在 `kube-system` 命名空间中：

```sh
helm upgrade --install ballast charts/ballast -n kube-system \
  --set image.repository=ghcr.io/weidussx/ballast \
  --set image.tag=<tag>
```

`image.repository` 需指向你的镜像仓库地址，且 `image.tag` 为必填项。可通过以下命令构建并推送多架构镜像：
`PUSH=1 IMAGE_REPOSITORY=<registry>/ballast PLATFORMS=linux/amd64,linux/arm64 sh scripts/build-image.sh`
（使用本机正常的 Docker 登录凭据）。如果使用 Argo CD 部署，需要为 Webhook 的 `caBundle` 配置 `ignoreDifferences`，详见 [docs/operations.md](docs/operations.md) 中的 “Argo CD” 章节。所有 Chart 配置项见 [charts/ballast/README.md](charts/ballast/README.md)。

## 支持的工作负载

| Pod 所属控制器 | 是否管理 |
|---|---|
| Deployment（通过其 ReplicaSet） | 是 |
| StatefulSet | 否（计划在下一版本支持） |
| 无 Deployment 归属的独立 ReplicaSet | 否（无约束放行） |
| Job、CronJob、DaemonSet、裸 Pod | 否（即使带有注解也会直接忽略） |

v1 之后的规划（StatefulSet 支持、On-Demand 容量不足时的可选降级等）见 [docs/design.md](docs/design.md#roadmap) 中的 “Roadmap”。

## 文档

| 文档 | 内容说明 |
|---|---|
| [docs/behaviour.md](docs/behaviour.md) | Ballast 的全部行为规则与示例：注解解析、滚动发布、扩缩容、删除成本、安全阀与边界限制 |
| [docs/design.md](docs/design.md) | 架构设计、为什么选用 Scheduling Gates、Leader 选举与 Fail-Open、证书管理、Patch 策略及 API 语义实验、路线图 |
| [docs/operations.md](docs/operations.md) | 安装、升级、部署拓扑、资源容量评估、指标（含 RBAC）与告警、Events、kubectl 排障命令、RBAC 与准入策略、NetworkPolicy、卸载 |
| [charts/ballast/README.md](charts/ballast/README.md) | Helm Chart 参数参考 |

## 本地开发

需要 Go 1.27.4 或更高版本（见 `go.mod`）。执行 `make test` 会通过 `bin/setup-envtest` 自动下载 envtest 二进制文件（Kubernetes 1.36.2 的 `kube-apiserver` 和 `etcd`）到 `bin/` 目录并运行全部单元测试与 envtest 集成测试。

```sh
make test        # 运行单元测试 + envtest（真实 kube-apiserver），输出 coverage.out
make vet         # 运行 go vet
make lint        # 运行 golangci-lint（使用 .golangci.yml，版本固定在 Makefile 中）
make helm-lint   # 对 1、2、3 副本执行 helm lint --strict 和 helm template
make build       # 构建本机可执行文件 bin/ballast
make image       # 基于 Dockerfile 构建本地镜像（支持 IMAGE、PLATFORMS、VERSION）
make help        # 查看全部 Makefile 目标
```

自动化流水线可直接执行 `sh scripts/ci-go-checks.sh` 和 `sh scripts/ci-unit-test.sh`，二者均复用 Makefile 中锁定的工具版本。

未设置 `KUBEBUILDER_ASSETS` 时直接运行 `go test ./...` 会跳过 envtest 用例而非报错；设置 `BALLAST_REQUIRE_ENVTEST=1` 则会将缺少 envtest 视为测试失败。

目录结构：

| 路径 | 说明 |
|---|---|
| `cmd/ballast` | 主程序入口：命令行参数、Manager、Webhook 与 Reconciler 组装 |
| `internal/policy` | 纯决策逻辑：注解解析、保底计算、节点亲和构造 |
| `internal/webhook` | Pod Mutating Webhook |
| `internal/controller` | Deployment Reconciler、安全阀与原子放行 Patch |
| `internal/certs` | 自签 Webhook 证书与 `caBundle` 维护 |
| `internal/leader` | 供 Webhook 与就绪探针使用的 Lease 新鲜度检查 |
| `internal/metrics` | Prometheus 指标定义 |
| `internal/apisemantics` | 固化 Ballast 依赖的 API Server 行为规则的 envtest 实验 |
| `charts/ballast` | Helm Chart |

## 许可证

Ballast 采用 PolyForm Noncommercial License 1.0.0 协议发布。个人及其他非商业用途可按 [LICENSE](LICENSE) 条款免费使用；商业使用需要获得作者的单独书面授权，请通过 GitHub 主页联系仓库所有者。

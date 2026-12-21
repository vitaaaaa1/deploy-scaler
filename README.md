# deploy-scaler

[![Tests](https://github.com/vitaaaaa1/deploy-scaler/actions/workflows/test.yml/badge.svg?branch=main)](https://github.com/vitaaaaa1/deploy-scaler/actions/workflows/test.yml)
[![E2E Tests](https://github.com/vitaaaaa1/deploy-scaler/actions/workflows/test-e2e.yml/badge.svg?branch=main)](https://github.com/vitaaaaa1/deploy-scaler/actions/workflows/test-e2e.yml)
[![Lint](https://github.com/vitaaaaa1/deploy-scaler/actions/workflows/lint.yml/badge.svg?branch=main)](https://github.com/vitaaaaa1/deploy-scaler/actions/workflows/lint.yml)
![Go](https://img.shields.io/badge/Go-1.26-00ADD8?logo=go&logoColor=white)
![controller--runtime](https://img.shields.io/badge/controller--runtime-v0.25-326CE5?logo=kubernetes&logoColor=white)
![License](https://img.shields.io/badge/license-Apache--2.0-blue)

一个基于 [Kubebuilder](https://book.kubebuilder.io) 的 Kubernetes Operator。

它用自定义资源 `Scaler` 描述**「什么时间段内、把目标工作负载的副本数下限调整到多少」**，然后持续把集群的实际状态向这个期望状态收敛。

```
业务时间窗口（直播 / 定时）  ──▶  Scaler CR  ──▶  HPA.minReplicas  或  Deployment.replicas
```

---

## 1. 解决什么问题

典型场景：直播业务有「开播即洪峰、下播即低谷」的强规律。

- 原生 HPA 只看**瞬时指标**（CPU / QPS），无法表达「直播开始前要提前预热到 3 副本」。
- 原生 CronHPA 只能表达「每天几点扩容」，无法感知**真实的开播时间**（业务侧才知道）。

deploy-scaler 的做法是：**把业务侧的时间窗口当成输入，翻译成 HPA 的 `minReplicas`（副本数下限）**。

它明确划分三种状态：

| 状态 | 判定条件 | 生效配置 |
|------|---------|---------|
| 直播中 | 当前时间落在 `scaler.com/live-start` ~ `scaler.com/live-end` 之间 | `type: prometheus` 触发器的 `scaling.minReplicas` |
| 定时窗口内 | 当前时间落在某个 `type: cron` 触发器的 `startSchedule` ~ `endSchedule` 之间 | 该 cron 触发器的 `scaling.minReplicas` |
| 空闲 | 以上都不满足 | `spec.restore.minReplicas`（兜底恢复值） |

一旦确定配置，只修改副本数**下限**，上界和具体的副本数仍然交给 HPA 自己去算 —— 这样既保住了 HPA 的弹性能力，又给了业务一个流量兜底。

---

## 2. 架构总览

```
cmd/main.go                         进程入口：解析 flag → 建 Manager → 组装依赖 → 启动
│
├── internal/controller/            控制循环（编排层，只做决策不干活）
│   ├── scaler_controller.go        Reconcile 主流程 + SetupWithManager + RBAC markers
│   ├── scaler_fetch.go             取 CR、调触发器评估
│   ├── scaler_annotation.go        把时间窗口写进 Annotation
│   ├── scaler_decision.go          根据时间窗口推导「该用哪套配置」
│   ├── scaler_scaling.go           真正执行扩缩容（带变更检测）
│   └── scaler_finalize.go          清理脏 Annotation + 更新 Status
│
├── internal/trigger/               触发器评估（业务判定层）
│   └── evaluator.go                Prometheus 查直播窗口 / Cron 判断是否在时段内
│
├── internal/prometheus/            外部系统适配层
│   └── client.go                   Prometheus HTTP API 客户端（Basic Auth）
│
├── internal/scaling/               执行层（对 K8s 资源的写操作）
│   └── scaler.go                   改 HPA.minReplicas / Deployment.replicas
│
├── internal/utils/utils.go         调试辅助（结构体转 JSON 打日志）
│
├── api/v1alpha1/                   CRD 类型定义
│   ├── scaler_types.go             ScalerSpec / ScalerStatus
│   ├── groupversion_info.go        GroupVersion = api.scaler.com/v1alpha1
│   └── zz_generated.deepcopy.go    自动生成，勿手改
│
└── config/                         Kustomize 部署清单
    ├── crd/bases/                  CRD（make manifests 生成）
    ├── rbac/role.yaml              RBAC（make manifests 生成）
    ├── manager/                    Deployment + ConfigMap（Prometheus 地址/AK/SK）
    ├── samples/                    示例：Scaler + HPA + Deployment
    └── default/                    组合成一套完整部署
```

分层的关键点：**controller 层只做「决策」，scaling 层只做「执行」**。想换执行目标（比如换成 StatefulSet），只需在 `internal/scaling/scaler.go` 的 `switch` 里加一个分支，决策逻辑一行都不用改。

依赖关系在 `cmd/main.go` 里显式注入：

```go
promClient  := prometheus.NewClient(prometheusAddr, prometheusAK, prometheusSK, logger)
scaler      := scaling.NewScaler(mgr.GetClient())
triggerEval := trigger.NewEvaluator(promClient, logger)

&controller.ScalerReconciler{
    Client:      mgr.GetClient(),
    Scheme:      mgr.GetScheme(),
    PromClient:  promClient,
    Scaler:      scaler,
    TriggerEval: triggerEval,
}
```

> 注意 `ScalerReconciler` 没有使用构造函数，而是把依赖暴露成字段手工赋值。好处是单元测试可以只给 `Client`、其余留 `nil`（见第 4.8 节）。

---

## 3. 一次 Reconcile 的完整运行逻辑

```mermaid
flowchart TD
    A[Reconcile 被触发] --> B{依赖已注入?}
    B -- 否 --> B1[记日志, 30s 后重试]
    B -- 是 --> C[fetchScaler: Get CR]
    C --> D{CR 存在?}
    D -- 否 --> D1[直接返回, 可能已被删除]
    D -- 是 --> E[evaluateTriggers]
    E --> F{Prometheus 查到时间窗口?}
    F -- 是 --> G[把 start/end 写入 Annotation]
    F -- 否 --> H{有 Cron 触发器在时段内?}
    G --> I[resolveScalingConfig]
    H --> I
    I --> J{有 live 窗口 Annotation?}
    J -- 是, 当前在窗口内 --> K[用 prometheus 触发器的 scaling]
    J -- 是, 当前在窗口外 --> L{Cron 在时段内?}
    L -- 是 --> M[用 cron 触发器的 scaling]
    L -- 否 --> N[用 spec.restore]
    J -- 否 --> L
    K --> O[applyScalingIfNeeded]
    M --> O
    N --> O
    O --> P{ActiveTrigger 变了 或 未应用过?}
    P -- 是 --> Q[写 HPA.minReplicas / Deployment.replicas]
    P -- 否 --> R[跳过, HPA 自己负责]
    Q --> S[finalizeReconcile: 清脏 Annotation + 更新 Status]
    R --> S
    S --> T[RequeueAfter 30s]
```

对应的代码路径（按 `Reconcile` 里的注释编号）：

| 步骤 | 函数 | 文件 | 职责 |
|-----|------|------|------|
| 0 | 依赖校验 | `scaler_controller.go` | `TriggerEval/Scaler/PromClient` 为 `nil` 时直接跳过 |
| 1 | `fetchScaler` + `evaluateTriggers` | `scaler_fetch.go` | 取 CR；调 `Evaluator.Evaluate` |
| 2 | `updateLiveWindowAnnotation` | `scaler_annotation.go` | 只有值变化时才 `Update` |
| 3 | `resolveScalingConfig` | `scaler_decision.go` | 纯计算，产出 `scalingDecision` |
| 4 | `applyScalingIfNeeded` | `scaler_scaling.go` | 有变化才写目标资源 |
| 5 | `finalizeReconcile` | `scaler_finalize.go` | 清理非法 Annotation；`Status().Update` |
| — | `RequeueAfter: 30s` | `scaler_controller.go` | 兜底轮询 |

---

## 4. 核心设计原理

理解这个项目，关键是理解下面 9 个设计决定。每一条都对应代码里的一个具体写法。

### 4.1 Reconcile 是「水平触发」+ 必须幂等

Controller-runtime 的事件是**边沿触发**的（"有变化了"），但 `Reconcile` 的正确写法是**水平触发**：不关心「发生了什么变化」，只关心「现在的实际状态 vs 期望状态」。

所以 `Reconcile` 里没有任何「增量」逻辑，每次都是全量重算：

```go
evalResult, _ := r.evaluateTriggers(ctx, scaler)   // 重新查一遍
decision      := r.resolveScalingConfig(ctx, scaler) // 重新算一遍
```

**幂等的含义**：同一个 CR 连续 Reconcile 100 次，集群状态必须一致，且不会有副作用。这就是为什么所有写操作都先做「值是否变化」的比较（QPS 敏感）。

### 4.2 为什么把时间窗口写进 Annotation

这是整个项目最值得学的设计。`EvaluationResult` 里的 `LiveStartTime/LiveEndTime` **不直接用于扩容**，而是先落到 Annotation：

```go
// internal/trigger/evaluator.go
const (
    AnnotationLiveStart = "scaler.com/live-start"
    AnnotationLiveEnd   = "scaler.com/live-end"
)
```

原因有三：

1. **Prometheus 查询是"瞬时"的**。指标 `live_room_created_total == 1` 只在开播时短暂出现，几秒后可能就查不到了。如果当场决定扩容、事后靠「下次再查一次」来决定恢复，流量一抖动就可能误缩容。把**时间窗口**（而不是一个布尔值）持久化下来，后续每个 tick 都能用「当前时间 vs 窗口」重新判定，判定过程不依赖外部系统。
2. **Annotation 是"合法的可写 spec 区"**。Status 被 `+kubebuilder:subresource:status` 保护，写入走 `r.Status().Update()`，且 Status 更新**不会**触发下一次事件（配合 4.3 的谓词）。把时间窗口放 Status 会导致「写完没人再被叫醒」。放 Annotation 既持久，又天然触发一次新的 Reconcile。
3. **它是「两阶段生效」**（two-phase）：第 N 次 Reconcile 只负责「发现并记录窗口」，第 N+1 次才「按窗口扩容」。看起来绕，但换来的是：**外部依赖（Prometheus）挂掉时，扩缩容依然按已记录的窗口正常工作。**

### 4.3 为什么要事件过滤（避免自激死循环）

```go
WithEventFilter(predicate.Or(
    predicate.GenerationChangedPredicate{}, // spec 变了
    predicate.AnnotationChangedPredicate{}, // annotation 变了
))
```

`Reconcile` 里会写 `Status`，而写 `Status` 本身会触发一次 watch 事件 → 又调一次 `Reconcile` → 又写 Status → …… 无限循环。

- `GenerationChangedPredicate`：只放行 `metadata.generation` 变化（即 `spec` 变化）。写 `Status` 不会改 `generation`，所以被挡住。
- `AnnotationChangedPredicate`：放行 annotation 变化 —— 这正是 4.2 里「第二阶段」被唤醒的开关。

> 顺带一提：这两个谓词对 `Create` / `Delete` 事件一律放行，只对 `Update` 做判断，所以真正的新增、删除不会漏掉。它们同时过滤掉了大量无意义更新，显著降低 `Reconcile` 与 API Server 的压力。

但注意：只有这两个谓词的话，**时间流逝本身不会产生任何事件**。这就是 4.4 存在的理由。

### 4.4 为什么必须有 RequeueAfter

「现在 20:00，直播窗口刚好结束」这件事，不会产生任何 K8s 事件。如果没有兜底轮询，控制器会一直停在旧的 `minReplicas` 上，直到用户改点什么。

```go
const RequeueInterval = 30 * time.Second
...
return ctrl.Result{RequeueAfter: RequeueInterval}, nil
```

这是**时间驱动型控制器**的标准做法：事件驱动负责「秒级响应」，轮询负责「兜底正确性」，两者叠加。代价是每 30 秒一次空转（只读 CR + 读目标资源），可接受。

### 4.5 只在状态真正变化时才写 K8s

三个地方都做了「值比较」：

```go
// 1) Annotation：值一样就不写
if currentStart == evalResult.LiveStartTime && currentEnd == evalResult.LiveEndTime {
    return nil
}

// 2) 目标资源：值一样就不写（internal/scaling/scaler.go）
if hpa.Spec.MinReplicas != nil && *hpa.Spec.MinReplicas == config.MinReplicas {
    return nil
}

// 3) 扩缩容动作：触发器没变且已应用过就跳过
if scaler.Status.ActiveTrigger != decision.EffectiveTrigger || !scaler.Status.ScalingApplied {
    ...
} else {
    log.Info("Scaling already applied, skipping (HPA in control)")
}
```

第 3 条尤其重要。HPA 是**有状态、会自动改 `minReplicas` 之外字段**的组件，`replicas` 也在它控制下。如果控制器每 30 秒无脑写一次 `minReplicas`，就会和 HPA 抢资源、产生大量更新事件。用 `ActiveTrigger + ScalingApplied` 两个 Status 字段做「上次决策快照」，只有**决策变了**才动手。

而 `EffectiveTrigger == ""`（无触发器激活）时把 `ScalingApplied` 重置为 `false`，是为了让「恢复默认值」这一步能够重新执行 —— 否则一次恢复之后就永远不再恢复了。

### 4.6 优先级与回退顺序

评估顺序是**硬编码的优先级**（`evaluator.go` 的 `Evaluate`）：

```
Prometheus（直播，真实业务信号）  >  Cron（定时兜底）  >  spec.restore（空闲）
```

`Evaluate` 里一查到 Prometheus 时间窗口就 `return result, nil`，不再看 Cron —— 直播优先级最高。而 `resolveScalingConfig` 在窗口外的分支里仍然会检查 Cron：

```go
if currentTimeMs >= startMs && currentTimeMs < endMs {
    // 窗口内 → 用 prometheus 触发器（直播优先）
} else {
    // 窗口外 → 看 Cron，没有则回落 restore
}
```

> 设计上有个取舍值得注意：`resolveLiveWindow` 在窗口内**固定取第一个 `type: prometheus` 触发器的配置**，而 `Evaluate` 可能更新的是第二个 prometheus 触发器的时间窗口。目前示例里只有一个 prometheus 触发器，所以没有暴露问题；多 prometheus 触发器时应把「激活的触发器名」一起写进 Annotation（这是一个已知 TODO）。

### 4.7 故障即安全（fail-safe）

Annotation 里的时间戳是外部写进来的，可能是垃圾数据。`resolveLiveWindow` 解析失败时的处理：

```go
if parseErr != nil {
    decision.NeedsAnnotationCleanup = true  // 标记待清理
    return decision                          // Config 保持零值
}
```

然后 `applyScalingIfNeeded` 第一句话就短路：

```go
if decision.NeedsAnnotationCleanup {
    log.Info("Skipping scaling due to invalid annotation, will clear annotation first")
    return nil
}
```

**顺序是「先清理、再恢复」，绝不在数据不可信的情况下动生产副本数**。清理动作在 `finalizeReconcile` 里删除两个 Annotation，下一次 Reconcile 就自然回落到 `spec.restore`。

这是 Kubernetes 控制器的通用原则：**不确定时，宁可不做（并留下可观测痕迹），也不要猜。**

### 4.8 依赖注入让 Reconcile 可测

`ScalerReconciler` 的三个业务依赖都是具体类型而非接口，无法 mock，于是用「nil 短路」换取可测性：

```go
if r.TriggerEval == nil || r.Scaler == nil || r.PromClient == nil {
    log.Info("Dependencies not initialized, skipping reconcile")
    return ctrl.Result{RequeueAfter: RequeueInterval}, nil
}
```

单元测试里就只给 `Client`：

```go
controllerReconciler := &ScalerReconciler{
    Client:      k8sClient,
    Scheme:      k8sClient.Scheme(),
    PromClient:  nil, // 测试环境无 Prometheus
    Scaler:      nil,
    TriggerEval: nil,
}
```

> 代价是 `make test` 目前只验证了「不 panic、不报错」，并没有验证决策正确性。要真正测逻辑，应当把 `Scaling`/`Evaluator` 抽成接口（`ScalingApplier`、`TriggerEvaluator`）再注入 fake。这是测试层面最值得改进的一点。

### 4.9 目标资源：HPA 与 Deployment 的差异

```go
case "HorizontalPodAutoscaler":  // 只改 minReplicas，maxReplicas 归 HPA 自己管
case "Deployment":               // 直接改 replicas
```

- 改 HPA 的 `minReplicas`：**推荐**。副本数仍由 HPA 根据 CPU/QPS 动态决定，业务只是抬高了下限。
- 直接改 Deployment 的 `replicas`：如果该 Deployment 同时被某个 HPA 管理，两者会互相打架（HPA 会用自己的计算覆盖 `replicas`）。所以 `scaleTargetRef` 应指向 HPA。

`ScaleTargetRef.kind` 在 CRD 里用 `+kubebuilder:validation:Enum=HorizontalPodAutoscaler;Deployment` 限制，写错直接 API 层拒绝，不用等运行时报错。

---

## 5. 配置说明

### 5.1 Scaler CRD 字段

| 字段 | 类型 | 必填 | 说明 |
|------|------|-----|------|
| `spec.scaleTargetRef.apiVersion` | string | 是 | 目标资源的 apiVersion，如 `autoscaling/v2` |
| `spec.scaleTargetRef.kind` | string | 是 | 仅允许 `HorizontalPodAutoscaler` 或 `Deployment` |
| `spec.scaleTargetRef.name` | string | 是 | 目标资源名（**与 Scaler 同 namespace**，CRD 里没有跨 ns 字段） |
| `spec.restore.minReplicas` | int32 (≥0) | 是 | 无触发器激活时的兜底副本下限 |
| `spec.triggers[].type` | string | 是 | `prometheus` 或 `cron` |
| `spec.triggers[].name` | string | 是 | 触发器名，作为 list 的 map key（同名会被合并） |
| `spec.triggers[].prometheus.metric` | string | 条件必填 | PromQL 里的指标名 |
| `spec.triggers[].prometheus.labels` | map | 否 | 附加到 PromQL 的 label 过滤条件 |
| `spec.triggers[].cron.startSchedule` | string | 条件必填 | 起始时间，如 `"0 6 * * *"` |
| `spec.triggers[].cron.endSchedule` | string | 条件必填 | 结束时间，如 `"0 20 * * *"` |
| `spec.triggers[].scaling.minReplicas` | int32 (≥0) | 是 | 该触发器激活时的副本下限 |

Status（只读，由控制器写入）：

| 字段 | 说明 |
|------|------|
| `status.activeTrigger` | 当前生效的触发器名；空字符串表示回落到 `restore` |
| `status.scalingApplied` | 当前配置是否已经写过一次（防重复写的门闩） |
| `status.liveSession` | 直播进行中时存在，含 `startTime/endTime/state=Active` |
| `status.nextCronTrigger` | 预留字段，**当前代码未写入** |
| `status.conditions` | 预留，**当前代码未写入** |

### 5.2 完整示例

`config/samples/api_v1alpha1_scaler.yaml`：

```yaml
apiVersion: api.scaler.com/v1alpha1
kind: Scaler
metadata:
  name: yx-product-biz-scaler
  namespace: test          # 必须与目标 HPA 在同一 namespace
spec:
  # 目标：改 HPA 的 minReplicas
  scaleTargetRef:
    apiVersion: autoscaling/v2
    kind: HorizontalPodAutoscaler
    name: my-app01

  # 空闲时的兜底副本下限。样例写 0，表示允许缩到零；
  # 生产上一般应设成「最小可用副本数」，否则休眠期可能真的把服务缩没了
  restore:
    minReplicas: 0

  triggers:
    # 触发源 A：直播（高优先级）
    - type: prometheus
      name: live-trigger
      prometheus:
        metric: live_room_created_total
        # labels:
        #   roomId: "12345"          # 会拼进 PromQL：live_room_created_total{roomId="12345"} == 1
      scaling:
        minReplicas: 3

    # 触发源 B：定时（低优先级）
    - type: cron
      name: evening-peak
      cron:
        startSchedule: "0 6 * * *"   # 每天 06:00 开始
        endSchedule: "0 20 * * *"    # 每天 20:00 结束
      scaling:
        minReplicas: 2
```

配套的目标资源见 `config/samples/my-app01-hpa.yaml` 与 `my-app01-deployment.yaml`。

### 5.3 Prometheus 指标契约（重要）

`evaluatePromTrigger` 会把查询拼成：

```promql
<metric>{<labels>} == 1
```

并**要求返回结果里带两个 label**：

```
liveStartTimeStr = "1750000000000"   # 直播开始时间（Unix 毫秒，字符串）
liveEndTimeStr   = "1750003600000"   # 直播结束时间（Unix 毫秒，字符串）
```

也就是说，业务侧的指标必须长这样：

```
live_room_created_total{roomId="12345",liveStartTimeStr="1750000000000",liveEndTimeStr="1750003600000"} 1
```

两边缺一个，`evaluatePromTrigger` 就会返回 error，`Evaluate` 会记日志并 `continue`（不会中断整个 Reconcile）—— 即 Prometheus 异常时**退化为纯 Cron 模式**，不影响已有窗口的扩缩容。

### 5.4 Cron 表达式注意事项

`parseCronSchedule` 只解析表达式里的**前两个字段**（分、时）：

```go
fmt.Sscanf(schedule, "%d %d", &min, &h)   // "0 6 * * *" → 06:00
```

- 支持：`"0 6 * * *"`、`"30 22 * * *"`
- **不支持**：`*/5`、`6-10`、`MON-FRI` 等高级语法（会被当作解析失败）
- 支持**跨天**：`22:00 ~ 06:00` 时判定为 `now >= 22:00 || now < 06:00`
- 时区：使用 **Operator 进程本地时区**（`time.Now()`），容器默认 UTC。若集群跑在 UTC 而业务按北京时间，需要给容器设置 `TZ=Asia/Shanghai`

### 5.5 Prometheus 连接配置

Prometheus 地址和凭证**不放在 CRD 里**，而是通过环境变量注入（`cmd/main.go` 中 flag 默认值读环境变量）：

```
--prometheus-address     ← PROMETHEUS_ADDRESS
--prometheus-access-key  ← PROMETHEUS_ACCESS_KEY
--prometheus-secret-key  ← PROMETHEUS_SECRET_KEY
```

部署清单里的对应关系：

```
config/manager/configmap.yaml   →  ConfigMap（源文件里叫 deploy-scaler-config）
config/manager/manager.yaml     →  Deployment 通过 valueFrom.configMapKeyRef 注入
```

> ⚠️ `config/default/kustomization.yaml` 里设了 `namePrefix: deploy-scaler-`，而 ConfigMap 自己已经叫 `deploy-scaler-config`，所以**集群里实际名字是 `deploy-scaler-deploy-scaler-config`**（双前缀）。kustomize 会同步改写 Deployment 里的 `configMapKeyRef`，功能正常，只是名字难看。要消除它，把 `configmap.yaml` 的 `metadata.name` 改成 `config` 即可。

`ACCESS_KEY`/`SECRET_KEY` 实际拼成 `base64(ak:sk)` 作为 `Authorization: Basic ...`（HTTP Basic Auth），**不是**云厂商的签名算法。对接阿里云 Prometheus 等需要签名的服务时，这里的认证方式需要替换。

> `configmap.yaml` 里还有 `RECONCILE_INTERVAL_SECONDS: "30"`，但当前代码里轮询间隔是常量 `RequeueInterval = 30 * time.Second`，**尚未读取该配置**。要让它生效，应改成 flag + 注入 Reconciler。

---

## 6. 如何运行

### 6.1 环境要求

| 工具 | 版本 | 说明 |
|------|------|------|
| Go | 1.26.0 | 见 `go.mod` |
| kubectl | — | 部署与调试 |
| kind | — | e2e 测试需要隔离集群 |
| Docker / Podman | — | 构建镜像（`CONTAINER_TOOL`） |

工具链（`controller-gen`、`kustomize`、`setup-envtest`、`golangci-lint`）由 Makefile 自动下载到 `bin/`，无需预装。

### 6.2 代码生成（改动 CRD 后必跑）

```bash
make manifests   # 由 markers 生成 config/crd/bases/*.yaml 与 config/rbac/role.yaml
make generate    # 生成 zz_generated.deepcopy.go
```

**永远不要手改**生成的文件。`config/crd/bases/*`、`config/rbac/role.yaml`、`**/zz_generated.*.go`、`PROJECT` 都是产物。

### 6.3 本地运行（推荐开发方式）

```bash
# 1) Prometheus 地址（不设置时为空，Prometheus 触发器会一直查询失败并退化到 Cron）
export PROMETHEUS_ADDRESS=http://127.0.0.1:9090
export PROMETHEUS_ACCESS_KEY=your_ak
export PROMETHEUS_SECRET_KEY=your_sk

# 2) 本地起控制器（会先跑 manifests/generate/fmt/vet）
make run

# 3) 另一个终端：准备目标资源 + CR
kubectl create ns test
kubectl apply -f config/samples/my-app01-deployment.yaml
kubectl apply -f config/samples/my-app01-hpa.yaml
kubectl apply -f config/samples/api_v1alpha1_scaler.yaml
```

### 6.4 验证效果

```bash
# 自定义列：ActiveTrigger / LiveState / Age
kubectl get scalers -n test

# 看决策明细（窗口是否存在、最终用了哪个触发器、minReplicas 是多少）
kubectl describe scaler yx-product-biz-scaler -n test

# 确认 HPA 下限被改了
kubectl get hpa my-app01 -n test -o jsonpath='{.spec.minReplicas}'
```

手动模拟一次「直播窗口」：直接给 Scaler 打 Annotation，下一次 Reconcile（30 秒内）就会生效：

```bash
NOW=$(python3 -c 'import time;print(int(time.time()*1000))')
END=$((NOW + 3600000))   # 一小时后结束

kubectl annotate scaler yx-product-biz-scaler -n test \
  scaler.com/live-start="$NOW" \
  scaler.com/live-end="$END" --overwrite

kubectl get scaler yx-product-biz-scaler -n test \
  -o jsonpath='{.status.activeTrigger}{" "}{.status.liveSession.state}{"\n"}'
# 期望输出：live-trigger Active
```

注意 Annotation 会被 `evaluateTriggers` 覆盖（Prometheus 一查到新的窗口就写新值），所以这个技巧适合在 Prometheus 不可用时做验证。

### 6.5 单元测试 / e2e

```bash
make test        # Ginkgo + envtest（真实 kube-apiserver + etcd，无需集群）
make test-e2e    # 需要 kind，会自动创建并清理名为 deploy-scaler-test-e2e 的隔离集群
```

> `make test-e2e` **必须**跑在隔离的 kind 集群上，不要指向你的开发/生产集群 —— 它会安装 CRD、部署控制器并验证指标端点。

### 6.6 部署到集群

```bash
export IMG=<your-registry>/deploy-scaler:v0.1.0

make docker-build IMG=$IMG
make docker-push  IMG=$IMG

# 若用 kind，可直接载入本地镜像，省掉 push
kind load docker-image $IMG --name <cluster-name>

make deploy IMG=$IMG

# 按需修改 Prometheus 地址 / 凭证（注意 ConfigMap 实际名字是双前缀，见 5.5）
kubectl edit configmap deploy-scaler-deploy-scaler-config -n deploy-scaler-system
kubectl rollout restart deployment/deploy-scaler-controller-manager -n deploy-scaler-system
```

等待就绪：

```bash
kubectl get pods -n deploy-scaler-system
kubectl logs -n deploy-scaler-system deployment/deploy-scaler-controller-manager -c manager -f
```

清理：

```bash
make undeploy
make uninstall          # 删除 CRD（会连带删除所有 Scaler CR）
```

---

## 7. 排障速查

| 现象 | 原因 | 排查 |
|------|------|------|
| 副本数完全不动 | 依赖未注入 / `scaleTargetRef` 名字或 namespace 不对 | 日志里找 `Dependencies not initialized`、`get HPA: not found` |
| 一直不扩容 | Prometheus 指标缺少 `liveStartTimeStr/liveEndTimeStr` label | 日志 `liveStartTimeStr or liveEndTimeStr label not found` |
| 扩容后不恢复 | 窗口已过但 annotation 残留 | `kubectl get scaler -o jsonpath='{.metadata.annotations}'` |
| 每 30 秒刷一次日志 | 正常（兜底轮询），不必处理 | `RequeueAfter` |
| 改了 spec 没反应 | 事件被谓词过滤 | 确认改的是 `spec` 而非 `status`；`kubectl get scaler -o jsonpath='{.metadata.generation}'` |
| Cron 时间不对 | 容器时区是 UTC | 给 Deployment 加 `TZ` 环境变量，或用 UTC 表达 cron |

---

## 8. 已知限制 / TODO

按「最值得先做」排序：

1. **`RECONCILE_INTERVAL_SECONDS` 未接入** —— ConfigMap 里配了但不生效，轮询间隔硬编码 30s。
2. **`status.nextCronTrigger` / `status.conditions` 未实现** —— 字段和 printcolumn 已定义，无代码写入；缺少 `metav1.Condition` 会让上层编排系统无法判断健康状况。
3. **多 Prometheus 触发器时可能选错配置** —— 窗口内固定取第一个 prometheus 触发器，见 4.6。
4. **`EvaluationResult.ActiveTriggerName` 被丢弃** —— `Evaluate` 算出来但 controller 不复用，`resolveScalingConfig` 又重算了一遍，存在逻辑重复。
5. **Cron 只支持「分 时」两位** —— 不支持步长/区间/星期，也依赖进程本地时区。
6. **无法 mock 的业务依赖** —— 单元测试只能验证「不 panic」，建议抽象成接口。
7. **无 finalizer** —— 删除 Scaler 不会把目标资源恢复成原始值。当前依赖 `spec.restore` 的最终一次 Reconcile，但删除事件发生时 CR 已不可读，恢复不一定可靠。
8. **AK/SK 是 HTTP Basic，不是签名认证**；凭证经 ConfigMap 明文注入，建议改 Secret。

---

## 9. 附录：本项目的 Kubebuilder 脚手架来源

```bash
kubebuilder init --domain scaler.com --repo github.com/vita/deploy-scaler

kubebuilder create api \
  --group api --version v1alpha1 --kind Scaler \
  --controller=true --resource=true

make manifests    # 生成 CRD + RBAC
make generate     # 生成 DeepCopy
```

> 早期版本用的是 `--version v1vita`（目录 `api/v1vita`），`feature/v2-architecture` 分支已重命名为标准的 `api/v1alpha1`。

项目内还包含几处脚手架约定，改动时注意不要破坏：

- `// +kubebuilder:scaffold:*` 标记 —— CLI 会通过它注入代码，**不要删除**
- `api/v1alpha1/*_types.go` 上的 `+kubebuilder:*` markers —— 是 CRD YAML 的唯一来源
- `internal/controller/scaler_controller.go` 上的 `+kubebuilder:rbac:*` markers —— 是 RBAC 的唯一来源

参考资料：

- Kubebuilder Book：https://book.kubebuilder.io
- controller-runtime FAQ（幂等、predicate、requeue 的常见问题）：https://github.com/kubernetes-sigs/controller-runtime/blob/main/FAQ.md
- API 约定：https://github.com/kubernetes/community/blob/master/contributors/devel/sig-architecture/api-conventions.md

---

## License

Apache License 2.0 © 2026 [vitaaaaa1](https://github.com/vitaaaaa1)

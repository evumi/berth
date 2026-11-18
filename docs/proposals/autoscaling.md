# 方案：服务自动伸缩

> 状态：第 1a、1b 期和第 2 期的快信号已实现（部分）。事实截至 2026-11-18，"现状"一节仍是实现前的代码；实现后的行为以 `docs/ARCHITECTURE.md` "In-place scaling and autoscaling" 和 `docs/API.md` "Scaling and autoscaling" 为准。
> 与方案的差异在下面各处以"已实现"标出。未做：两个告警类型、延迟指标、缩到零。
> 【待验证】表示实现前需要实测确认。

## 结论先行

- **先补"原地扩缩"这条路，再做自动伸缩。** 现在改副本数只是存一个数字，下次部署才生效，而且会把所有实例换一遍。自动伸缩需要的是"在当前版本上加几个或减几个实例"，这条路今天不存在。补上之后，手动改副本数也能立即生效，这本身就是一个改进。
- **控制器放在 panel 里，每 10 秒看一轮。**（已实现，间隔与最初方案不同。）和告警引擎一样是定时器，重启后先观察满一个窗口再做决定；决策状态只放内存，不存 SQLite（见 2.2）。
- **第一期只做无状态服务的生产环境，指标用 CPU、内存、每副本 QPS。** 算法照 Kubernetes HPA：按"当前值 / 目标值"算期望副本数，扩得快、缩得慢。
- **反应时间（已实现）：** 信号取最近 30 秒的心跳（CPU、内存）和入口最近一次抓取的请求速率，用 panel 收到的时间计时，不走分钟指标。每 10 秒看一轮，扩容冷却 30 秒，缩容看最近 5 分钟的峰值。原方案写的"分钟级、约 2 到 3 分钟"不再成立：从流量上来到决定扩容是几十秒，加上实例启动和健康检查的时间。它仍然不是秒级突发的方案，秒级突发靠 `min` 留够余量。
- **缩到零不放在第一期。** 现在没有任何组件会把请求先接住再唤醒实例，Preview 的唤醒也明确要求登录后手动操作。生产缩到零需要一个新的"接住请求"的组件，单独评估。

## 1. 现状

| 项 | 事实 | 位置 |
|---|---|---|
| 副本数 | `Replicas int`，固定值，1 到 20 | `internal/core/types.go:312`、`internal/panel/api/validate.go:291` |
| 有状态服务 | 挂了卷就只能 1 个副本（多副本数据库除外） | `internal/panel/api/validate.go:294` |
| 改副本数 | `patchService` 只保存并写审计，不排部署 | `internal/panel/api/services.go:360` |
| 部署时 | 各策略都按 `svc.Replicas` 把实例全部替换 | `internal/panel/deploy/run.go:347`、`:1643`、`:1722` |
| 增量扩缩 | 只有多副本数据库在一次部署内部做 | `internal/panel/deploy/cluster.go:857`、`:972` |
| CPU / 内存指标 | agent 每 10 秒上报，panel 按分钟取平均，落库延迟 1 到 1.25 分钟，保留 7 天。存的是绝对值，不是占限额的比例 | `internal/panel/store/store.go:513`、`internal/panel/agentsrv/registry.go:797` |
| HTTP 指标 | 每服务每环境的 QPS 和状态码，分辨率 1 / 5 / 15 分钟。只有带公网 HTTP 域名的非数据库服务才有 | `internal/panel/store/store.go:515` |
| 延迟、在途请求数 | 没有采集 | — |
| 放置 | `ReservePlace` 只按 CPU 预留拒绝（每节点留 10%），内存不会拒绝放置 | `internal/panel/scheduler/reservations.go:27`、`:135` |
| 配额 | 按"配置的副本数 × 限额"算，不是按实际运行的实例算 | `internal/panel/quota/quota.go:167` |
| 摘流量 | 权重置 0，等 `DrainSecs`（默认 30 秒），等所有入口节点确认后再停容器 | `internal/panel/deploy/run.go:1967` |
| 路由生效 | Traefik 约 200 毫秒内应用变更 | `docs/ARCHITECTURE.md` §6 |
| 控制循环的写法 | 告警引擎：30 秒定时器，事件存 SQLite。运行时健康循环用 `claimRecovery` 占住服务槽位，避免和部署抢 | `internal/panel/alerts/engine.go:149`、`internal/panel/deploy/runtime_health.go:17` |
| 请求唤醒 | 不存在。睡眠的 Preview 返回静态 503 页面，注释写明"分配资源需要已登录的面板操作" | `internal/panel/previews/wake.go:19`、`:72` |

## 2. 设计

### 2.1 配置

服务上新增 `autoscale`，不设就是今天的固定副本：

```json
{
  "replicas": 2,
  "autoscale": {
    "min": 2,
    "max": 8,
    "cpu_percent": 70,
    "memory_percent": 80,
    "qps_per_replica": 50
  }
}
```

- 三个目标至少填一个。填了多个时，各算一个期望值，取最大的。
- `cpu_percent` 和 `memory_percent` 是占实例限额的比例，所以要求服务设了对应的限额，否则 422。
- `qps_per_replica` 要求服务有公网 HTTP 域名（否则没有这项指标）。生产环境没有域名时，控制器记一条 `blocked` 事件"the request-rate target cannot be measured: the service has no domain in production"，不再静默跳过。`background` 类型的服务只能用 CPU 和内存。
- 开了 `autoscale` 后 `replicas` 由控制器写：它保存的是当前期望的副本数，保存设置时夹进 `min` 到 `max`。（已实现，与最初方案不同：没有"关掉时写回"这一步，因为 `replicas` 一直是当前值。）带着 `autoscale` 的 PATCH 里的 `replicas` 被忽略。`autoscale` 整体替换，`null` 关闭。Worker 不能自动伸缩。
- 只允许无卷、非数据库、无 DuckDB 的服务（`deploy.Scalable`）。校验放在 `validate.go` 里（`validateAutoscale`）。
- 冷却和窗口先用固定默认值（见 2.3），不暴露给用户。配置少是 Berth 的定位。

### 2.2 当前期望副本数存在哪

**已实现，与最初方案不同：没有 `autoscale_state` 表。** 控制器直接写 `Service.Replicas`（`OrgStore.SetServiceReplicas`，只写这一列），再排一次扩缩。部署、故障转移、配额、界面这些读副本数的地方都不用改，也不需要"有效副本数"这个概念；高峰期发版同样不会把副本数打回 `min`。上次扩缩时间、需求窗口这些控制状态只在内存里，panel 重启后重新观察满 5 分钟才允许缩容。

- 只作用于生产环境。Preview 固定跑 1 个副本（`Service.ReplicasIn`），不是原方案写的"按 `min` 跑，上限 1"。

### 2.3 算法

每 30 秒一轮，对每个开了自动伸缩的（服务，生产环境）：

1. 读最近 30 秒的信号（已实现，原方案是 3 分钟的分钟指标）。上报的实例不足 60% 时 CPU 和内存不算数。**没有数据时绝不缩容：** 缩容还要求每个实例都上报过、每个配置的信号都已知。
2. 每个指标算 `期望 = ceil(当前副本数 × 当前值 / 目标值)`。当前值在目标值上下 10% 以内视为不变。
3. 取各指标期望值的最大值，夹到 `[min, max]`。
4. **扩容：** 立即执行，单次最多翻倍（至少加 1）。两次扩容之间至少隔 30 秒，等上一批实例的指标进来。
5. **缩容：** 取过去 5 分钟里算出的期望值的最大值，低于当前才缩。单次最多减 25%（至少减 1）。两次缩容之间、以及扩容之后，至少隔 60 秒。
6. panel 重启后，要看满一个完整的 5 分钟窗口才允许缩容。扩容不受这个限制。

决策函数 `autoscale.Decide` 是纯函数（输入：设置、当前副本数、负载、状态、时钟；输出：目标副本数和原因），表驱动测试，不碰存储和网络。

### 2.4 原地扩缩

`internal/panel/deploy` 新增一个入口，语义是"把这个服务在这个环境的实例数调到 N，镜像和配置不变"：

- **一次扩缩是一次触发方式为 `scale` 的部署，不是"不算部署"。**（已实现，与最初方案不同。）它占服务的槽位，有日志，重启后能恢复，可以取消，但不进通知、不发提交状态，也不受发布管控。它永远不会成为线上部署：结束时状态是 `superseded`，启动的新实例改记到线上部署名下，因为服务状态、故障转移和本地镜像固定都假定线上部署持有所有在服务的实例。同一服务同一环境有别的部署排队或运行时，扩缩返回 `ErrScaleBusy`（挂起等审批的不算）；控制器这一轮跳过，API 返回 409。金丝雀进行中（两个版本在服务）不能扩缩：请求扩缩时就拒绝（`QueueScale` 返回 `ErrScaleCanary`，API 返回 409 和说明），自动伸缩等下一轮，不记失败的部署；扩缩排队之后才开始的金丝雀会让这次扩缩失败。
- **扩容：** 用当前线上部署的镜像和配置。放置走 `ReservePlace` 加 `WithExisting`，沿用区域、架构约束。启动走 `startInstance`，过了健康检查再 `applyRoutes` 接流量。
- **缩容：** 先选要下的实例（优先不健康的，其次副本最多的节点上的，保持分散），然后走现有的 `drainAsync`：权重置 0、等排空、停容器。
- **镜像不在目标节点上：** 启用了私有 registry 时直接拉。没启用时，只在已有该镜像的节点上扩。这是现有约束（`internal/panel/deploy/failover.go:404` 对这种情况是从线上 commit 重建），自动扩容不走重建，太慢。实现里 scale 部署复用线上镜像：本地构建的镜像只会放到已经有它的节点上（`pinLocalImage`），registry 里的镜像由新节点直接拉。
- **记录：** 新表 `scale_events`（迁移 0089：时间、从几到几、原因、触发者是用户 ID 或 `autoscale`、关联的部署、`blocked`），手动触发的同时写审计 `service.scale`。原因是一句话，如"CPU 91% of the limit (target 70%)"，不记指标原始值。

**手动入口（已实现，与最初方案不同）：** 不是让 `PATCH` 改 `replicas` 立即生效，而是单独的 `POST .../services/{service}/scale`（成员，scope `deploy`），带 `{replicas, environment_id?}`，返回扩缩部署。`PATCH` 改 `replicas` 仍只保存。开了自动伸缩的服务调它返回 409。

### 2.5 配额和容量

- **配额按 `max` 算（已实现）。** 开自动伸缩时，`footprint` 用 max(`replicas`, `autoscale.max`) × 限额。等于提前把上限占住，好处是扩容永远不会因为配额失败，规则也简单。
- **节点放不下：** 扩缩部署失败，控制器把 `replicas` 写回实际在跑的数，退避重试（30 秒起，翻倍，最多 10 分钟），并记一条 `blocked` 的 `scale_events`（每服务最多 30 分钟一条）。
- **长时间顶在 `max`：** 连续 15 分钟需求超过 `max`，同样记一条 `blocked` 事件。
- **两个告警类型没有做。** 原方案的 `autoscale_blocked`、`autoscale_at_max` 没有实现，被拦住的情况只记成上面的伸缩事件，在服务的伸缩记录里看，不发通知。

### 2.6 界面和接口

- 服务设置里"副本"一项变成两个选项：固定 / 自动。自动时填最小、最大和目标值。
- 监控 Tab 的图上叠加副本数曲线，下面列出最近的伸缩记录和原因。
- API（已实现）：`PATCH` 服务时带 `autoscale`；`POST .../services/{service}/scale`；`GET .../services/{service}/scale-events`。CLI 命令 `service scale-now`、`service scale-events`、`service update --autoscale`；MCP 从同一份命令目录生成。界面：设置项和监控页的伸缩记录已做。副本数曲线叠加到监控图上还没有做。

## 3. 失效情况

| 情况 | 行为 |
|---|---|
| panel 宕机或在 `--standby` | 不伸缩，副本数保持不变。业务流量不受影响 |
| 指标缺口（agent 断连、采集中断） | 这一轮不动。不会因为没数据而缩容 |
| 部署进行中 | 控制器这一轮跳过（有部署排队或运行时不看）。部署用当前保存的副本数 |
| 新实例健康检查不过 | 扩缩部署失败，`replicas` 写回实际数，记 `blocked` 事件，按 30 秒起翻倍、最多 10 分钟的间隔重试。没有告警 |
| 流量抖动 | 10% 容差加 5 分钟缩容窗口 |
| 指标延迟 | 信号是 30 秒窗口，延迟为秒级（已实现，见"结论先行"） |

## 4. 不做和以后做

- **快信号：已实现（原第二期）。** `agentsrv.Registry.RecentUsage` 给出最近 30 秒的实例平均用量（保留 90 秒、每实例最多 32 个样本），`DomainRates` 给出入口最近一次抓取的每域名请求速率。样本按 panel 收到的时间计时。没有新鲜数据是"未知"，不是 0。
- **第二期剩余：按延迟或在途请求数伸缩。** 需要 agent 从 Traefik 多采指标，今天没有。
- **第三期：生产缩到零。** 需要入口侧有组件把请求接住、触发 0 到 1 扩容、等实例健康后再转发。`internal/agent/edge` 的边缘代理是候选位置。还要回答两个问题：未登录的请求能不能触发资源分配（今天的答案是不能），以及冷启动期间用户看到什么。单独立项。
- **不做：** 纵向伸缩（自动改 CPU / 内存限额）、有状态服务和数据库的自动伸缩、按 Cron 定时伸缩（可以后加，成本低）。

## 5. 改动范围

| 路径 | 归属 | 改动 |
|---|---|---|
| `internal/core` | integrator | `Service.Autoscale` 类型 |
| `internal/panel/store/store.go` | integrator | `scale_events`（没有 `autoscale_state`）的 `OrgStore` 方法；`SetServiceReplicas`、`ReassignInstances`；控制器用的 `SystemStore` 枚举和清理方法 |
| `internal/panel/store/sqlite` | panel-core | 迁移、实现、跨租户测试 |
| `internal/panel/api` | panel-core | 校验、`patchService`、伸缩记录接口 |
| `internal/panel/deploy` | orchestrator | 原地扩缩入口；部署改读有效副本数 |
| `internal/panel/autoscale`（新） | 建议归 orchestrator | 控制器和决策函数 |
| `internal/panel/quota`、`internal/panel/alerts` | 归属表里没有列 | 配额按 `max` 算；`alerts` 未改（两个告警类型没做） |
| `cmd/berth-panel` | integrator | 启动控制器 |
| `web/` | web | 设置项、监控图 |
| `docs/ARCHITECTURE.md`、`docs/API.md` | integrator | 随实现更新 |

不改 `proto/`，不改 agent。

## 6. 分期和工作量

| 期 | 内容 | 工作量 |
|---|---|---|
| 1a | 原地扩缩入口、`scale_events`（手动入口是单独的 `POST .../scale`，`PATCH` 不立即生效） | M，**已实现** |
| 1b | `autoscale` 配置、控制器、配额、界面；两个告警没做 | M，**已实现（除告警）** |
| 2 | 快信号（**已实现**）、延迟指标（未做） | M |
| 3 | 生产缩到零 | L，先单独出方案，未做 |

1a 可以独立合并，独立有用。

## 7. 默认决定

以下取舍已按推荐方案定下，不需要逐条确认。不同意哪一条，直接说：现在还在方案阶段，改起来成本很低。

1. **配额按 `max` 预占。** 扩容永远不会因为配额失败，规则也简单。代价是开了自动伸缩的服务会提前占住上限的额度。
2. ~~第一期接受分钟级的反应时间，"快信号"留在第二期。~~ 已改：快信号在第一期一并做了，见"结论先行"。秒级突发仍靠 `min` 留余量。
3. **新包 `internal/panel/autoscale` 归 orchestrator。** `quota` 和 `alerts` 里的少量改动由做这项功能的一方顺带完成。

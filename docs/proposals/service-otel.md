# 方案：服务 OpenTelemetry（OTel）支持（插件化 + 完整上送链路 + 内置 Trace/RED 看板 + 可选外发）

> **状态：已实现（第 1a、1b、2、3 期全部完成）。**
> 本页保留设计方案与取舍记录；最新实现与运维/API 契约请参阅 [docs/OTEL.md](../OTEL.md)、[docs/ARCHITECTURE.md](../ARCHITECTURE.md) 与 [docs/API.md](../API.md)。

## 结论先行

- **做成独立签名插件 `berth-otel`，与 `berth-waf`、`berth-moe` 共用插件底座。** 先把 `waf` 与 `moe` 重复的“Release 验签缓存分发 + 节点对账 + Agent 守护 + Linux 断网沙箱/cgroup v2 + `/o/$org/plugins` 状态页”抽成公共底座（`pluginhost`），`berth-otel` 作为第 4 个平台插件接入。关闭时零二进制、零依赖、零空闲内存；开启时受独立 cgroup CPU/内存预算约束，OOM 绝不拖垮 `berth-agent`。
- **三段式上送链路职责清晰、断网隔离且零 OTLP 依赖污染 `berth-agent`：**
  1. **应用 → 节点网关**：容器零代码改动按自动注入的标准 `OTEL_*` 变量，将 OTLP/HTTP（`protobuf` 或 `json` + `gzip`，二期补 `grpc`）发至现有环境网桥 `:7300/v1/otel`；`berth-agent` 仅做网桥+单实例 HMAC 令牌鉴权与限流，经 `--listen-fd 3`（`otel.sock`）透传给 100% `CLONE_NEWNET` 断网的 `berth-otel` 解析、锁定 `berth.*` 属性与 `redact` 脱敏。
  2. **节点 → Panel 内置存储**：`berth-otel` 在节点侧实时聚合 1 分钟 RED 直方图并智能留存错/慢/采样 Trace 瀑布，经独立低优先级压缩消息 `OtelTelemetryBatch` + `OtelBatchAck`（幂等去重、流控退避、`otel-state.json` 断点续传）批量上送 Panel，支持跨节点同一 `trace_id` 自动拼接。
  3. **节点 → 外部 OTel 后端（可选）**：`berth-otel` 把脱敏压缩好的 OTLP 字节经 `--egress-fd 4`（`otel-egress.sock`）交给 `berth-agent` 极简出站中继（~60 行纯 HTTP/2 转发），附加加密 Header 并走 `outbound.PublicGuard` + `DialDeny` 发出；外部 API Key 永不进插件进程。
- **按组织独立存储的 Datadog / Axiom 风格轻量 Trace 与 RED 看板（`<DataDir>/otel/<org-slug>/traces.db` + `metrics.db`）。** 仅对实际启用 OTel 的组织在 Berth 默认数据目录下按不可变组织标识（`Org.Slug`）惰性创建独立目录与双库，与 `berth.db` 及其他组织物理隔离、彻底拆锁；只存 Trace 摘要、精简 Span 瀑布和核心 RED 指标（请求量/错误率/40 桶对数直方图精确算 P50/P95/P99）。**每个组织独立享受 90 天 / 100 MB 双限 FIFO 滚动清理**（哪个先到清最早数据，配合 `auto_vacuum=INCREMENTAL` 物理回收磁盘），互不抢锁、互不挤占额度。
- **四层原生 UI 入口严格对齐 Berth 现有交互心智：**
  - **平台插件页** `/o/$org/plugins?plugin=otel`：全局开关、节点配额与 90 天/100 MB 存储上限；
  - **项目“能力”页 + 项目顶部 `OTEL` 显示 Tab**（类比现有 `analytics` 能力）：项目开启 `otel` 能力后，项目顶部出现 `OTEL` Tab（总览各服务上送状态/RED 排行 + 跨服务 Trace 检索与瀑布）；
  - **服务设置新增 `OTEL` 设置 Tab**（`/o/$org/services/$service/settings?tab=otel`）：插件启用后自动出现，配置启用模式、采样率、慢阈值、信号、环境变量预览与 `moejs` 钩子；
  - **服务顶部 `OTEL` 观测 Tab**（`/o/$org/services/$service/otel`）：单服务 RED 趋势、Top Operations、Axiom 风格过滤列表与 Span 瀑布抽屉。
- **复用 `berth-moe`（`moejs`）引擎做低频 OTel 可编程钩子。** 仅在低频控制/告警路径运行（动态采样策略 `otel_sampling`、告警富化/自定义模板 `otel_alert`、新错误指纹 `otel_error_group`），绝不进入逐 Span 热路径。

## 1. 现状

| 项 | 事实 | 位置 |
|---|---|---|
| 现有插件机制 | `berth-waf` 与 `berth-moe` 为独立签名二进制，Panel 验签缓存分发，Agent 下载校验并以 `chroot` + UID `65534` + `CLONE_NEWNET\|NEWPID\|NEWIPC\|NEWNS` + cgroup v2 守护；两套代码约 80% 重复 | `internal/panel/waf/manager.go`、`internal/panel/moe/artifacts.go`、`internal/agent/wafplugin/manager.go`、`internal/agent/moeplugin/manager.go`、`isolate_linux.go` |
| 插件管理 UI | `/o/$org/plugins` 已承载 `waf` / `scripts` / `geo` 三个插件标签页 | `web/src/routes/o.$org.plugins.tsx:10`、`web/src/components/plugin-settings.tsx:18` |
| 项目“能力”与顶部 Tab | 项目设置 → 能力（`cron / kv / queues / alarms / storage / d2 / analytics`）开关决定项目顶部展示哪些 Tab，例如 `analytics` 开启后显示 `/o/$org/projects/$project/analytics` 及对应服务状态 | `web/src/components/capabilities.tsx:32`、`web/src/components/shell.tsx:733`、`web/src/routes/o.$org.projects.$project.analytics.tsx` |
| 服务设置分段 Tab | `/o/$org/services/$service/settings` 通过 `SERVICE_SETTINGS_TABS`（`general / deploy / networking / resources / danger`）切分 `?tab=<section>`；服务顶部 Tab 由 `SERVICE_TABS` 与 `ALL_TABS` 控制（支持按能力条件展示，如 `analytics`） | `web/src/components/service-settings-tabs.tsx:6`、`web/src/routes/o.$org.services.$service.settings.tsx:39`、`web/src/routes/o.$org.services.$service.tsx:26`、`web/src/components/shell.tsx:835` |
| `moejs` 脚本沙箱 | `berth-moe` 内嵌 `github.com/MoeForge/moejs`，通过 `moehooks` 提供 4 类同步 JSON 钩子（128 KiB 上限、2s watchdog、零网络） | `internal/moeruntime/runtime.go:15`、`internal/moehooks/hooks.go:29` |
| OTLP 日志外发 | `log_drains` 支持 OTLP/HTTP protobuf 与 OTLP/gRPC、Header 加密、同源主机变更重填校验、SSRF 防护与错误分类；仅覆盖 stdout/stderr 与构建日志 | `internal/core/logs.go:70`、`internal/panel/logdrains/crud.go:257`、`sender.go`、`guard.go` |
| 字节账本滚动清理 | `runtimelogs` 已有 `size_bytes` + `runtime_log_usage` 账本 + 分块 `DELETE ... LIMIT` 清理模式（当前在主库 `berth.db`） | `internal/panel/store/sqlite/runtimelogs.go:49`、`:331`、`migrations/0071_runtime_log_usage.sql` |
| 节点级网桥网关 | `configsrv` 监听环境网桥网关 IP（默认 `:7300`），`eastwest` 防火墙已放行容器访问自身网桥 `ConfigPort` | `internal/agent/configsrv/server.go:149`、`internal/agent/eastwest/iptables.go:256`、`internal/agent/configserver.go:58` |
| OTLP Proto 依赖 | `go.opentelemetry.io/proto/otlp v1.11.1` 已在 `go.mod` 中 | `go.mod:52` |
| 入口代理与脱敏 | 固定 `traefik:v3.5.4`；容器级 Aho–Corasick 脱敏在 `internal/agent/redact`；公开诊断变量白名单在 `core.PublicLogVariable` | `internal/core/ingress.go:10`、`internal/agent/redact/redact.go:51`、`internal/core/log_variables.go:11` |
| 服务 OTel 支持 | **缺失**：无应用 OTLP 上送网关、无内置 Trace/RED 看板、无 `OTEL_*` 自动注入 | — |

## 2. 设计

### 2.1 公共插件底座（`waf` / `moe` / `otel` 共用）

先抽取 `waf` 和 `moe` 重复的基础设施，供 `waf` / `moe` / `otel` 三者共用：

- **`internal/panel/pluginhost`（Panel 侧）**：
  - `ArtifactStager`：拉取 Release `SHA256SUMS` + `SHA256SUMS.minisig`，调用 `updates.VerifyReleaseSignature` 验签，按 `berth-<name>-linux-<arch>` 缓存至 `<DataDir>/plugins/<name>/<version>/`，统一提供 `/downloads/<name>/<version>/<binary>`。
  - `NodeReconciler`：支持可配置的目标节点选择器（`waf` / `moe` 选 `Ingress`；`otel` 选 `Worker`，二期开启 Traefik 边缘根 Span 时含 `Ingress`），统一管理 `installed`、`nodeErrors`、并发槽与 `Heartbeat` 状态汇总。
  - `core.PluginStatus`：兼容现有 `WAFPluginStatus` 字段并允许扩展指标。
- **`internal/agent/pluginhost`（Agent 侧）**：
  - `Supervisor`：持久化 `<name>-plugin.json`、SHA-256 校验下载、创建 `0600` Unix socket 并经 `--listen-fd 3`（及可选 `--egress-fd 4`）继承给子进程。
  - `isolate_linux.go`：`chroot` + UID/GID `65534` + `CLONE_NEWNET | CLONE_NEWPID | CLONE_NEWIPC | CLONE_NEWNS` + cgroup v2 `berth-<name>`（`pids.max`、`memory.max`）+ `GOMAXPROCS` / `GOMEMLIMIT` + `Pdeathsig: SIGKILL`。
  - 生命周期循环：禁用态 `ticks = nil` 休眠并清理 runtime 目录；运行态 1s 巡检崩溃指数退避与 RSS 超限强杀。

### 2.2 总体拓扑与 `berth-otel` 断网双 Socket 架构

```mermaid
flowchart LR
    subgraph Node["工作节点 (Worker Node)"]
        App["用户服务容器 / Worker<br/>OTEL_EXPORTER_OTLP_ENDPOINT=http://gw:7300/v1/otel<br/>OTEL_EXPORTER_OTLP_HEADERS=authorization=Bearer botel_..."]
        subgraph Agent["berth-agent (不链接 OTLP 依赖)"]
            GW["configsrv 网桥网关 (:7300)<br/>网桥校验 + 单实例 HMAC 鉴权 + 限流"]
            Uplink["低优先级压缩上送队列<br/>(otel-state.json 断点续传 + Ack/流控)"]
            Egress["极简出站中继 (~60 行 HTTP/2)<br/>附加加密 Header + PublicGuard + DialDeny"]
        end
        subgraph Plugin["berth-otel 独立插件进程<br/>(CLONE_NEWNET 断网 + chroot + cgroup v2)"]
            Proc["1. 解析 OTLP protobuf/JSON/gzip<br/>2. 锁定 berth.* 资源属性<br/>3. redact.Redactor 全字段脱敏<br/>4. 聚合 1m RED 直方图 + 智能抽样 Trace 瀑布<br/>5. 按外部目标分组压缩批处理"]
        end
        App -- "① 应用上送 (OTLP/HTTP)" --> GW
        GW -- "--listen-fd 3 (otel.sock)<br/>原始字节 + 已校验身份头" --> Proc
        Proc -- "紧凑 RED 桶 + 采样 Trace 包" --> Uplink
        Proc -- "--egress-fd 4 (otel-egress.sock)<br/>脱敏压缩 OTLP 字节 + dest_id" --> Egress
    end

    subgraph Control["控制面 (berth-panel)"]
        Ctrl["internal/panel/otel<br/>配置下发 / 接收批量入库 / 跨节点拼接 / FIFO 清理"]
        BerthDB[("berth.db<br/>配置与加密 Header")]
        TracesDB[("otel/&lt;org-slug&gt;/traces.db<br/>按组织隔离 · 90 天 / 100 MB FIFO")]
        MetricsDB[("otel/&lt;org-slug&gt;/metrics.db<br/>按组织隔离 · 1m/1h RED 直方图")]
        Moe["berth-moe (moejs 可选)<br/>低频动态采样 / OTel 告警富化"]
        Ctrl --> BerthDB
        Ctrl --> TracesDB
        Ctrl --> MetricsDB
        Ctrl -. "低频调用" .-> Moe
    end

    Control -- "mTLS gRPC: SetOtelPlugin + SetOtelConfig" --> Agent
    Uplink -- "② 节点上送 Panel<br/>(OtelTelemetryBatch / Ack)" --> Ctrl
    Egress -- "③ 可选外发上送<br/>(HTTPS OTLP/HTTP 或 gRPC)" --> Ext["外部 OTel 后端<br/>(Grafana / Axiom / Datadog / 自建)"]
```

**节点内双 Unix Socket 断网隔离流程（`berth-otel` 保持 100% `CLONE_NEWNET` 零网络栈）：**

```text
容器 --(网桥 :7300/v1/otel)--> berth-agent（网桥+单实例鉴权/限流，不链接 OTLP 依赖）
                                    │
                     --listen-fd 3 (otel.sock，原始 OTLP 请求 + 校验后的身份头)
                                    ▼
                          berth-otel（CLONE_NEWNET 断网 + chroot + cgroup v2）
                          解析 protobuf/JSON/gzip、锁定 berth.*、redact 脱敏、
                          聚合 1m RED 直方图、智能留存 Trace 瀑布、批处理
                           ╱                                        ╲
       紧凑 RED 桶 + 采样 Trace 包                    --egress-fd 4 (otel-egress.sock，
                  │                                   脱敏压缩后的成批字节 + destination_id)
                  ▼                                                  ▼
   berth-agent 批量上送队列                            berth-agent 极简出站中继（~60 行纯 HTTP/2）
   (OtelTelemetryBatch + Ack / otel-state.json)       附加加密 Header + PublicGuard + DialDeny
                  │                                                  │
                  ▼                                                  ▼
   berth-panel 按组织分库                                      外部 OTel 后端
   <DataDir>/otel/<org-slug>/{traces,metrics}.db      (Grafana / Axiom / Datadog / 自建)
```

### 2.3 上送链路详细设计（三段式完整闭环）

#### 段 ①：应用侧上送（容器 / Worker → `berth-agent` 网桥网关 → `berth-otel`）

1. **零代码自动发现与协议兼容**：
   - 容器启动时（服务 OTel 处于生效态），Agent 自动注入标准环境变量（见 2.5 节），官方 OTel SDK（Go / Node / Python / Java / Rust / .NET）及 Berth Worker 零硬编码自动向 `http://<bridge-gw>:7300/v1/otel` 上送。
   - **标准路径**：
     - `POST /v1/otel/v1/traces` → 返回标准 `ExportTraceServiceResponse`（含 `partialSuccess`）
     - `POST /v1/otel/v1/metrics` → 返回标准 `ExportMetricsServiceResponse`
     - `POST /v1/otel/v1/logs` → 返回标准 `ExportLogsServiceResponse`
   - **同时支持 Protobuf 与 JSON**：一期支持 `Content-Type: application/x-protobuf`（推荐）与 `application/json`（OTLP/HTTP JSON，经 `protojson` 解析，照顾轻量运行时与无完整 SDK 的服务），两者均支持 `Content-Encoding: gzip`（流式解压上限 `1 MiB`，超限返 `413` 防 gzip 炸弹）。二期补 `:7303` 网桥 OTLP/gRPC 端口。
2. **强身份防伪造与重启无缝恢复**：
   - `berth-agent` 启动时持久化 `DataDir/otel.key`（`0600`），启动容器前按 `HMAC-SHA256(otelKey, envID + "|" + instanceID + "|" + deploymentID)` 确定性派生单实例令牌 `botel_<hmac>` 注入 `OTEL_EXPORTER_OTLP_HEADERS=authorization=Bearer botel_<hmac>`（该键自动加入容器 `RedactEnv`）。
   - 网桥网关收到请求时：① 校验到达的监听网桥等于 `berth-<envID>`；② 常量时间比对令牌摘要定位精确容器实例；③ 施加单实例限流（默认 `50 req/s`、`2 MiB/s`）与单组织限流（`200 req/s`、`8 MiB/s`），超限返标准 `429 Too Many Requests` + `Retry-After: 1`；④ 将原始 HTTP 请求体连同可信内部头（`X-Berth-Org`、`X-Berth-Project`、`X-Berth-Env`、`X-Berth-Service`、`X-Berth-Deployment`、`X-Berth-Instance`、`X-Berth-Service-Name`、`X-Berth-Signals`）通过 `otel.sock` 透传给 `berth-otel`。
   - `berth-agent` 重启时从本机运行容器的 Berth 标签与 `otel.key` 重建令牌映射和容器 `*redact.Redactor`，**存量业务容器无需重启，上送零中断**。
3. **节点内清洗与脱敏（`berth-otel` 沙箱内）**：
   - 校验 `AnyValue` 嵌套深度 ≤ 8、单请求 Span/Log/DataPoint 总数 ≤ 2048，超限返 `400`。
   - **强制锁定**每个 `Resource` 上的 `berth.org`、`berth.project`、`berth.project.name`、`berth.environment`、`berth.environment.name`、`berth.service`、`berth.deployment`、`berth.instance`、`berth.node`、`service.instance.id`；若服务配置了 `service_name` 则锁定 `service.name`。
   - **全字段脱敏（Hard Rule #5）**：对 `Resource`、`Span`（Name/Attributes/Events/Status/Links）、`LogRecord`（Body/Attributes）、`Metric`（Description/DataPoint Attributes/Exemplars）内所有字符串调用该容器对应的 `*redact.Redactor`（自动遮蔽私有环境变量及其 base64/URL 编码与 `botel_` 令牌本身）；单属性 > 16 KiB 截断并标记 `berth.truncated=true`。
4. **上送健康状态感知（Onboarding 体验）**：
   - 节点记录每个 `(service_id, env_id)` 的 `last_received_at`、最近 1 分钟接收量与拒绝/限流计数，汇总为类似现有 Analytics 的服务状态徽标：`receiving`（近 5 分钟有数据）/ `idle`（曾收到过，当前静默）/ `never_received`（尚未收到，附 SDK 接入指引）/ `rate_limited` / `plugin_offline`。
5. **公网接入边界**：
   - 一期所有应用上送**严格限定在环境网桥内网**，不开放公网 OTLP 接收口，避免公网滥刷打爆 100 MB 存储；若未来需支持前端浏览器 RUM 或外部自建服务上送，作为三期单独走带域名白名单 + 专用只写 Token 的 Edge 入口评估。

#### 段 ②：节点 → Panel 内置存储上送（`berth-otel` → `berth-agent` → `berth-panel`）

为了既能在 Berth 里秒级看 Trace / RED，又不挤占控制面实时指令通道（部署、心跳、终端）：

1. **节点侧先聚合、先裁剪、再压缩上送**：
   - `berth-otel` 不把原始全量 OTLP 灌回 Panel，而是只产出两类高度紧凑的数据：
     - **`red_buckets[]`（1 分钟 RED 聚合桶）**：按 `(org_id, service_id, env_id, bucket_ts, operation_key)` 在节点内存累加，无论服务 QPS 是 10 还是 10,000，每分钟每个接口只产 1 条 ~100 字节的聚合记录（含 40 桶对数直方图）。
     - **`traces[]`（智能留存的精简 Trace 包）**：所有 `ERROR` Trace 与耗时 ≥ `slow_threshold_ms`（默认 `500ms`）的慢 Trace 100% 保留；正常快请求按 `store_normal_ratio`（默认 10%）留样本；单 Trace 超过 64 个 Span 时优先保留根 Span、全部报错 Span 与耗时 Top-N 关键路径 Span，其余折叠计数；属性精选核心语义字段（`http.*`、`db.*`、`rpc.*`、`messaging.*`、`exception.*`、`berth.*` 等，单 Span ≤ 4 KiB），异常堆栈截断至 2 KiB。
2. **独立低优先级批上送协议（不塞进 Heartbeat）**：
   - `Heartbeat.otel_status_json` 仅携带 < 1 KB 的插件状态、RSS、外发计数与各服务 `last_received_at` 摘要。
   - 遥测数据走现有 mTLS 流上的独立消息 `AgentMessage.otel_batch`（`OtelTelemetryBatch`，gzip 压缩，单批上限 `512 KiB`），按 **每 5 秒 或 缓冲满 256 KiB** 触发刷新，发送优先级低于心跳与部署控制命令。
3. **确认、幂等去重与断线续传**：
   - 每批带单调 `batch_id`（`node_id:seq`）；Panel 原子写入 `traces.db` / `metrics.db` 后回传 `OtelBatchAck{batch_id, accepted, throttle_ms}`。
   - 节点内存队列上限 `8 MiB`；Panel 断连或 Agent 优雅退出时将未确认队列持久化到 `DataDir/otel-state.json`（上限 `4 MiB`，同 `waf-state.json`），恢复后补报。
   - **幂等防重**：`traces.db` 按 `(org_id, trace_id, span_id)` 唯一键 `INSERT OR IGNORE`；`metrics.db` 维护最近 1 小时已确认的 `acked_batches(batch_id)` 表，重传同一批次不会重复累加 RED 请求量。
   - **Panel 背压分级降级**：当 Panel 写入忙或触发清理时在 `OtelBatchAck` 中带 `throttle_ms`（如 10–30s），节点自动拉长刷新周期；缓冲满时按优先级淘汰：**先丢正常快请求 Trace 样本 → 再丢慢请求冗余 Span → 最后保 RED 聚合桶与 Error Trace**。
   - **时钟偏差守卫（沿用 `WAF.md` 规则）**：Panel 拒绝超过未来 5 分钟或早于保留期（90 天）的异常时间戳记录并计入 `dropped`。
4. **跨节点分布式 Trace 自动拼接**：
   - 同组织服务 A（Node 1）调用服务 B（Node 2）共享同一 W3C `trace_id`，两个节点各自上送自己的 Span 到 Panel `traces.db`；Panel 按 `(org_id, trace_id)` 合并更新 `trace_summaries`（累加 `span_count` / `error_span_count`、扩展起止时间，并用 `parent_span_id == empty` 的根 Span 补齐 Root 摘要），前端查 `GET /orgs/{org}/traces/{trace_id}` 即可无感看到完整跨节点调用链瀑布。

#### 段 ③：节点 → 外部 OTel 后端外发上送（`berth-otel` → `--egress-fd 4` → 外部后端）

- 仅当组织配置了启用的 `otel_destinations` 时生效，与段 ② 内置存储完全解耦、互不阻塞。
- **`--egress-fd 4`（`otel-egress.sock`）极简中继协议**：
  - `berth-otel` 按目标独立 worker 批处理（`BatchSize = 512` / `FlushInterval = 2s`，单目标内存队列上限 `8 MiB`，满则 drop-and-count），完成脱敏与压缩后，经私密 Unix socket 向 `berth-agent` 发起内部 POST：
    - 内部头：`X-Berth-Org`、`X-Berth-Dest-ID`、`X-Berth-Signal`（`traces`/`metrics`/`logs`）、`X-Berth-Encoding`（`protobuf-gzip` / `grpc-frame`）
    - Body：已封装好的原始 OTLP 压缩字节（或带 5 字节 gRPC 帧头的 protobuf 字节）。
  - `berth-agent` 中继器核验 `(org, dest_id)` 合法并启用 → 附加内存中解密的目标 `Headers` → 经 `outbound.PublicGuard` + `DialDeny` + TLS 1.2+ + 禁重定向发往外部端点（HTTP 自动拼 `/v1/{signal}`；gRPC 经 HTTP/2 `Content-Type: application/grpc` 发往 `/opentelemetry.proto.collector.<signal>.v1.<Signal>Service/Export`，`berth-agent` 依然零 OTLP protobuf 依赖）→ 返回 `{status_code, error_class, retry_after_sec, rejected_count}`。
  - `berth-otel` 对可重试错误（429 / 502 / 503 / 504 / 超时 / 网络抖动）做指数退避（500ms→30s + full jitter，最多 4 次）；对 401/403/400/SSRF/TLS 错误立即放弃并记入 `last_error_class`。

### 2.4 按组织隔离的内置存储：`<DataDir>/otel/<org-slug>/traces.db` 与 `metrics.db`（90 天 / 100 MB 双限 FIFO）

每个实际启用 OTel 的组织在 Berth Panel 默认数据目录（`--data-dir`，默认 `/var/lib/berth`）下拥有独立的目录与双 SQLite 文件：

```text
<DataDir>/
  berth.db                          # 控制面主库（不存遥测）
  otel/
    <org-slug>/                     # 例如 acmeinc（Org.Slug 创建后不可变，仅含 [a-z0-9-]）
      traces.db                     # 该组织的 Trace 摘要 + 精简 Span 瀑布
      metrics.db                    # 该组织的 1m / 1h RED 指标 + 对数直方图
```

**物理隔离与安全约束：**
- **为何用 `Org.Slug` 而不是显示名 `Org.Name`**：`Org.Name` 可随时改名且可能含空格/特殊字符，而 Berth 的 `Org.Slug` 在创建后已由 [org.go](../../internal/panel/api/org.go#L67) 强约束不可变且为合法 DNS 字符集（`[a-z0-9-]`），既直观可读又天然无路径穿越风险。同时打开库时再做两道校验：① 严格正则校验 slug 不含 `/`、`\`、`..`；② 在每个 `traces.db` / `metrics.db` 的 `otel_meta` 表写入 `org_id` 并在打开时比对 `meta.org_id == orgID`（防组织删除后同名 slug 重建误读残留文件）；删除组织时自动 `os.RemoveAll(<DataDir>/otel/<org-slug>)`。
- **惰性创建 + 句柄 LRU 池**：插件关闭或组织未开启 OTel 时不创建目录与文件；Panel 维护有界连接池（默认最多常驻 32 个活跃组织的句柄对，空闲 > 5 分钟自动关闭并 checkpoint），避免多组织场景占用过多 FD 或破坏空闲内存基线。
- **SQLite 参数**：`PRAGMA journal_mode = WAL`、`PRAGMA synchronous = NORMAL`、`PRAGMA auto_vacuum = INCREMENTAL`、`PRAGMA busy_timeout = 5000`；打开后仍强制通过 `Org(orgID)` 作用域访问（双重遵守 Hard Rule #2），A 组织的高频写入或清理完全不会锁住 B 组织或主库 `berth.db`。

#### 1) `traces.db`（Trace 摘要 + 精简 Span 瀑布）
- `otel_meta`：`org_id`、`schema_version`、`created_at`（校验目录归属）。
- `trace_summaries`：`id`（自增 FIFO 序）、`service_id`、`environment_id`、`deployment_id`、`instance_id`、`trace_id`（16B BLOB）、`root_span_name`、`root_kind`、`http_method`、`http_route`、`http_status`、`status`（`unset/ok/error`）、`started_at_ns`、`duration_us`、`span_count`、`error_span_count`、`error_type`、`error_message`（≤256B）、`size_bytes`。
  - 索引：`(service_id, environment_id, started_at_ns DESC, id DESC)`、`(trace_id)`、`(service_id, status, started_at_ns DESC)`、`(started_at_ns, id)`。
- `trace_spans`：`id`、`trace_row_id`、`trace_id`、`span_id`（8B BLOB）、`parent_span_id`（8B BLOB）、`service_id`、`service_name`、`environment_id`、`name`、`kind`、`start_ns`、`duration_us`、`status`、`status_message`（≤256B）、`attrs_json`（≤4 KiB）、`events_json`（异常堆栈 ≤2 KiB）、`size_bytes`；唯一约束 `(trace_id, span_id)`。
- `trace_usage`：按 `(service_id, environment_id)` 实时累计 `bytes` 与 `trace_count`。

#### 2) `metrics.db`（核心 RED 指标与 P50/P95/P99）
- `otel_meta`：`org_id`、`schema_version`、`created_at`。
- `service_red_1m`（1 分钟精度，保留 7 天）与 `service_red_1h`（1 小时归并，保留最长 90 天）：
  - 主键：`(service_id, environment_id, bucket_ts, operation_key)`（单服务每分钟上限 200 个低基数 `operation_key`，超出归入 `__other__` 防高基数炸库）。
  - 指标列：`requests`、`errors`、`duration_sum_us`、`duration_max_us`、`hist_blob`（40 桶对数直方图覆盖 `0.5ms–60s`，支持跨节点直接按桶相加合并并在任意时间窗精确估算 **P50 / P95 / P99**）。
- `metric_usage` 与 `acked_batches(batch_id, acked_at)`（1 小时幂等窗口）。

#### 3) 单组织 90 天 / 100 MB 双限滚动清理（哪个先到清最早数据）
平台在 `/o/$org/plugins?plugin=otel` 可配默认单组织上限（并允许平台管理员对特定组织覆写）：
- `retention_days`：默认 `90`（范围 `1–90` 天）
- `max_storage_mb_per_org`：默认 `100`（范围 `32–2048` MB，按该组织 `traces.db + metrics.db` 及 WAL 总占用计，其中 `metrics.db` 享最多 20% 保护配额防止高频 Trace 冲掉 90 天 RED 趋势）

清理策略（每个活跃组织独立执行：后台每 5 分钟巡检 + 单组织写入达水位线立即触发）：
1. **时间先到**：删除该组织 `started_at_ns < now - retention_days`（`1m` 桶 > 7 天）的最早记录，分块 `LIMIT 2000` 并扣减 `*_usage`。
2. **容量先到**：以该组织目录 `traces.db` + `metrics.db`（含 `-wal`）实际磁盘字节与 `usage` 较大值为准；一旦达到 `100 MB`，按 `started_at_ns ASC, id ASC` 逐批删除最早数据直至回落 **85% 水位线（85 MB）**，避免在边界抖动。
3. **物理空间真回收**：清理后执行 `PRAGMA incremental_vacuum(N)` 与 `PRAGMA wal_checkpoint(TRUNCATE)`，确保 `<DataDir>/otel/<org-slug>/` 真实磁盘体积收敛在 100 MB 以内。
4. **零跨组织影响**：因为物理分库，A 组织刷满 100 MB 只淘汰 A 组织自己的最旧数据，B 组织的 90 天记录与写入延迟完全不受影响。

### 2.5 组织级外发目标（`otel_destinations`）与服务级配置（`Service.OTel`）

- **组织级外发目标 `otel_destinations`**（选配，存 `berth.db`，ID 前缀 `otd_`，每组织最多 5 个）：
  - 字段：`name`、`target_type`（一期 `external`，二期支持同组织内网 `service`）、`protocol`（`http` / `grpc`）、`endpoint`（公网 `https://` 基础 URL）、`headers`（组织 DEK 加密，`purpose = "otel-destination-headers"`，修改 `scheme://host:port` 或 `protocol` 时强制重填 Header）、`signals`、`project_ids`、`include_previews`（默认 `false`）、`trace_url_template`（可选外部跳转，强校验 `https://`）、`enabled`。
  - 抽取 `internal/panel/logdrains` 的 OTLP 发送器、SSRF `PublicGuard` 与错误分类到共享包 `internal/otlpexport`，`log_drains` 保持完全兼容。
- **服务级配置 `core.Service.OTel`**：
  ```json
  {
    "otel": {
      "mode": "auto",
      "service_name": "",
      "protocol": "http/protobuf",
      "traces_sampler_ratio": 1.0,
      "slow_threshold_ms": 500,
      "store_normal_ratio": 0.1,
      "signals": ["traces", "metrics", "logs"],
      "include_previews": false
    }
  }
  ```
  - 生效判定：`平台 otel 插件已启用` **且** `项目 otel 能力已开启`（或服务显式 `mode: "on"`）**且** 服务非 `"off"`（数据库与平台内部服务在 `"auto"` 下默认关闭；Preview 环境默认关闭，除非服务或目标开启 `include_previews`）。
- **自动注入的标准环境变量**：
  - `OTEL_EXPORTER_OTLP_ENDPOINT`（`http://<bridge-gw>:7300/v1/otel`）
  - `OTEL_EXPORTER_OTLP_PROTOCOL`（`http/protobuf`，二期可选 `grpc`）
  - `OTEL_EXPORTER_OTLP_HEADERS`（`authorization=Bearer botel_<hmac>`，**机密，自动加入 `RedactEnv`**）
  - `OTEL_SERVICE_NAME`、`OTEL_RESOURCE_ATTRIBUTES`、`OTEL_TRACES_EXPORTER`、`OTEL_METRICS_EXPORTER`、`OTEL_LOGS_EXPORTER`、`OTEL_TRACES_SAMPLER`、`OTEL_TRACES_SAMPLER_ARG`（均加入 `core.PublicLogVariable`，避免日志误脱敏）。

### 2.6 复用 `berth-moe`（`moejs`）引擎的低频可编程钩子

在现有 `internal/moehooks` 上扩展低频无状态 JS 钩子，**绝不进入逐 Span 热路径**，未开 `berth-moe` 或执行失败/超时自动退回内置默认行为：

| 钩子类型 | 触发时机与频率 | 输入（已脱敏，≤ 128 KiB JSON） | 输出与生效方式 |
|---|---|---|---|
| `otel_sampling` | 控制面每 30–60 秒或发版/告警变化时低频刷新 | `{service_id, environment_kind, recent_deployment_age_sec, rpm, error_rate, p95_ms, current_ratio}` | `{traces_sampler_ratio, slow_threshold_ms, store_normal_ratio}`（经宿主边界夹紧后下发 `berth-otel`，如发版前 10 分钟或错误率 > 1% 自动 100% 留存） |
| `otel_alert` | OTel 错误率/P95 告警跃迁时（接入 `alerts` & `notify`） | `{event, service, environment, operation, error_rate, p95_ms, rpm, sample_trace_id, sample_error_type, sample_error_message, default_title, default_message}` | `{suppress, severity, title, message, tags}`（告警降噪、错误归因富化、自定义通知文案） |
| `otel_error_group`（可选） | 遇到未知新错误模式时低频调用（带 LRU 缓存，每服务 ≤ 10 次/分） | `{service, operation, http_status, error_type, error_message_prefix}` | `{fingerprint, label}`（自定义错误分组指纹） |

### 2.7 四层界面入口、API、CLI 与 MCP

严格遵循 Berth 现有的“平台插件 → 项目能力 → 服务设置 / 服务观测”四层导航结构：

1. **平台插件页：`/o/$org/plugins?plugin=otel`**（`web/src/routes/o.$org.plugins.tsx`、`plugin-settings.tsx`）
   - 全局启用开关、单节点 CPU / 内存预算（默认 1 核 / 128 MiB）、默认单组织内置存储保留天数（默认 90 天）与单组织空间上限（默认 100 MB）、各已启用组织的 `<DataDir>/otel/<org-slug>/` 实时占用汇总、各 Worker 节点状态 / RSS / 丢弃率。
2. **项目“能力”页 + 项目顶部 `OTEL` 显示 Tab**（类比现有 `analytics` 能力）：
   - `/o/$org/projects/$project/settings/capabilities`（`web/src/components/capabilities.tsx`）：在 `ORDER` 中新增 **`otel`** 能力开关（平台未启用 `berth-otel` 插件时置灰并附引导链接至 `/o/$org/plugins?plugin=otel`）。
   - 项目开启 `otel` 能力后，项目顶部导航（`web/src/components/shell.tsx`）自动显示 **`OTEL` 显示 Tab**（`/o/$org/projects/$project/otel`）：
     - **服务 OTel 概览表**：列出项目内所有非数据库服务的启用状态、上送状态徽标（`receiving / idle / never_received / rate_limited`）、近 1h RPM / 错误率 / P95 延迟，支持一键开关或点击跳单服务 Traces；
     - **项目级跨服务 Trace 检索与瀑布**：按 `trace_id` / 状态 / 耗时 / 服务筛选跨服务完整调用链（例如 `web → api → worker`）；
     - **接入与上送调试卡片**：展示环境网桥状态、各语言最小 SDK 接入示例（Go / Node / Python / Worker）和最近上送诊断。
3. **服务设置新增 `OTEL` 设置 Tab**：`/o/$org/services/$service/settings?tab=otel`
   - 在 `SERVICE_SETTINGS_TABS`（`web/src/components/service-settings-tabs.tsx`）中增加 `'otel'`，**当平台 `berth-otel` 插件已启用（且非数据库/非平台内部服务）时自动显示在服务设置分段栏中**（`常规 / 部署 / 网络 / 资源 / OTEL / 危险操作`）。
   - 配置项：启用模式（自动继承项目能力 / 开启 / 关闭）、自定义 `service.name`、上送信号勾选（Traces / Metrics / Logs）、协议选择（一期 `http/protobuf`，二期可选 `grpc`）、SDK 采样率、慢请求阈值（默认 500ms）、正常请求瀑布留存比例（默认 10%）、Preview 开关、以及二期的 `moejs` 钩子绑定（`otel_sampling` / `otel_alert`）。
   - 底部附 **“当前生效环境变量预览”**（`OTEL_EXPORTER_OTLP_HEADERS` 显示脱敏掩码）与实时上送状态徽标。
4. **服务顶部 `OTEL`（Traces / APM）观测 Tab**：`/o/$org/services/$service/otel`
   - 在 `SERVICE_TABS` 与 `shell.tsx` 的 `ALL_TABS` 中新增 `otel`（仅当平台 `otel` 插件启用且该服务 OTel 生效时展示，与 `analytics` 的条件展示逻辑完全一致）：
     - **RED 趋势图**（请求量、错误率、P50/P95/P99，支持 `15m / 1h / 6h / 24h / 7d / 30d / 90d`）
     - **Top Operations / Routes 表**（Datadog 风格，点击即过滤下方 Trace）
     - **Trace 过滤列表 + Span Waterfall 抽屉**（Axiom 风格，支持关键路径高亮、报错 Span 定位、精选属性与脱敏堆栈、一键跳关联 Runtime Logs 或外部 Trace URL）。
5. **组织设置 Observability**：与 Log Drains 并排展示 `OTel Destinations`（选配外发目标 + 测试发送按钮），以及本组织内置 `traces.db` / `metrics.db` 当前已用容量条（如 `24.6 MB / 100 MB · 最早记录 42 天前`）。
6. **核心 API（全走 `store.Org(orgID)`）**：
   - 平台：`GET/PUT /api/v1/plugins/otel`
   - 项目能力：复用 `GET/PUT /api/v1/orgs/{org}/projects/{project}/capabilities`（新增 `otel` 键）+ `GET /api/v1/orgs/{org}/projects/{project}/otel/overview` + `GET /api/v1/orgs/{org}/projects/{project}/otel/traces`
   - 服务观测与配置：`GET /api/v1/orgs/{org}/services/{service}/otel/red`、`GET /api/v1/orgs/{org}/services/{service}/otel/traces`、`GET /api/v1/orgs/{org}/traces/{trace_id}`、`PATCH /api/v1/orgs/{org}/services/{service}`（含 `otel`）
   - 组织外发：`GET/POST/PUT/DELETE /api/v1/orgs/{org}/otel-destinations` 及 `.../test`
   - CLI & MCP：新增 `berth otel overview|traces|red`、`berth otel-destinations ...`、`berth service update --otel-mode ...`；MCP `secretParams` 覆盖 `headers[].value`。

### 2.8 二期扩展能力

- **网桥 OTLP/gRPC 接入端口（`--otel-grpc-port`，默认 `7303` 或 `off`）**：在 `eastwest/iptables.go` 与 `ConfigPort` 同模式放行，经 `otel.sock` 透传给 `berth-otel`。
- **同组织内网自托管目标（`target_type: "service"`）**：允许外发目标指向同组织内部署在 Berth 里的 OTel 后端服务（Grafana LGTM / VictoriaTraces / Jaeger / SigNoz），Panel 校验归属并下发受控后端地址，零 SSRF。
- **Traefik v3 按需边缘根 Span**：仅当节点有服务开启 `edge_tracing: true` 时防抖开启 Traefik OTLP Tracing，按 Berth 渲染的 `traefik.router.name` 多租户分流并剔除敏感头【待验证：确认 Traefik v3.5.4 router 属性键名】。
- **日志-链路联动**：`logdrains/otlp.go` 与 `runtimelogs` 提取 JSON/logfmt 日志的 `trace_id`/`span_id`，打通 Trace 瀑布 ↔ 运行日志双向跳转。

## 3. 失效情况

| 情况 | 行为 |
|---|---|
| `berth-otel` 插件未启用 | 不下载二进制、不启进程、不建 `traces.db`/`metrics.db`、不注入 `OTEL_*`；服务设置不显示 `OTEL` Tab，项目能力中置灰提示 |
| `berth-otel` 遇到 gzip 炸弹 / 恶意大包 / OOM | 流式解压上限 1 MiB 返 413；cgroup `memory.max` / RSS 监控仅重启 `berth-otel`，`berth-agent` 与业务容器不受影响 |
| 单组织内置存储先达 100 MB 或先达 90 天 | 仅针对该组织的 `<DataDir>/otel/<org-slug>/` 分批按 `started_at_ns ASC` FIFO 清理至 85 MB 水位线，并执行 `incremental_vacuum` 真回收磁盘，完全不影响其他组织 |
| 组织被删除或同名 slug 重建 | 删除组织时清理 `<DataDir>/otel/<org-slug>/`；打开库时校验 `otel_meta.org_id == orgID`，杜绝误读残留数据 |
| 节点与 Panel 短暂断连或 Panel 忙 | 节点用 `otel-state.json`（上限 4 MiB）断点续传；Panel 通过 `OtelBatchAck.throttle_ms` 施加背压；队满优先保 RED 桶与 Error Trace；重传按 `(org_id, trace_id, span_id)` 与 `acked_batches` 幂等去重 |
| 外部 OTel 后端宕机或 429 限流 | 外发队列有界（8 MiB/目标）drop-and-count，**不影响内置 `traces.db`/`metrics.db` 上送与业务容器** |
| 被攻破容器伪造 `berth.org` / `service.name` | 网桥 + 单实例 HMAC 令牌强绑定容器，`berth-otel` 强制覆写 `berth.*` 属性，伪造无效 |
| 业务误把密码写入 Span Attribute | `berth-otel` 在落库与外发前统一调用容器 `*redact.Redactor` 脱敏，含 base64/URL 变体与 `botel_` 令牌 |
| `berth-moe` 未启用或 `moejs` 钩子超时/报错 | 自动回退静态采样率 / 默认告警文案，绝不阻塞数据上送或告警发送 |
| `berth-agent` 重启或原地升级 | 通过 `DataDir/otel.key` 与运行容器标签重建令牌映射与脱敏器，存量容器无需重启、遥测不中断 |
| 修改外发目标 URL 主机企图窃取旧 Header | 更新接口校验 `scheme://host:port` 与 `protocol`，变化时强制重填全部 Header 值（422） |

## 4. 不做和以后做

- **不做：在 `berth.db`（控制面主库）中存 Trace 或自定义 Metric。** 强制拆分为独立 `traces.db` / `metrics.db`。
- **不做：在 `metrics.db` 中存无界高基数自定义 OTel Metric。** `metrics.db` 只存低基数 RED + 对数直方图；全量自定义 Metric 走外发目标或二期同组织内网服务目标。
- **不做：一期开放公网 OTLP 接收口。** 一期仅限环境网桥内网上送，彻底消除公网滥刷与令牌暴露风险。
- **不做：用 `moejs` 处理逐条 OTLP 热路径数据。** 仅做低频采样与告警富化钩子。
- **以后做（第三期）：**
  - 基于跨服务 `trace_spans` 边关系的轻量 Service Map（依赖拓扑图）。
  - 一键自托管观测栈模板（Grafana LGTM / VictoriaTraces / Jaeger）。
  - `berth.json` / Compose 导入导出声明 `otel`；按需评估带域名白名单的浏览器 RUM Edge 上送入口。

## 5. 改动范围

| 路径 | 归属（`AGENTS.md`） | 改动 |
|---|---|---|
| `internal/core` | integrator | `PluginStatus`、`OTelPlatform`、`OTelDestination`、`ServiceOTel`、能力枚举新增 `otel`、Trace/RED 视图类型、`PublicLogVariable` 补充公开 `OTEL_*` 键 |
| `proto/agent/v1/agent.proto` | integrator | `SetOtelPlugin`、`SetOtelConfig`、`RunContainer.otel`、`Heartbeat.otel_status_json`、`OtelTelemetryBatch`、`OtelBatchAck` |
| `internal/panel/store/` | integrator | `otel_destinations` 与项目 `otel` 能力接口 |
| `internal/panel/pluginhost`（新） | panel-core / orchestrator | 从 `waf` / `moe` 抽取公共插件验签缓存分发与节点对账底座 |
| `internal/agent/pluginhost`（新） | agent-runtime | 从 `wafplugin` / `moeplugin` 抽取公共守护器、Linux 断网沙箱与 cgroup v2 启动器 |
| `internal/otlpexport`（新） | orchestrator | 从 `logdrains` 抽取共享 OTLP 发送器、SSRF `PublicGuard` 与错误分类 |
| `cmd/berth-otel`（新） | agent-runtime | 独立签名插件：OTLP/HTTP(protobuf/JSON/gzip，二期 gRPC) 解析、属性锁定、`redact` 脱敏、RED 直方图聚合、Trace 智能留存裁剪、双 Socket 批处理 |
| `internal/panel/otel`（新）与 `internal/panel/otelstore`（新） | orchestrator / panel-core | 插件管理、外发目标 CRUD、接收批量上送与跨节点 Trace 拼接、`traces.db`/`metrics.db` 独立库与 90 天/100 MB FIFO 清理 + 跨租户测试 |
| `internal/panel/store/sqlite` | panel-core | `berth.db` 迁移：`otel_destinations` 表与 `services.otel_json` 列及跨租户测试 |
| `internal/panel/api` | panel-core | `/plugins/otel`、项目能力与 `/otel/overview|traces`、服务 `/otel/red|traces`、`/traces/{trace_id}`、`/otel-destinations`、`patchService`、审计与 OAuth Scope |
| `internal/panel/deploy` | orchestrator | 注入 `OTEL_*` 占位变量与 `RunContainer.otel` |
| `internal/agent/configsrv`、`internal/agent/configserver.go`、`internal/agent/dispatch.go`、`internal/agent/otelplugin`（新） | agent-runtime | `:7300/v1/otel` 鉴权限流透传、`otel.key` 令牌派生、`--egress-fd 4` 出站中继、`OtelTelemetryBatch` 队列与 `otel-state.json` 续传 |
| `internal/moehooks`、`internal/moeruntime`、`internal/panel/alerts` | orchestrator / panel-core | 二期：`otel_sampling`、`otel_alert`、`otel_error_group` 钩子与 OTel 错误率/P95 告警 |
| `.github/workflows/release.yml` | integrator | 构建并签名 `berth-otel-linux-amd64` / `berth-otel-linux-arm64` |
| `cmd/berth-panel`、`cmd/berth-agent` | integrator | 接线与可选参数 |
| `cli/` | web / integrator | CLI 与 `cli/catalog`（自动同步 MCP，`headers[].value` 脱敏） |
| `web/` | web | `/o/$org/plugins?plugin=otel`、项目能力页与 `/o/$org/projects/$project/otel` Tab、服务设置 `?tab=otel` Tab、服务顶部 `/o/$org/services/$service/otel` 观测页、组织外发目标设置 |
| `docs/ARCHITECTURE.md`、`docs/API.md` | integrator | 随实现更新 |

## 6. 分期和工作量

| 期 | 内容 | 工作量 |
|---|---|---|
| 1a | 抽取公共插件底座 `internal/panel/pluginhost` 与 `internal/agent/pluginhost`，迁移 `waf` / `moe` 复用（零行为变化） | S–M（约 4–6 天） |
| 1b | `cmd/berth-otel` 断网插件 + 三段式上送链路（网桥 OTLP/HTTP + `OtelTelemetryBatch`/Ack 幂等续传 + `--egress-fd 4` 出站中继）+ `traces.db`/`metrics.db`（90 天/100 MB FIFO）+ `OTEL_*` 自动注入 + 外发目标 + 四层 UI（插件页 / 项目能力与 `OTEL` Tab / 服务设置 `OTEL` Tab / 服务 `OTEL` 观测页）+ CLI/MCP | L（约 2–3 周） |
| 2 | 复用 `berth-moe`（`moejs`）低频钩子（`otel_sampling` + `otel_alert`）+ OTel 告警规则 + 网桥 OTLP/gRPC（`:7303`）+ 同组织内网 `service` 目标 + Traefik v3 按需边缘根 Span + 日志 `trace_id` 联动 | M–L（约 2 周） |
| 3 | 轻量 Service Map 拓扑图、一键自托管观测栈模板（Grafana LGTM / VictoriaTraces / Jaeger）、`berth.json` 声明支持 | S–M（约 1 周） |

## 7. 默认决定

以下取舍已按讨论定下，需要调整随时改：

1. **独立签名插件 `berth-otel` + 共用 `pluginhost` 底座（`waf`/`moe`/`otel` 共用）。** 关闭零开销、`berth-agent` 零链接 OTLP 依赖。
2. **双 Unix Socket 保持 `berth-otel` 100% `CLONE_NEWNET` 断网隔离。** 解析不可信流量完全断网，外部 API Key 仅留在 `berth-agent` 出站中继中。
3. **三段式上送解耦，独立批量压缩通道不挤占控制面心跳。** 应用仅经环境网桥内网上送（支持 `protobuf` + `json` + `gzip`）；节点聚合裁剪后经 `OtelTelemetryBatch` + `Ack`（幂等去重 + `otel-state.json` 续传 + 背压降级）上送 Panel；外发通过 `--egress-fd 4` 独立队列直连。
4. **按组织独立分库 `<DataDir>/otel/<org-slug>/traces.db` + `metrics.db`，每组织独立 90 天 / 100 MB 先到先清。** 依托 `Org.Slug` 创建后不可变特性实现直观物理隔离（库内 `otel_meta.org_id` 二次校验），辅以句柄 LRU 池控 FD；错误与慢请求 100% 留瀑布，正常快请求默认 10% 留样本但 100% 计入 RED 40 桶对数直方图。
5. **四层原生 UI 入口：平台插件页 → 项目能力开关与顶部 `OTEL` 显示 Tab → 服务设置 `OTEL` Tab → 服务观测 `OTEL` Tab。** 未启用插件时对现有界面完全零干扰。
6. **复用 `berth-moe`（`moejs`）仅做低频采样与告警钩子，绝不进逐 Span 热路径。** 未启用或超时自动退回内置默认行为。

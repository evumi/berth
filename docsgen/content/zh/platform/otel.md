---
nav: OpenTelemetry（OTel）
summary: 断网隔离的 berth-otel 插件、三段式上送链路、按组织隔离的内置 RED/Trace/服务拓扑/错误追踪看板、外发目标、moejs 钩子与 CLI/MCP
---
# OpenTelemetry（OTel）

Berth 以独立签名节点插件（`berth-otel`）的形式提供 OpenTelemetry 可观测能力，配套按组织物理隔离的内置存储和可选 OTLP 外发。关闭插件时，Berth 不会下载二进制、不会启动采集进程、不会创建遥测数据库，也不会向容器注入任何 `OTEL_*` 环境变量。

## 双 Unix Socket 断网隔离架构 {#architecture}

`berth-otel` 与 `berth-agent` 分开构建，`berth-agent` 零链接 OTLP 依赖。在 Linux 上，每个工作节点或入口节点的 agent 会在精简 `chroot` 中以 UID/GID `65534` 启动 `berth-otel`，并启用 `CLONE_NEWNET | CLONE_NEWPID | CLONE_NEWIPC | CLONE_NEWNS` 与独立 `berth-otel` cgroup v2（`pids.max=64`，可配 CPU 与 `memory.max`）。由于 `berth-otel` 完全断网、没有任何网络接口，它只通过两个继承的 Unix 域套接字（`--listen-fd 3` 和 `--egress-fd 4`）通信：

```diagram:otel-architecture
容器 --(:7300/v1/otel 或 :7303 gRPC)--> berth-agent
                                        (鉴权/限流，零 OTLP 依赖)
                                           │
      --listen-fd 3 (otel.sock: 原始 OTLP + 校验后的 X-Berth-* 头)
                                           ▼
                                       berth-otel
                          (CLONE_NEWNET 断网 + chroot + UID 65534)
                          解析 protobuf/JSON/gzip · 锁定 berth.* · 脱敏
                          1 分钟 RED 直方图 · 智能留存 Trace · 批处理
                                  │                        │
        紧凑 RED 桶 + 留存 Trace 包│                        │--egress-fd 4
                                  │                        │(otel-egress.sock)
                                  ▼                        ▼
                     berth-agent 批量上送队列     berth-agent 出站中继 (h2c)
                    (OtelTelemetryBatch + Ack)  (内存 Header + PublicGuard)
                                  │                        │
                                  ▼                        ▼
                      berth-panel 按组织分库       外部或同组织 OTLP 后端
                 <DataDir>/otel/<org-slug>/*.db  (Axiom/Grafana/Jaeger/VT)
```

外部目标的 API Key 始终只留在 `berth-agent` 内存中，永不进入 `berth-otel` 沙箱。OOM 或恶意畸形包最多只会导致 `berth-otel` 重启，不会影响 `berth-agent` 或业务容器。

## 四层启用与界面流程 {#workflow}

1. **平台插件页**（`/o/$org/plugins?plugin=otel`，平台管理员）：开启 `berth-otel`，设置单节点 CPU（`1–16` 核，默认 `1`）与内存上限（`64–4096` MiB，默认 `128`）、默认单组织保留天数（`1–90` 天，默认 `90`）与空间上限（`32–102400` MB，最大 100 GB，默认 `100`）、可选网桥 OTLP/gRPC 端口（默认 `7303`，`0` 关闭），并查看各节点 RSS/计数与各组织磁盘占用。另见[平台插件](/docs/platform/plugins)。
2. **项目能力与项目 `OTEL` 标签页**：在**项目设置 → 能力**中打开 `otel`（需先启用平台插件）。项目顶部导航随即出现 **OTEL** 标签页（`/o/$org/projects/$project/otel`），包含四个视图：
   - **服务概览**：展示项目内各服务的模式、实时上送状态（`receiving`、`idle`、`never_received`、`rate_limited`、`plugin_offline`、`disabled`）以及近 1 小时请求数、错误率与 P95 延迟，支持直接切换模式。
   - **跨服务链路**：按状态、操作名、HTTP 状态码、最小耗时、服务或 `trace_id` 检索项目内所有服务的完整调用链。
   - **交互式服务拓扑（Service Map）**：从跨服务 `trace_spans` 自动推导调用方到被调方的依赖图，展示每条边的调用量、错误率和平均耗时。
   - **快速接入**：提供 Go、Node.js、Python 和 Worker 的最小 SDK 接入代码。
3. **服务设置 `OTEL` 标签页**（`/o/$org/services/$service/settings?tab=otel`）：平台插件启用后，非数据库、非平台内部服务自动展示此标签页。可配置 `mode`（`auto` / `on` / `off`）、自定义 `service_name`、`protocol`（`http/protobuf` 或 `grpc`）、`signals`（`traces`、`metrics`、`logs`）、`traces_sampler_ratio`、`slow_threshold_ms`（默认 `500`）、`store_normal_ratio`（默认 `0.1`）、`include_previews`、`edge_tracing`、`browser_rum` / `browser_allowed_origins`，以及可选的仅组织所有者可绑定的 `moejs` 钩子 `ScriptVersion` ID（`jsv_*`）。页面底部提供**当前生效 `OTEL_*` 环境变量预览**（Bearer 令牌已掩码）与实时上送状态。
4. **服务 `OTEL` 观测标签页**（`/o/$org/services/$service/otel`）：服务 OTel 生效时展示。包含 RED 趋势图（请求量、错误率、P50/P95/P99，支持 `15m` 到 `90d`）、可点击过滤下方链路的 Top Operations 表，以及带 **Span 瀑布抽屉**的链路浏览器。

## 三段式遥测上送链路 {#reporting}

### 第一段：应用到节点网桥

服务 OTel 生效时，容器启动前会自动注入标准 OpenTelemetry 环境变量，官方 OTel SDK 无需硬编码地址即可直接上送：

| 环境变量 | 值 | 说明 |
|---|---|---|
| `OTEL_EXPORTER_OTLP_ENDPOINT` | `http://<bridge-gw>:7300/v1/otel`（HTTP）或 `http://<bridge-gw>:7303`（gRPC） | 由 `berth-agent` 改写为当前环境网桥网关 IP |
| `OTEL_EXPORTER_OTLP_PROTOCOL` | `http/protobuf`（默认）或 `grpc` | 与服务配置一致（`grpc` 需启用网桥 gRPC 端口） |
| `OTEL_EXPORTER_OTLP_HEADERS` | `authorization=Bearer botel_<hmac>` | 凭据，自动加入容器日志与 Span 脱敏清单 |
| `OTEL_SERVICE_NAME` | 自定义 `service_name` 或服务 slug | 已加入 `core.PublicLogVariable` 公开诊断变量白名单 |
| `OTEL_RESOURCE_ATTRIBUTES` | `deployment.environment.name=...,berth.org=...,berth.project=...,berth.environment=...,berth.service=...` | 与用户自定义属性合并；入站时 `berth.*` 属性强制锁定 |
| `OTEL_TRACES_EXPORTER`、`OTEL_METRICS_EXPORTER`、`OTEL_LOGS_EXPORTER` | `otlp` 或 `none` | 对应已启用的 `signals` |
| `OTEL_TRACES_SAMPLER`、`OTEL_TRACES_SAMPLER_ARG` | `parentbased_traceidratio` 与采样率 | 生产与 Preview 默认均为 `0.1`（错误与慢请求链路在节点侧仍保持 100% 留存） |

- **协议与校验**：HTTP 接口接收 `POST /v1/otel/v1/{traces,metrics,logs}`，同时支持 `application/x-protobuf` 与 `application/json` 以及 `Content-Encoding: gzip`（流式解压上限 `1 MiB`，超限返回 `413`）。网桥 OTLP/gRPC 监听 `--otel-grpc-port`（默认 `7303`，可设 `off`）。入站校验 `AnyValue` 嵌套深度 ≤ `8`、单请求条目数 ≤ `2048`（超限返回 `400`）。
- **单实例鉴权与重启无中断**：`berth-agent` 使用 `<DataDir>/otel.key`（`0600`）按 `envID|instanceID|deploymentID` 确定性派生 `botel_<hmac>`，校验请求确实来自容器所属的 `berth-<envID>` 网桥，并执行单实例（`50 req/s`、`2 MiB/s`）与单组织（`200 req/s`、`8 MiB/s`）限流（超限返 `429` + `Retry-After: 1`）。agent 重启时从运行容器标签重建令牌表和脱敏器，业务容器无需重启。
- **属性锁定与全脱敏**：`berth-otel` 会剥离客户端在 Resource、Span、Event、Link、Log、Metric 中自行伪造的所有 `berth.*` 属性，强制锁定平台校验后的 `berth.*` 身份属性，并用容器对应的 `redact.Redactor` 对字符串与数值属性全脱敏（私有变量及其 base64/URL 编码与 `botel_` 令牌均替换为 `***`；超过 `16 KiB` 的属性截断并标记 `berth.truncated=true`）。
- **边缘根 Span 与 Request-ID 关联**：服务开启 `edge_tracing: true` 后，Berth Edge 会在入口注入/透传 W3C `traceparent`、在响应头返回 `X-Berth-Trace-Id`（与 `X-Berth-Id` 对应），并生成带有平台校验 `berth.request_id`（`X-Berth-Request-Id`）与 `berth.id`（`X-Berth-Id`）的边缘根 Span；在链路列表或 CLI 中可直接按 `trace_id`、`X-Berth-Request-Id` 或完整 `X-Berth-Id`（`--request-id`）检索对应 Trace。
- **第一方浏览器 RUM 接入（`/_berth/otel/v1/traces`）**：开启 `browser_rum: true` 后，服务绑定域名上会开放第一方边缘 OTLP/HTTP Trace 接收口 `POST /_berth/otel/v1/traces`（可额外配置最多 `16` 个显式 `https://` `browser_allowed_origins`，禁用通配符）。Berth Edge 在转发到 `berth-otel` 前强制校验 `Origin` 白名单并执行严格匿名限流（单包 ≤ `128 KiB`、单 IP/域名 `30 req/min`、单域名 `300 req/min`、并发上限边缘 `64` / 单域名 `16`）。

### 第二段：节点到 Panel 内置存储

`berth-otel` 在节点本地先聚合裁剪，再批量压缩回传控制面：

- **1 分钟 RED 聚合桶**：按 `(service_id, environment_id, bucket, operation)` 聚合，单服务每分钟上限 `200` 个操作键（超出归入 `__other__`），每条携带 40 桶对数延迟直方图（覆盖 `0.5 ms` 至 `>60 s`），支持跨节点按桶相加精确估算 P50/P95/P99。
- **智能 Trace 留存**：`100%` 保留 `error` 链路与耗时 ≥ `slow_threshold_ms`（默认 `500 ms`）的慢链路；正常快请求按 `store_normal_ratio`（默认 `10%`）抽样留存。超过 `64` 个 Span 的链路优先保留根 Span、全部报错 Span 及最慢关键路径 Span（单 Span 属性 ≤ `4 KiB`，异常事件 ≤ `2 KiB`）。
- **低优先级可靠上送**：`berth-agent` 每 `5 s` 抽取批次并压缩为 `OtelTelemetryBatch`（单批压缩上限 `512 KiB`，Panel 解压硬上限 `4 MiB`），附带单调 `batch_id`（`<node_id>:<seq>`）。节点内存队列上限 `8 MiB`，断连或退出时持久化最多 `4 MiB` 至 `<DataDir>/otel-state.json`。Panel 返回 `OtelBatchAck` 及 `throttle_ms` 背压；队列满时先淘汰普通快请求 Trace，优先保留 RED 桶与错误 Trace。Panel 执行 `+5 分钟` / `-retention_days` 时钟偏差守卫，并按 W3C `trace_id` 自动拼接跨节点调用链。

### 第三段：可选 OTLP 外发目标

组织所有者可在**组织设置 → 日志转发**（`/o/$org/settings/log-drains`）或直接进入**项目 → OpenTelemetry → 外发目标**配置外发目标（支持「组织内全部项目」或「仅指定项目」两种作用域，便于按项目分配独立 Axiom Dataset / Better Stack Source；与内置存储完全解耦，单目标内存队列 `8 MiB`，对 `429`/`5xx`/网络错误按 `500 ms` 到 `30 s` 指数退避重试）：

- **外部 OTLP 后端**（`target_type: "external"`）：公网 `https://` OTLP/HTTP（基础 URL，不带末尾 `/v1/{signal}`）或 OTLP/gRPC（`https://host:port`）。控制台内置 **Grafana Cloud**（自动 Base64 Basic 鉴权）、**Axiom**（`Bearer` + `X-Axiom-Dataset`）、**Datadog**（`dd-api-key` + 多站点）、**Honeycomb**（`x-honeycomb-team`）、**Better Stack**（`Bearer`）、**New Relic**（`api-key`）与 **SigNoz**（`signoz-ingestion-key`）预设，选中后自动填充端点并按平台规范组装加密认证请求头，亦支持任意自定义 OTLP 后端。出站经 `outbound.PublicGuard` + `DialDeny`、TLS 1.2+ 且禁止重定向。
- **同组织内网服务**（`target_type: "service"`）：直接指向同一组织内部署在 Berth 中的 OTel 后端服务，内置三个一键模板：**Grafana LGTM**（`otel-lgtm`：UI `:3000`、OTLP/gRPC `:4317`、OTLP/HTTP `:4318`）、**Jaeger v2**（`jaeger`：UI `:16686`、OTLP/gRPC `:4317`、OTLP/HTTP `:4318`）与 **VictoriaTraces**（`victoriatraces`：UI 与 OTLP/HTTP `:10428`、OTLP/gRPC `:4317`）。后端地址由 Panel 服务端校验解析，无需暴露公网 OTLP 端口。
- **同源凭据守卫与外部跳转**：Header 值使用组织 DEK 加密存储（列表仅返 `last4`）。修改 `target_type`、`protocol`、外部 `scheme://host:port` 或目标 `service_id`/`port` 时必须重新填写全部 Header 值（否则返 `422`）。配置含 `{{trace_id}}` 占位符的 `https://` `trace_url_template` 后，Span 瀑布抽屉会显示一键跳转外部平台的按钮。

## 按组织隔离的内置 SQLite 存储 {#storage}

遥测数据不写入控制面主库 `berth.db`。每个产生 OTel 数据的组织会在面板数据目录下惰性创建物理隔离的双库：

```text
<DataDir>/otel/<org-slug>/
  traces.db     # trace_summaries、trace_spans、trace_usage、acked_batches、otel_meta
  metrics.db    # service_red_1m（7 天）、service_red_1h（最长 90 天）、metric_usage、acked_batches、otel_meta
  errors.db     # error_issues、error_issue_buckets_1m（7 天）、error_issue_buckets_1h（90 天）、error_usage、otel_meta
```

- **物理隔离与连接池**：`Org.Slug` 创建后不可变（`^[a-z0-9][a-z0-9-]{0,62}$`），打开每个库时校验 `otel_meta.org_id` 防止同名重建误读，删除组织时自动清理整个 `<DataDir>/otel/<org-slug>/` 目录。LRU 连接池最多同时保持 `32` 个活跃组织的句柄组，空闲 `5 分钟` 自动 checkpoint 并关闭。
- **90 天 / 100 MB 双触发 FIFO 清理**：每 `5 分钟`（以及单组织占用超过 `90%` 时异步触发）清理超过 `retention_days` 的记录（`1m` RED 桶与 `1m` 错误桶超过 `7 天`）；若 `traces.db + metrics.db + errors.db`（含 `-wal`）超过 `max_storage_mb_per_org`，按最早时间先淘汰旧 Trace 直到回落至 `85%` 水位线，同时为 `metrics.db` 保留最高 `20%` 的保护配额。清理后通过 `PRAGMA auto_vacuum = INCREMENTAL` 与 `PRAGMA wal_checkpoint(TRUNCATE)` 真正回收磁盘空间。单个高流量组织不会抢占其他组织的配额或锁。

## 轻量级错误追踪 {#errors}

直接复用 `berth-otel` 入站遥测链路，无需额外接入 Sentry 或单独 SDK：

- **自动异常提取与指纹聚类**：`berth-otel` 自动解析 OTLP `exception` Span 事件、异常 Span 状态与错误日志，覆盖 Go、Node.js/JS/TS 与 Python 堆栈（超过 `16 KiB` 的超长 Python traceback 亦会保留尾部真正异常帧），自动跳过框架与依赖帧（如 `node_modules`）定位业务代码 `culprit`，并将 UUID、数字、IP、时间戳等动态字面量归一化后生成确定性错误问题（`err_*`）。
- **问题分诊与回归重开**：错误问题存入按组织隔离的 `errors.db`，支持 `open` / `resolved` / `ignored` 状态流转、指派处理人、首现/末现部署版本追踪、14 天小时趋势图、脱敏堆栈查看以及一键跳转示例 Trace 瀑布。已解决的问题若再次出现会自动重新打开为回归；`owner`/`eng` 与 `qa` 均可更新状态和指派人，`owner`/`eng` 可删除问题。
- **分钟级尖峰告警**：`error_issue_buckets_1m` 按分钟记录发生频次，确保子小时窗口的 `error_spike` 告警准确识别突发异常峰值。

## 可编程钩子、告警与日志关联 {#hooks-alerts}

### 低频 `berth-moe`（`moejs`）钩子

启用 JavaScript 扩展插件（`berth-moe`）后，组织**所有者**可在服务 OTel 设置中绑定在项目**脚本**下创建的对应类型（`otel_sampling`、`otel_alert`、`otel_error_group`）`ScriptVersion` ID（`jsv_*`）。钩子无状态且同步执行，绝不进入逐 Span 热路径，超时或出错时自动回退默认行为：

| 钩子 | 触发时机 | 输入字段 | 输出（宿主边界夹紧） |
|---|---|---|---|
| `otel_sampling` | 控制面每 `60 s` 刷新（覆写有效期 `3 m`） | `service_id`、`environment_kind`、`recent_deployment_age_sec`、`rpm`、`error_rate`、`p95_ms`、`current_ratio` | `{traces_sampler_ratio?, slow_threshold_ms?, store_normal_ratio?}`（比例 `[0,1]`，`slow_threshold_ms` `[50,60000]`） |
| `otel_alert` | OTel 告警触发或恢复时 | `event`、`service`、`environment`、`operation`、`error_rate`、`p95_ms`、`rpm`、`sample_trace_id`、`sample_error_type`、`sample_error_message`、`default_title`、`default_message` | `{suppress?, severity?, title?, message?, tags?}` |
| `otel_error_group` | 遇到新错误模式时（LRU 缓存，≤ `10 次/分/服务`） | `service`、`operation`、`http_status`、`error_type`、`error_message_prefix` | `{fingerprint, label?}` |

### OTel 与错误追踪告警规则

内置五种服务级告警类型（默认关闭，可按组织、项目、服务或环境粒度配置）：

| 类型 | 通知事件 | 默认阈值 | 窗口 | 最小请求数 |
|---|---|---|---|---|
| `otel_error_rate` | `service.otel_error_rate` | `5%`（`0.1–100%`） | `300 s`（`60–3600 s`） | `20` |
| `otel_p95_latency` | `service.otel_p95_latency` | `1000 ms`（`50–60000 ms`） | `300 s`（`60–3600 s`） | `20` |
| `otel_dropped` | `service.otel_dropped` | `10` 条丢弃/限流（`1–1,000,000`） | `300 s`（`60–3600 s`） | — |
| `error_new` | `service.error_new` | 新出现或回归的错误问题 | `300 s`（`60–86400 s`） | — |
| `error_spike` | `service.error_spike` | `50` 次错误事件（`1–1,000,000`） | `300 s`（`60–3600 s`） | — |

### 日志与链路联动

Berth 的 OTLP 日志外发器会从 JSON（`trace_id`、`traceId`、`trace.id`）和 logfmt 日志行中提取 W3C `trace_id`（32 位十六进制）与 `span_id`（16 位十六进制）。在 Span 瀑布抽屉中点击**查看日志**，可直接跳转到该服务预填了 `trace_id` 过滤条件的运行日志检索页。

## `berth.json`、Compose 与可移植导出 {#berth-json}

代码仓库可在 `berth.json` 中声明服务 OTel 配置，Docker Compose 导入也支持在服务下使用 `x-berth-otel` 扩展字段（同样会随 [org export](/docs/commands/org-export) 与 [org import](/docs/commands/org-import) 保留）：

```json
{
  "otel": {
    "mode": "on",
    "service_name": "checkout",
    "protocol": "http/protobuf",
    "traces_sampler_ratio": 0.5,
    "slow_threshold_ms": 300,
    "store_normal_ratio": 0.2,
    "signals": ["traces", "metrics", "logs"],
    "include_previews": false,
    "edge_tracing": false
  }
}
```

出于安全边界考虑，`berth.json`（及 Compose `x-berth-otel`）拒绝包含 `sampling_script`、`alert_script` 或 `error_group_script`，必须由组织所有者在 Berth 服务设置中绑定项目 `ScriptVersion` ID（`jsv_*`）。

## CLI 与 MCP 命令 {#cli-mcp}

所有 OTel 查询与管理路由均支持 CLI 和 MCP（MCP 不会暴露外发目标 Header 密钥，`platform` 组命令仅在本地 `berth mcp --enable-high-risk` 下可用）：

```bash
# 开启平台插件（平台管理员）
berth platform otel-set --enabled=true --cpu-limit 1 --memory-limit-mb 128 --retention-days 90 --max-storage-mb-per-org 100

# 开启项目能力并调整服务 OTel 配置
berth capability set --project prj_example --capability otel --enabled=true
berth service update --service svc_example --otel-mode on --otel-slow-ms 300 --otel-edge-tracing=true

# 查询 RED 指标、链路、服务拓扑和生效的 OTEL_* 环境变量预览
berth otel overview --project prj_example
berth otel service-map --project prj_example --range 1h
berth otel red --service svc_example --range 1h
berth otel traces --service svc_example --status error --range 24h
berth otel trace --trace 0123456789abcdef0123456789abcdef
berth otel env-preview --service svc_example

# 查询与处理聚类后的错误问题
berth otel errors --service svc_example --status open
berth otel error --issue err_example
berth otel error-update --issue err_example --status resolved

# 管理组织 OTel 外发目标
berth otel-destinations list
berth otel-destinations test --destination otd_example
```

详见命令页：[platform otel](/docs/commands/platform-otel)、[otel overview](/docs/commands/otel-overview)、[otel service-map](/docs/commands/otel-service-map)、[otel red](/docs/commands/otel-red)、[otel traces](/docs/commands/otel-traces)、[otel trace](/docs/commands/otel-trace)、[otel errors](/docs/commands/otel-errors)、[otel error](/docs/commands/otel-error)、[otel error-update](/docs/commands/otel-error-update)、[otel env-preview](/docs/commands/otel-env-preview) 和 [otel-destinations list](/docs/commands/otel-destinations-list)。

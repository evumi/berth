---
nav: 系统架构
summary: Berth 分层系统全景图、核心设计取舍、三条端到端请求与数据链路、端口套接字矩阵及安全边界说明。
---

# 系统架构

大多数自托管 PaaS 要么退化成「SSH 拼 Docker Compose 命令」的薄壳，要么直接搬来整套 Kubernetes（etcd + CNI + CSI + Ingress Controller），还没跑业务先吃掉 4 GB 内存。Berth 走的是第三条路：**用极少的常驻进程换取多租户、跨节点、可热升级且默认内核沙箱隔离的生产级 PaaS**。

- **单一 Go 控制平面（`berth-panel`）**：内嵌预压缩 SPA、REST API、调度器、ACME 证书与告警引擎，稳态内存约 **40 MiB**，零 etcd / 零外部 MQ。
- **反连式节点代理（`berth-agent`）+ 常驻数据面（`berth-dataplane`）+ 按需构建助手（`berth-builder`）**：工作节点无需暴露管理端口，升级控制代理时业务长连接零中断，BuildKit / Railpack / Git 依赖拆入空闲自动退出的 `berth-builder`（非构建期零常驻内存）。
- **断网沙箱插件（`berth-waf` / `berth-moe` / `berth-otel`）**：按需签名分发，关进无网卡 Linux 沙箱，主进程零依赖、崩溃零波及。

## 系统全景架构 {#overview}

点击架构图右上角 **查看大图** 可全屏查看各层组件与协议细节。

```diagram:berth-architecture
展示层 : Web SPA (TanStack Start / React 19 / 实时日志·终端 / OTel 瀑布流) · CLI / Git (berth CLI / GitHub App / Compose / PR 预览) · MCP / API (MCP Server / OAuth 2.1 / REST /api/v1 / llms.txt)
接入层 : Traefik v3 (ACME TLS / SNI) · Berth Edge (X-Berth-Id / traceparent) · 安全策略 / WAF (berth-waf / Preview Gate) · 访问认证与鉴权 (Session / OAuth / RBAC) · 原子动态路由 (缓存 / RUM / 多节点均衡)
服务层 : [左翼: 可观测与安全 (berth-otel / berth-waf / Redactor / Audit & Alert)] | [中枢: 控制平面 berth-panel -> 节点执行与构建引擎 berth-agent+buildkitd+dataplane -> 平台基础能力 -> 数据访问与出站中继] | [右翼: 网格与插件托管 (Headscale / Registry:2 / pluginhost / cgroup v2 / Handoff)]
数据层 : berth.db (主状态库) · OTel 分库 (按组织遥测) · Valkey KV · S3 Storage · Registry:2 · 托管数据库 (PG/MySQL/Redis/Mongo) | 遥测采集 / 安全隔离 / 外发治理流水线
```

## 四个核心工程取舍 {#design-choices}

### 1. 单进程控制面 + SQLite WAL / PostgreSQL
分布式控制面通常需要维护 etcd 多数派，运维复杂且升级易裂脑。Berth 将 API、SPA、调度器与告警引擎收敛到单一 `berth-panel` 二进制，主库默认 SQLite WAL（可选 PostgreSQL）；单写者迁移时可选前置 `handoff-proxy` 本地排队请求。**结果**：单台 1C1G 机器即可运行完整控制面，扩展到数十台工作节点时架构无需改变。

### 2. Agent 主动反连 mTLS gRPC
控制面主动连工作节点需要在每台机器公网开放 SSH 或管理端口。Berth 让所有节点通过 Headscale WireGuard 网格（`100.64.0.0/10`）主动拨号 Panel `:7001` 建立双向 mTLS 长连接。**结果**：工作节点公网零管理端口；部署密钥仅经 mTLS 内存下发，绝不落宿主机明文文件。

### 3. `berth-agent` 与 `dataplane` 进程分离
如果由同一个进程承载控制与数据转发，升级或重启 Agent 会瞬间打断 VIP 流量、私有 DNS 与数据库外网 TLS 连接。Berth 将数据面拆成独立的 `berth-dataplane.service` 驻留宿主机网络命名空间，Agent 仅通过 `dataplane.sock` 增量下发规则。**结果**：重启、升级甚至 Agent 异常恢复期间，业务长连接与东西向流量零断流。

### 4. 内核级断网插件（`pluginhost`）
直接把 WAF、JS 运行时或 OTLP 解析库编进 `berth-agent` 会放大基础内存与安全攻击面。Berth 将 `berth-waf`、`berth-moe` 与 `berth-otel` 拆为独立签名二进制，以 `chroot` + `UID 65534` + `CLONE_NEWNET` + 独立 `cgroup v2` 启动，仅经继承的 Unix Socket FD 通信。**结果**：未启用时零内存占用；OOM 或恶意畸形报文最多触发插件隔离重启，绝不波及业务容器。

## 三条端到端核心链路 {#data-flows}

理解 Berth 最快的方式，是跟着真实流量走完三条关键路径：

### 链路 1：一次公网 HTTPS 请求如何抵达容器并完成追踪关联

1. **TLS 终结与路由分发（Traefik v3）**：入口节点的 Traefik 以 `network_mode: host` 监听 `80/443`，自动完成 ACME 证书续期与 Headscale DERP 的 SNI 透传；路由规则来自 `<DataDir>/traefik/dynamic/`（由 `berth-agent` 临时文件 + `rename` 原子写入）。
2. **边缘代理拦截与标识注入（Berth Edge）**：请求进入内建 Berth Edge 后依次执行：
   - 注入或校验 `X-Berth-Request-Id` 与 `X-Berth-Id`（格式 `<node-tag>::<deployment>::<rid>`，详见 [X-Berth 请求头](/docs/apps/headers)）；
   - 若服务开启 `edge_tracing`，同时生成/透传 W3C `traceparent`，并在响应头回传 `X-Berth-Trace-Id`，自动上报关联该 Request-ID 的边缘根 Span；
   - 按需执行响应缓存、零容器 `static` 静态站点 `.site` 包直出、Preview Gate 鉴权、WAF 规则评估（经 Unix Socket 交由断网 `berth-waf`）以及第一方 Browser RUM（`/_berth/otel/v1/traces`）。
3. **跨节点转发与沙箱执行（`dataplane` → gVisor）**：若目标容器位于另一台工作节点（或经入口节点转发公网 L4 TCP 流量），流量经 WireGuard 网格直达目标节点 `dataplane` VIP 并转入独立环境网桥（`berth-<envID>`），最终抵达运行在 **gVisor（`runsc`）** 中的业务容器。

### 链路 2：一次 Git Push / PR 预览如何安全构建并零停机切流

1. **Webhook 校验与安全闸门**：`berth-panel` 收到 GitHub / GitLab / Gitea Webhook 后校验签名；**Fork PR 永不自动触发构建或部署**，且预览环境默认绝不继承生产环境变量。
2. **按组织隔离的构建池（`buildkitd`）**：调度器为构建选择具备对应隔离能力的节点，并按环境分流到两个独立容器池：
   - 生产构建：`berth-buildkit-<orgid>`；
   - 预览构建：`berth-buildkit-<orgid>.preview`（独立网络与卷，PR 构建步骤无法读取或污染生产层缓存）。
   - 所有构建期密钥一律以 **BuildKit Secret Mount** 传入，绝不写入 `ARG` 或镜像层。
3. **网格私有镜像分发与原子切换**：镜像推送至控制节点仅监听网格 IP 的 `registry:2`（Panel CA TLS + htpasswd），目标节点拉取镜像并启动新实例；健康检查（HTTP / gRPC / Exec）通过后，`berth-agent` 原子更新 Traefik 动态路由，再按 `drain_seconds` 优雅排空旧实例。

### 链路 3：容器遥测与日志如何在零密钥泄漏前提下离开节点

1. **零配置网桥接入**：业务容器启动时由平台自动注入 `OTEL_EXPORTER_OTLP_*` 与单实例 HMAC 令牌（`Bearer botel_...`），遥测直接发往所在环境网桥网关的 `:7300/v1/otel`（HTTP）或 `:7303`（gRPC h2c）。
2. **双 Unix Socket 断网沙箱处理（`berth-otel`）**：`berth-agent` 完成鉴权、限流并附带平台可信 `X-Berth-*` 身份头后，经 `--listen-fd 3`（`otel.sock`）交入完全断网的 `berth-otel`：
   - 剥离客户端伪造的所有 `berth.*` 属性，强制写回平台校验身份；
   - 通过 `redact.Redactor` 扫描并替换所有私有变量（明文、base64、URL 编码与数值）；
   - 聚合成 1 分钟 40 桶 RED 直方图，并对错误与慢请求执行 100% 智能 Trace 留存。
3. **双路隔离出口**：
   - **内置存储路径**：紧凑 RED 桶、留存 Trace 与聚类后的错误问题经 mTLS gRPC 批量上送 `berth-panel`，按组织物理分库落盘至 `<DataDir>/otel/<org-slug>/{traces,metrics,errors}.db`（支持双触发 FIFO 回收与一键删除）；
   - **可选外发路径**：脱敏压缩后的 OTLP 字节经 `--egress-fd 4`（`otel-egress.sock`）回交 `berth-agent` 出站中继，由 Agent 在内存中补齐外部平台 API Key 并经 `PublicGuard` / `DialDeny` 校验后外发至 Axiom / Datadog / Grafana / Jaeger（详见 [OpenTelemetry（OTel）](/docs/platform/otel)）。

## 端口、套接字与存储拓扑 {#ports-storage}

| 通道 | 监听范围与鉴权 | 核心用途 |
|---|---|---|
| `:80` / `:443` | 公网 Host Network · ACME TLS / SNI | Traefik v3 业务入口、面板访问、Headscale DERP 透传 |
| `:7000` | 本机回环 / `handoff-proxy` · Session / OAuth | `berth-panel` REST API、MCP Server 与内嵌 SPA |
| `:7001` | WireGuard 网格 · 双向 mTLS（Panel CA） | Agent 控制长流、心跳状态、部署密钥与 OTel 批次上送 |
| `:8085` / UDP `3478` | 控制节点 / 节点网格 · WireGuard + API Key | Headscale + `tailscaled` 组成 `100.64.0.0/10` 加密网格 |
| `registry:2` | 仅控制节点网格 IP · CA TLS + htpasswd | 跨节点构建制品私有分发 |
| `:7300` | 环境网桥网关 · 单实例 HMAC | Config 配置中心、D2 代理、OTLP/HTTP（`/v1/otel`） |
| `:7301` / `:7302` | 环境网桥网关 · 环境凭据校验 | 项目级 Valkey KV / Queues / Alarms 区域就近代理 |
| `:7303` | 环境网桥网关 · 单实例 HMAC | OTLP/gRPC（h2c）接入（可按平台配置关闭） |
| Unix Socket FD | 宿主机文件权限 · 无网络命名空间 | `dataplane.sock` 增量下发、按需 `berth-builder` 通信及 `waf` / `moe` / `otel` 零耦合 IPC |
| SQLite / PG | 控制节点 `<DataDir>` · 仅 Panel 读写 | 主库 `berth.db` 与按组织物理分库的 `otel/<org>/*.db` |

## 多租户与安全边界矩阵 {#security}

Berth 将所有安全红线收敛为不可绕过的代码契约，而非运维文档里的口头约定：

| 威胁面 | 防护边界 | 代码级落地 |
|---|---|---|
| 跨租户越权 | 组织强隔离 | 所有租户查询经 `Store.Org(orgID)` 强制 `org_id = ?`；越权一律返回 `404`；OTel 按组织独立分库 |
| 容器逃逸 | 内核沙箱 | 节点具备 `runsc` 时默认启用 gVisor；硬性禁止宿主机挂载、引擎 Socket 与 `--privileged` |
| 命令注入 | 零 Shell 拼接 | 全库禁止 `sh -c`；容器走 moby API、构建走 BuildKit Client、Git 走 `go-git`，宿主机工具仅定长 `argv` |
| 密钥泄露 | 出节点前脱敏 | 列表只返 `last4`；构建走 BuildKit Secret Mount；日志与 OTel 离节点前经 `redact.Redactor` 全脱敏 |
| 预览投毒 | 构建与变量隔离 | Fork PR 永不自动部署；预览不继承生产变量；独立 `.preview` 构建池与组织派生 HMAC 缓存键 |
| 出站 SSRF | 目标 IP 校验 | 所有外发中继经 `PublicGuard` 与 `DialDeny` 拦截内网 IP；同组织服务目标走加密网格直连 |

## 容器引擎与延伸文档 {#next}

- **Docker 与 Rootful Podman 6.0+ 双引擎**：`internal/agent/engine` 将容器生命周期、防火墙链（Docker `DOCKER-USER` vs Podman `mangle/FORWARD`）、日志驱动与 `runsc` 注册统一抽象，调度与上层体验完全一致。详见 [Podman 引擎与节点存储](/docs/platform/podman)。
- **断网插件体系**：了解 `berth-waf`、`berth-moe` 与 `berth-otel` 的签名分发、资源配额与 cgroup 隔离，请阅读 [平台插件](/docs/platform/plugins)。
- **内置可观测性**：深入了解 RED 聚合、跨节点 Trace 瀑布、Request-ID 关联与外部 OTLP 转发，请阅读 [OpenTelemetry（OTel）](/docs/platform/otel)。

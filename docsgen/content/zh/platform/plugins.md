---
nav: 平台插件
summary: /o/$org/plugins 下的四个可选平台插件、共用 pluginhost 签名分发以及 Linux CLONE_NEWNET/chroot/cgroup v2 沙箱隔离
---
# 平台插件

平台管理员在 `/o/$org/plugins` 统一管理 Berth 的四个可选平台插件。所有插件默认关闭，未启用时不下载额外二进制、不运行后台进程，也不占用空闲内存。

## 四个平台插件 {#catalog}

| 插件 | 页面参数 | 载体 | 目标节点 | 用途 |
|---|---|---|---|---|
| **防火墙（WAF）** | `?plugin=waf` | `berth-waf`（Coraza v3.8.1 + OWASP CRS v4.25.0） | 入口节点 | HTTP 请求检测（Phase 1–2）、可选响应 Phase 3、速率限制、IP 规则、项目排除项与事件审计 |
| **JavaScript 扩展** | `?plugin=scripts` | `berth-moe`（MoeJS v0.1.0） | 入口节点 | 同步沙箱 JS 钩子（`request`、`deploy`、`webhook`、`notification` 及低频 OTel 钩子） |
| **地域路由（GeoIP）** | `?plugin=geo` | `geoplugin`（边缘进程内只读 mmap DB-IP 国家库） | 入口节点 | 国家码解析（`X-Berth-Client-Country`）与公网无状态 HTTP 服务的入口后地域优选 |
| **OpenTelemetry** | `?plugin=otel` | `berth-otel`（OTLP 引擎） | 工作与入口节点 | 网桥 OTLP 接入、脱敏、1 分钟 RED 直方图、智能 Trace 留存、按组织 SQLite 存储与可选外发 |

## 签名分发与共用沙箱底座（`pluginhost`） {#isolation}

三个独立可执行插件（`berth-waf`、`berth-moe`、`berth-otel`）作为单独的官方 Linux `amd64` / `arm64` 发布产物分发，其底层引擎不链接进 `berth-panel` 或 `berth-agent`。控制面与节点侧共用的插件基础设施（`internal/panel/pluginhost`、`internal/agent/pluginhost`）提供一致的供应链校验与运行时边界：

1. **签名校验与控制面缓存**：启用插件后，`berth-panel` 拉取对应发布版本的 `SHA256SUMS` 与 `SHA256SUMS.minisig`，使用内置发布公钥校验 minisign 签名并核对 SHA-256（最大 `64 MiB`），缓存至 `<DataDir>/plugins/<name>/<version>/berth-<name>-linux-<arch>`，并通过 `/downloads/plugins/<version>/berth-waf-linux-<arch>`（`berth-waf`）或 `/downloads/<name>/<version>/<binary>`（`berth-moe`、`berth-otel`）配合 `Cache-Control: public, max-age=31536000, immutable` 分发给节点。
2. **节点校验与零空闲开销**：root Linux agent 校验插件版本与自身一致，禁用重定向与 Cookie 下载并原子校验 SHA-256，以 `0555` 权限落盘。禁用态守护循环完全休眠，无空闲定时器。
3. **Linux 进程沙箱**：每个可执行插件以非特权身份（UID/GID `65534`，清空附加组）运行在最小 `chroot` 中，具备：
   - `CLONE_NEWNET | CLONE_NEWPID | CLONE_NEWIPC | CLONE_NEWNS`（零网络接口，独立 PID/IPC/挂载命名空间）
   - `Pdeathsig: SIGKILL`（agent 退出时子进程立即退出）
   - `cgroup v2` 隔离 `/sys/fs/cgroup/berth-<name>`（`pids.max = 64`、按配置 MiB 写入 `memory.max`），并结合 `GOMAXPROCS`、`GOMEMLIMIT` 与 RSS 巡检
   - 经 `--listen-fd 3` 继承的 `0600` 私有 Unix 域套接字（`berth-otel` 还通过 `--egress-fd 4` 继承一条连向 `berth-agent` 出站中继的预连接套接字，外部凭据永不进入沙箱）

## 防火墙：Coraza WAF（`berth-waf`） {#waf}

- 在入口节点运行 Coraza + OWASP CRS；边缘代理通过私有 Unix 套接字发送请求 Phase 1–2（及可选响应状态/头 Phase 3）进行检测，再把缓冲的请求体（默认前缀 `128 KiB`）完整回放给上游应用。
- 默认访客 IP 策略自动兼容直连与经过校验的 Cloudflare 流量；使用其他反代时可单独配置可信头与 CIDR。
- 每个项目可独立控制生产与 Preview 策略（开关、`log`/`block` 模式、严格度、`fail_mode`、`response_headers` 与 CRS 规则排除）。
- CLI：[platform waf](/docs/commands/platform-waf)、[platform waf-set](/docs/commands/platform-waf-set)、[platform waf-reinstall](/docs/commands/platform-waf-reinstall)、[waf get](/docs/commands/waf-get)、[waf set](/docs/commands/waf-set)、[waf events](/docs/commands/waf-events)。

## JavaScript 扩展：MoeJS（`berth-moe`） {#moe}

- 执行不可变版本化的 JS 脚本，导出 `default function(input)`，不提供任何宿主 I/O、网络、定时器、`eval` 或 `Function` 构造器。源码上限 `64 KiB`、输入 `128 KiB`、输出 `32 KiB`、VM 内存约 `16 MiB`、超时 `250 ms`（边缘请求规则 `50 ms`）。
- 支持五类钩子：
  - **请求规则**（`request`，项目级）：在预览门禁与 WAF 之后运行，可执行 `allow`、`log`、`block`（403）、根相对路径 `redirect` 或纯文本 4xx/5xx `respond`。
  - **部署准入**（`deploy`，项目级）：在镜像解析和构建前判定是否放行部署。
  - **入站 Webhook 转换**（`webhook`，项目级）：将签名的 `POST /script-webhooks/{org}/{webhook}` 请求转换为 `{event: "deploy", ref, commit}` 或 `{event: "ignore"}`。
  - **通知模板**（`notification`，组织级）：自定义各通知渠道的纯文本标题与正文，失败时自动回退内置文案。
  - **低频 OTel 钩子**（`otel_sampling`、`otel_alert`、`otel_error_group`，服务级）：动态采样覆写、告警富化/抑制与自定义错误分组，绝不进入逐 Span 热路径。
- CLI：[platform moe](/docs/commands/platform-moe)、[platform moe-set](/docs/commands/platform-moe-set)、[script list](/docs/commands/script-list)、[script create](/docs/commands/script-create)、[script bind](/docs/commands/script-bind)、[script test](/docs/commands/script-test)。

## 地域路由：GeoIP（`geoplugin`） {#geo}

- 与三个独立二进制插件不同，`geoplugin` 是入口边缘进程内的数据模块，无额外进程与 IPC 开销。
- 节点下载月度 `dbip-country-lite-YYYY-MM.mmdb.gz`（按发布内置校验和核验基线，每 `24 h` 检查更新），并通过一份共享只读 mmap 供所有开启地域路由的服务查询。
- 在非 Cloudflare 校验请求时填充 `X-Berth-Client-Country`，并在请求到达入口后优先选择配置地域内的健康副本。
- CLI：[platform geo](/docs/commands/platform-geo)、[platform geo-set](/docs/commands/platform-geo-set)、[service geo](/docs/commands/service-geo)、[service geo-set](/docs/commands/service-geo-set)。

## OpenTelemetry（`berth-otel`） {#otel}

- 在工作与入口节点上以双 Unix 套接字（`--listen-fd 3` + `--egress-fd 4`）运行，负责网桥 OTLP 接入、敏感值脱敏、1 分钟 RED 直方图聚合、错/慢/采样 Trace 留存与可选 OTLP 外发。
- 完整架构、四层界面配置、按组织 SQLite 存储与 SDK 接入见 [OpenTelemetry（OTel）指南](/docs/platform/otel)。
- CLI：[platform otel](/docs/commands/platform-otel)、[platform otel-set](/docs/commands/platform-otel-set)。

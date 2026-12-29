<p align="center"><img src="docs/assets/logo.svg" alt="Berth Logo" width="80" height="80"></p>

# Berth

[English](README.md) | **简体中文**

轻量的自托管 PaaS：把 GitHub、GitLab、Gitea 仓库、Docker 镜像、Compose 应用、Worker 和 gVisor 沙箱部署到自己的 Linux 服务器，统一管理发布、域名、HTTPS、PR Preview、数据库、OpenTelemetry 和多节点。

<p align="center"><img src="docs/assets/social-preview.png" alt="Berth — 面向应用与 AI Agent 的自托管 PaaS" width="100%"></p>

**第一次部署请从 [完整部署指南](docs/DEPLOYMENT.zh-CN.md) 开始。** 文档包含单机安装、泛域名 Preview、节点公网域名、agent 连接域名、多节点组网、CLI 操作、验收和排错；也可以直接交给 AI 按步骤执行。以下功能描述对应当前源码，安装某个已发布版本时以该版本的功能和 `--help` 为准。

## 架构

- **`berth-panel`**：Go 控制面，内嵌 TanStack Start 界面，使用 SQLite；负责 API、调度、证书、部署编排和节点连接。
- **`berth-agent`**：每个节点一个，使用 mTLS 连接控制面，驱动本机容器引擎（默认 Docker，工作与入口节点可选 rootful Podman 6.0+）、健康检查、日志和资源采集，并在构建时按需拉起 **`berth-builder`** 执行 BuildKit/Railpack/Git 构建，空闲节点零构建栈常驻内存。
- **Traefik**：HTTP 入口；agent 下发路由，控制面通过 lego 管理 HTTPS 证书。
- **Headscale + Tailscale**：可选的跨节点私网。安装器不会自动部署 Headscale；单机不需要它，多节点也可使用已连通的私有 LAN。
- **`berth` CLI**：独立客户端，通过浏览器 PKCE 或设备码授权连接面板，支持 JSON 输出，方便终端操作和 AI 自动化。
- **可选插件（`/o/$org/plugins`）**：`berth-waf`（Coraza/CRS 防火墙）、`berth-moe`（隔离 MoeJS JavaScript 扩展）、`geoplugin`（DB-IP 地域路由）与 `berth-otel`（隔离 OpenTelemetry 采集聚合插件）。独立可执行插件以签名发布包分发，通过 `CLONE_NEWNET`、`chroot` 与 cgroup v2 隔离（`pluginhost`），默认关闭；`berth-waf` 同时随发布包附带在 `plugins/` 目录并优先就地分发，缺失时再回退到签名下载；业务容器无需逐个安装插件。

运行内存取决于服务数、构建并发、平台能力和可选组件，不能把控制面进程的内存当成整台节点的容量预算。

## 主要能力

| 能力 | 当前行为 |
|---|---|
| 应用部署 | GitHub、GitLab、Gitea、Docker 镜像、Compose、内置及远程模板；支持 `http`、`grpc`、`background` 与零容器边缘 `static` 静态站点（`.site` 包、`_redirects`/`_headers`、`clean_urls`、`spa_fallback`、秒级回滚）；有 Dockerfile 用 Dockerfile，否则由 Railpack 构建 |
| 发布与扩缩 | 蓝绿、滚动、金丝雀；原地扩缩与 CPU/内存/QPS/P95 延迟/并发请求自动伸缩；生产冻结窗口、角色集发布审批（`owner`/`eng`/`qa`）与 ChatOps 交互审批卡片、测试通过后从 CI 部署：GitHub Action [`berth-deploy`](https://github.com/evumi/berth-deploy)（静态文件、按 digest 的镜像或源码，免存令牌），或用 `berth ci setup` 接入 GitHub、GitLab、Gitea；CI 机器令牌（`bmt_`）与部署钩子（`bdh_`）；服务暂停与恢复。有状态服务默认先停后起 |
| PR / 手动 Preview | 独立环境与域名、环境变量隔离、访问保护、分享链接；fork PR 需成员批准，默认不继承生产变量 |
| Preview 回收 | 默认 24 小时无成功访问后回收容器和环境临时数据、保留配置；项目共享 Preview 能力数据独立保留，不能用 Preview 保存唯一数据副本 |
| HTTPS、DNS 与公网端口 | 平台生成域名与组织自定义域名分开管理；Cloudflare、阿里云 DNS、腾讯云 DNSPod、百度智能云 DNS、AWS Route 53、DigitalOcean、Hetzner；通配符、自动 DNS 记录、自动续期、证书复用、全局记录与服务商迁移；支持公网 TCP/UDP 端口暴露（直连与跨节点 L4 TCP 转发） |
| 数据库与备份 | Postgres、MySQL、Redis、MongoDB、libSQL；服务关联与凭据注入、工作台、转储导入、定时备份、数据库/PITR/业务卷口令信封加密（`BERTHBK1`）、一键恢复与受审下载、副本高可用；外部访问与 TLS 取决于引擎能力。复制型数据库有首选主节点地域、从就近副本读取的读地址（`POSTGRES_READ_URL`、`MYSQL_READ_URL`、`REDIS_READ_URL`）和可选的多入口外部访问；所有引擎都支持节点下线和地域迁移，单副本数据库通过复制迁移；Redis、libSQL、MongoDB 自己故障转移，PostgreSQL 和 MySQL 需要所有者强制提升，回来的旧主节点会被隔离。见[灾备与恢复](docs/RECOVERY.md) |
| Worker | 浏览器编辑 TS / 全栈项目、npm 依赖、文件路由、调试、Preview、同一镜像晋升；可接 SQLite/libSQL 文档数据库 |
| 项目能力 | Config、KV、Cron、Queues（含延迟消息）、Alarms、S3 对象存储、D2、统计分析与 OpenTelemetry（`otel`）；按项目启用，生产与共享 Preview 作用域隔离。KV 和队列可以按地域各跑一个单元。对象存储基于 VaultS3，可以是单节点、带热备和读热备，或 3 / 5 成员的集群（从单节点迁入，保留 7 天归档并可回滚）；公开桶可以在自己的域名上经入口 Edge 缓存提供。提供 JS / Go SDK 和 Cloudflare Queues REST 兼容接口。见[平台服务](docs/PLATFORM-SERVICES.md) |
| 监控、OTel 与错误追踪 | 实时与构建日志、CPU/内存/网络；有对外 HTTP 入口的服务在监控 Tab 显示 QPS、请求数、5xx 比例和状态码分布（历史保留 7 天）；告警、告警静默、拨测与公开状态页，以及可选 `berth-otel`（按组织隔离的 90 天/100 MB RED/Trace/服务拓扑/轻量级错误追踪看板，支持堆栈指纹聚类、分诊与 `error_new`/`error_spike` 告警、浏览器 RUM、可选 OTLP 外发与一键 `otel-lgtm`、`jaeger`、`victoriatraces` 模板） |
| 多节点 | 默认 Docker，工作与入口节点可选 rootful Podman 6.0+；入口、运行、构建角色；调度、资源视图、部署地域、排空、卷迁移与下线迁移；跨节点构建分发可启用私有 registry |
| 云算力与 GitHub Runner | 可插拔多云 VM 生命周期管理（内置 GCP、Vultr、AWS EC2、Hetzner Cloud、Oracle Cloud OCI），支持零明文密钥引导、`min_instances` 暖池、构建机（带 BuildKit 远程层缓存）与无状态 Worker 自动扩容、按秒/按小时计费对齐回收、孤儿机巡检、告警通知与全局熔断开关；以及成本优先的 GitHub Actions 自托管 Runner（免费静态 gVisor 沙箱、专用 CI 静态机、整点热复用 `same_org_hourly`、独立完整 Docker VM、持久化 LRU Actions 缓存代理与 `berth cloud`/`berth runner` CLI）。见[云算力与 Runner 接入指南](docs/CLOUD-COMPUTE-SETUP.md) |
| 安全、RBAC 与插件 | 组织与项目级权限隔离（`owner`/`eng`/`qa`/`viewer` 能力级 RBAC）、组织/环境变量默认隐藏、日志脱敏、gVisor（`runsc`）、审计、两步验证登录（TOTP，带恢复码，管理员可重置）、可选 WAF（`berth-waf`，含自定义规则、预设、限流和平台日志页）、MoeJS JavaScript 扩展（`berth-moe`，支持请求规则 / 部署策略 / 通知模板 / 入站 Webhook）、地域路由（`geoplugin`）与 `berth-otel` |
| 运维与恢复 | 通知（10 种渠道：Webhook、Slack、Telegram、Honk、Discord、飞书、钉钉、企微、PagerDuty、邮件 Resend/SMTP 面板配置）、配额、节点存储分布与安全清理、组织可移植导出/导入、R2 签名更新、控制面加密灾备、恢复验证、计划内迁移 |

[可选地域路由](docs/GEO-ROUTING.zh-CN.md)，另有可选的城市级客户端位置请求头（默认关闭；国家请求头不依赖它）

HTTP 统计只计算入口观测到的完成请求，不是调用链追踪或完整访问日志；数据库即使开放了外部 TCP 端口，也不会显示 HTTP QPS 和状态码。服务端指标首次采样、重启和采集缺口不会伪造为流量。详见 [API：Logs and metrics](docs/API.md#logs-and-metrics)。

## 安装入口

目标服务器：Linux amd64 / arm64、systemd、Docker Engine。先规划面板域名、生成域名的基础域名以及入口 IP，避免部署应用后再改域名层级。

从公开 [稳定版本索引](https://releases.evumi.dev/berth/latest.json) 读取 `tag_name`，将下面的 `vX.Y.Z` 替换为实际版本。发布下载不需要 GitHub Token；GitHub 仓库授权是另一回事。

```sh
curl -fSLo install.sh https://releases.evumi.dev/berth/vX.Y.Z/install.sh
sudo sh install.sh --version vX.Y.Z \
  --domain berth.example.com \
  --base-domain preview.example.com \
  --public-ip 203.0.113.10 \
  --acme-email ops@example.com \
  --http 127.0.0.1:7000
```

以上域名和 IP 都是示例；安装前须替换并完成 DNS。初始化可用 SSH 隧道访问本机 7000。已安装 `minisign` 的服务器可加 `--require-signature`，缺少 Docker 时可加 `--install-docker`。详见 [部署指南：安装控制节点](docs/DEPLOYMENT.zh-CN.md#3-安装控制节点)。

生成域名形如 `web-production.team1.preview.example.com`、`web-pr-42.team1.preview.example.com`。它们都需要 `*.team1.preview.example.com` 的证书；仅有 `*.preview.example.com` 证书不够。DNS 记录与证书要分别配置，完整步骤见 [泛域名 Preview](docs/DEPLOYMENT.zh-CN.md#5-配置泛域名-preview)。

其他节点使用面板「节点 → 添加节点」生成的命令，不要在每台机器上运行控制节点安装器。节点“公网地址”、gRPC“面板地址”和应用域名用途不同，见 [节点域名与加入流程](docs/DEPLOYMENT.zh-CN.md#7-节点域名与加入流程)。

卸载见 [卸载 Berth](docs/UNINSTALL.zh-CN.md)：先在面板中移除节点，再在每台机器上运行 [scripts/uninstall.sh](scripts/uninstall.sh)（不加 `--yes` 时只演练；默认 `--keep-data`，`--purge` 删除数据），最后卸载控制节点。

### CLI

```sh
brew install evumi/berth/cli
berth login --panel https://berth.example.com
berth help
```

无浏览器的终端使用 `berth login --panel https://berth.example.com --device`。Linux / Windows 也可安装发布目录中的对应二进制；Homebrew 安装的 CLI 用 `brew upgrade evumi/berth/cli` 升级。命令、权限、变量文件和自动化用法见 [CLI 文档](cli/README.md)。

### AI agent（MCP）

Claude Code、Codex、Cursor 等 MCP 客户端可以直接操作 Berth。远程：把 agent 指向 `https://berth.example.com/mcp`（`claude mcp add --transport http berth https://berth.example.com/mcp`），它会在浏览器里请你授权，得到只能用于 `/mcp` 的授权，并出现在「账号 → 已授权的客户端」中。本地：`claude mcp add berth -- berth mcp` 沿用 CLI 的登录。「账号」页面提供各工具可复制的配置。每次调用都经过与 CLI 相同的权限检查；查看密钥明文、读取数据库数据等命令默认隐藏，需要时再开启。详见 [MCP](cli/README.md#mcp)。

## 平台变量

`BERTH_ENV`、`BERTH_DEPLOYMENT_ID`、`BERTH_GIT_COMMIT_SHA`、`BERTH_PROJECT_PRODUCTION_URL` 等非敏感元数据自动提供给构建和运行环境，完整列表与用法见[部署平台变量](docs/DEPLOYMENT-VARIABLES.zh-CN.md)。

Config、KV、Cron、Queues、Alarms 和对象存储的绑定变量在服务容器及一次性任务启动时注入，不自动传入构建。`BERTH_CONFIG_TOKEN`、`BERTH_KV_URL`、`BERTH_SIGNING_SECRET`、平台生成的 `CRON_SECRET` 和 `BERTH_S3_*` 凭据不能下发给浏览器；普通变量的“查看”接口也不会返回这些平台凭据。

`@evumi/berth-config`、`@evumi/berth` 用于服务端代码。浏览器通过应用后端访问所需数据。不要把凭据复制到 `NEXT_PUBLIC_*`、`VITE_*`、构建器的 `define`、HTML 或客户端 props。BuildKit secret 控制传输方式，不能阻止应用主动把秘密写进产物。

## 本地开发

需要 Docker；`go.mod` 固定 Go 工具链，使用 `GOTOOLCHAIN=auto`。前端使用 pnpm。以下是 POSIX shell 命令；使用 fish 时可进入 `sh` 执行。

```sh
make web
make build
make dev-up
./bin/berth-panel --data-dir .berth/panel --http 127.0.0.1:7000 --grpc 127.0.0.1:7001 --no-acme
```

另一终端注册并运行本机 agent：

```sh
set -a
. .berth/panel/bootstrap-join.env
set +a
./bin/berth-agent enroll --panel 127.0.0.1:7001 --ca-sha256 "$BERTH_CA_SHA256" --data-dir .berth/agent
unset BERTH_JOIN_TOKEN
./bin/berth-agent run --panel 127.0.0.1:7001 --data-dir .berth/agent \
  --traefik-api http://127.0.0.1:18082 --traefik-metrics http://127.0.0.1:18083/metrics
```

打开 `http://127.0.0.1:7000` 初始化。开发 Traefik 使用 18080 / 18443；使用实际服务域名验收：

```sh
curl -k --resolve '<服务实际域名>:18443:127.0.0.1' 'https://<服务实际域名>:18443/'
```

`-k` 仅用于这里的 `--no-acme` 本地环境。前端单独开发：`cd web && pnpm dev`；无后端界面预览用 `pnpm dev:mock`。

```sh
make test
make test-docker
cd web
pnpm typecheck
pnpm build
pnpm screenshots
pnpm e2e:real
```

## 发布、升级和恢复

- `v*` 标签触发发布流程：构建前端、Go 二进制和 SDK，发布签名产物到公开 R2；全部产物验证后才更新版本索引。详见 [R2 发布与 Homebrew](docs/R2-RELEASES.md) 和 [release.yml](.github/workflows/release.yml)。
- 面板“更新”页从 R2 检查版本。面板升级后按批次更新 agent；开启可选组件的节点也应检查对应版本及运行状态。发布文件无需 GitHub Token，GitHub App / 私有镜像凭据不用于升级。
- 安装器重跑会保留数据和设置；持久自定义参数放在 `/etc/berth/panel.env`、`agent.env` 的 `BERTH_*_EXTRA_ARGS`，不要只改安装器生成的基础参数行。
- 升级前准备可验证的备份。控制面 SQLite、主密钥、CA 与应用数据卷是不同备份对象；控制面备份不等于数据库或业务卷备份。见 [恢复指南](docs/RECOVERY.md) 与 [计划迁移](docs/HANDOFF.md)。

## 文档导航

| 文档 | 用途 |
|---|---|
| [DEPLOYMENT](docs/DEPLOYMENT.zh-CN.md) | 面向人和 AI 的部署操作手册：域名、DNS、证书、节点、验证、排错 |
| [PROJECT-HTTPS](docs/PROJECT-HTTPS.md) | 平台 / 组织 DNS Provider、共享、通配符与自动续期 |
| [DNS-PROVIDERS-AND-DB-TLS](docs/DNS-PROVIDERS-AND-DB-TLS.md) | 数据库外部访问的平台证书与 DNS |
| [ARCHITECTURE](docs/ARCHITECTURE.md)、[API](docs/API.md) | 当前架构与接口契约 |
| [WORKERS](docs/WORKERS.md)、[静态站点与 Artifact](docs/STATIC-SITES.zh-CN.md)、[PLATFORM-SERVICES](docs/PLATFORM-SERVICES.md) | Worker、零容器静态站点与 AI 一键发布 Artifact、项目平台能力 |
| [WAF](docs/WAF.md)、[OTEL](docs/OTEL.md)、[ACTIONS_BUILDS](docs/ACTIONS_BUILDS.md) | 可选 WAF、服务 OpenTelemetry（`berth-otel`）、GitHub Actions 构建 |
| [RECOVERY](docs/RECOVERY.md)、[HANDOFF](docs/HANDOFF.md) | 灾备、恢复、数据库节点丢失和控制面迁移 |
| [UNINSTALL](docs/UNINSTALL.zh-CN.md) | 移除节点与控制节点、保留数据与完全清除、残留检查 |
| [性能与 QPS 压测](docs/BENCHMARK.zh-CN.md) / [English](docs/BENCHMARK.md) | 2 核 4G 真机实测 QPS：纯 HTTP、PostgreSQL、Redis、内置 KV、Edge 缓存、WAF 与 OTEL 性能账单 |
| [实机测试报告](docs/REAL-HOST-TEST-2026-11.zh-CN.md) | v0.2.0 和 v0.2.1 之前的 Docker + Podman 多节点实机测试：结果、发现的缺陷、已知限制 |
| [AGENTS](AGENTS.md)、[CONTRIBUTING](CONTRIBUTING.md) | 仓库工程规则与贡献指南 |
| [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES.md) | 第三方开源归属声明、内置字体协议（SIL OFL 1.1）及运行时镜像协议说明 |

## 目录

```text
cmd/berth-panel, cmd/berth-agent, cmd/berth-builder  控制面、节点代理与按需构建助手入口
cmd/berth-waf, cmd/berth-moe, cmd/berth-otel  可选 WAF、JavaScript 与 OTel 插件
cli/                             独立终端客户端
internal/core                    共享类型
internal/panel                   API、存储、部署、路由、证书、调度与平台能力
internal/agent                   容器、构建、网络、日志与运行时
proto/agent/v1                   面板与 agent 的 gRPC 契约
web/                             管理界面
sdk/                             应用 SDK
scripts/                         安装与发布工具
docs/                            架构、部署与运维文档
```

## 运行边界

- 多入口 DNS 不自带健康检查；移除失效入口 IP 需要 DNS 或外部负载均衡。只有一个可写控制面，备用面板地址不会自动复制 SQLite。
- 有状态服务不能靠删节点自动恢复数据；排空、下线迁移、移除节点的效果不同，先检查数据迁移和恢复方案。
- gVisor 不可用时回退 runc，节点页会提示；它不代表整台主机已实现硬件级隔离。
- 在 `--buildkit-mode=auto` 下，若宿主机无法启动 rootless BuildKit（例如 Ubuntu 24.04 默认开启 `apparmor_restrict_unprivileged_userns=1`），Agent 会告警并回退至带更高构建能力的 standard 模式；多租户构建节点建议显式传 `--buildkit-mode=rootless`（fail-closed）。
- 多节点 VaultS3 Raft 对象存储集群为实验性能力（上游 VaultS3 5.0.16 仍标为 beta，且 VaultS3 本身为 AGPL-3.0），详见 [docs/PLATFORM-SERVICES.md](docs/PLATFORM-SERVICES.md)。
- PostgreSQL 控制面存储（`--database-url`）为可选单控制面后端，不支持内置面板自升级和 SQLite 控制面灾备归档，详见 [docs/POSTGRES.md](docs/POSTGRES.md)。
- Preview 回收不是备份，数据库备份只有在目标存储、计划和实际恢复均验证后才算可用。
- 完整生产验收必须在目标服务器、真实 DNS/ACME、真实 GitHub App 和跨节点网络上进行；单元测试或 mock 面板不代替部署验证。

## 安全

如发现安全漏洞，请勿直接提交公开 Issue，请按 [SECURITY.md](SECURITY.md) 中的私密渠道报告。

## 许可证

Berth 主仓库采用 [Apache License 2.0](LICENSE) 开源许可（详见 [NOTICE](NOTICE) 与 [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md)）；`sdk/` 下的客户端 SDK 采用 MIT 许可（详见各 SDK 目录下的 `LICENSE` 文件）。

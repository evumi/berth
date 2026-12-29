---
nav: 服务、Git 与运维能力
summary: 服务类型（http、grpc、background、static）、公网 TCP/UDP 端口、GitLab/Gitea、自动伸缩、Eng/QA 权限隔离、发布管控、CI 令牌与部署钩子、备份加密恢复与状态页
---
# 服务、Git 与运维能力

本页汇总控制台、CLI 和 MCP 中常用的应用生命周期与运维能力，与[第一次部署](/docs/cli/first-deploy)、[X-Berth 请求头](/docs/apps/headers)、[OpenTelemetry](/docs/platform/otel) 和[通知渠道](/docs/platform/notifications)配合阅读。

## 服务类型 {#kinds}

每个非数据库、非 Worker 服务都有一个 `kind`（默认为 `http`）。修改 `kind` 或 `health.command` 在下一次部署时生效，发布切换期间不会用错误协议探测旧实例：

| 类型 | 流量与域名 | 健康检查 | 说明 |
|---|---|---|---|
| `http` | 经 Berth 边缘与 Traefik 的公网或内网 HTTP/1.1 | HTTP `health.path` 或 TCP 建连 | 支持边缘缓存、工具栏、WAF、地域路由和统计 |
| `grpc` | 公网 TLS HTTP/2（Traefik `websecure`）→ 容器 `h2c://`；必须配置端口 | `grpc.health.v1.Health/Check`（可选 `health.grpc_service`） | 绕过 HTTP 边缘代理；开启登录保护、拦截模式 WAF 或脚本的域名返回 `EDGE_UNAVAILABLE` |
| `background` | 私有消费者/后台任务；`port` 必须为 `0`、`public` 为 false、无域名 | 可选 exec 形式 `health.command`（`["CMD", ...]`，不经 shell） | 忽略镜像自带 `HEALTHCHECK`；异常退出按重启策略拉起 |
| `static` | 零容器边缘托管（`instances: 0`、`port: 0`），各入口节点直接从不可变 `.site` 包提供静态资源 | 无需探测（即时生效） | 支持 `_redirects`、`_headers`（服务 Header 覆写优先级高于仓库 `_headers`）、`clean_urls`、`spa_fallback`、预压缩 Brotli/gzip、WAF 响应头检测、归档直传与秒级回滚 |

可通过 [berth service create](/docs/commands/service-create) 或 [berth service update](/docs/commands/service-update) 配置。静态站点存储默认沿用平台配置（`panel_local`、S3 或 Berth 对象存储），亦可在组织级覆盖；完整发布方式、MCP 一键发布、同源代理与 `/_berth/state` 轻量状态见[静态站点与 Artifact 发布](/docs/apps/static-sites)。

## 公网 TCP/UDP 端口暴露 {#public-ports}

非静态、非数据库的普通服务可通过两种模式对外暴露原始 TCP 或 UDP 端口（默认可分配区间 `20000–29999`，平台管理员可通过 [platform public-ports-set](/docs/commands/platform-public-ports-set) 追加自定义允许端口及默认 UDP 限速）：

- **直连模式（`mode: "direct"`）**：在服务所在工作节点绑定宿主机端口，并通过宿主机防火墙链强制执行 `allow_cidrs` 白名单与可选单 IP UDP 限速。
- **L4 转发模式（`mode: "forwarded"`）**：在指定入口或监听节点（`listener_node_id`）拉起 L4 TCP 转发器，经加密节点网格转发至工作节点容器，支持可选 `PROXY` 协议与来源 CIDR 过滤。
- **命令与配额**：通过 [service public-ports](/docs/commands/service-public-ports) 与 [service public-ports-set](/docs/commands/service-public-ports-set) 管理，受组织 `max_public_ports` 配额约束。

## Git 平台：GitHub、GitLab 与 Gitea {#git}

除 GitHub App 外，组织还可以用访问令牌连接自托管或云端 **GitLab** 与 **Gitea** 实例：

- **推送部署与 MR/PR 预览**：关联仓库自动创建 Webhook，支持推送自动部署、合并请求/拉取请求预览环境、提交状态回写与预览地址评论。
- **安全边界**：Fork PR 永不自动部署，必须由成员批准；预览环境默认不继承生产变量。访问令牌加密存储（仅展示 `last4`）。
- **相关命令**：[git connect](/docs/commands/git-connect)、[git connections](/docs/commands/git-connections)、[git repos](/docs/commands/git-repos)、[git rotate](/docs/commands/git-rotate) 和 [git disconnect](/docs/commands/git-disconnect)。

## 角色隔离、自动伸缩与生产发布管控 {#releases}

- **能力级 RBAC 与项目隔离**：组织角色分为 `owner`、`eng`（旧 `member` 等效于 `eng`）、`qa` 与 `viewer`，并支持 `access_scope`（`all_projects` 全部项目或 `selected_projects` 仅授权项目）。受项目隔离的成员与机器令牌仅可见已授权项目（未授权项目返回 `404`，组织级管理路由返回 `403`）。服务/域名/端口/存储/备份等架构变更需 `owner`/`admin`/`eng`，`qa` 可执行部署、在策略允许时审批/驳回发布、管理变量、处理错误追踪与告警静默/拨测。详见 [project members](/docs/commands/project-members) 与 [project member-set](/docs/commands/project-member-set)。
- **原地扩缩与自动伸缩**：无状态服务支持无需重新构建的原地扩缩，或在生产环境配置 `autoscale`（`min`、`max`，以及 `cpu_percent`、`memory_percent`、`qps_per_replica`、`p95_latency_ms`、`in_flight_per_replica` 的任意组合）。组织配额按 `max` 计入；触发配额/容量阻塞或触顶时由 `autoscale_blocked` / `autoscale_at_max` 告警提示。通过 [service scale-events](/docs/commands/service-scale-events) 查看扩缩记录。
- **生产发布管控与 ChatOps 审批**：组织所有者（及项目级 `admin`）可配置显式 `deployer_roles` / `approver_roles` 角色集合（`owner`、`eng`、`qa`）、所需审批数 `required_approvals`（`0–3`）、禁止自审 `forbid_self_approval`、回滚审批 `rollback_needs_approval`、审批超时 `approval_timeout_hours`（`1–168`），以及带时区的一次性（`once`）或每周（`weekly`）冻结窗口。回滚不受冻结窗口阻塞，自动伸缩也不受冻结或待审发布阻塞；在账号页绑定 Telegram / Slack / 飞书 / Discord 聊天身份后，审批人可直接点击通知卡片按钮完成审批或驳回。详见 [org release-policy](/docs/commands/org-release-policy) 和 [org approvals](/docs/commands/org-approvals)。
- **暂停与恢复**：[service pause](/docs/commands/service-pause) 会取消排队和运行中的部署并停止该服务在所有环境中的容器，同时完整保留配置、变量、域名、数据卷和历史（公网域名返回 `503 SERVICE_PAUSED`，新部署返回 `409 service_paused`）。[service resume](/docs/commands/service-resume) 直接使用现有上线镜像恢复运行（不重新构建），并补跑暂停期间错过的推送或活跃 PR 预览。

## CI/CD 机器令牌、部署钩子与公开状态页 {#ci-status}

- **CI/CD 机器令牌（`bmt_`）**：组织所有者可签发有效期 `1–365` 天的无头流水线令牌，角色上限为 `viewer`、`qa` 或 `eng`（绝不可为 `owner`），支持限定权限范围、单个项目作用域与来源 `allow_cidrs`。明文仅在创建时展示一次，禁止访问账号、OAuth、MCP 与敏感变量解密接口。详见 [org machine-tokens](/docs/commands/org-machine-tokens) 与 [org machine-token-create](/docs/commands/org-machine-token-create)。
- **生产部署钩子（`bdh_`）**：面向无状态触发场景（`rebuild` / `redeploy` / `pull_image`，Git 构建可选允许传入指定 commit SHA `ref`），支持在 CI 或外部系统中凭 `Authorization: Bearer bdh_...` 一键触发生产部署而无需签发完整 API 令牌。详见 [service deploy-hooks](/docs/commands/service-deploy-hooks) 与 [service deploy-hook-create](/docs/commands/service-deploy-hook-create)。
- **GitHub Actions 部署信任**：指定 GitHub 仓库的 job 用 OIDC 令牌换取 15 分钟有效的授权（`bdg_`），只能把一个服务部署到生产环境，GitHub 里不需要保存密钥。信任可以绑定分支、GitHub environment 或两者。详见 [service deploy-trust-create](/docs/commands/service-deploy-trust-create)。
- **公开状态页**：面向外部用户发布脱敏状态页（`/api/v1/public/status/{slug}` 与 `/feed.atom` Atom 订阅源），关联 Berth 服务状态与拨测监控，支持手动故障时间线与影响组件标注。

## 组织变量与可移植导出 {#variables-export}

- **组织级共享变量**：在组织级别一次定义变量，并按生产、预览、指定项目或指定服务（不含数据库）生效。变量值默认隐藏（仅返 `last4`；显式查看经审计接口 [org-variable reveal](/docs/commands/org-variable-reveal)，不向 MCP 开放）。改动前可用 [org-variable affected](/docs/commands/org-variable-affected) 和 [variable inherited](/docs/commands/variable-inherited) 查看影响范围。
- **导出与导入**：[org export](/docs/commands/org-export) 将项目、服务（含 `otel` 配置）、变量名和域名导出为可移植文件（加 `--include-values` 可用口令加密导出变量值）；[org import](/docs/commands/org-import) 支持先用 `--dry-run` 预览计划再应用。

## 自动 DNS 记录与 HTTPS 服务商 {#dns}

Berth 将平台生成域名与组织自定义域名分开管理，支持自动 ACME DNS-01 通配符证书、自动续期，以及自定义域名的自动 DNS 记录写入。目前支持的 DNS 服务商：

- Cloudflare
- 阿里云 DNS
- 腾讯云 DNSPod
- 百度智能云 DNS
- AWS Route 53
- DigitalOcean
- Hetzner

已签发的证书可在不中断流量的前提下迁移至另一 DNS 服务商续期。

## 备份加密、一键恢复、数据卷备份与导入 {#databases}

- **备份口令信封加密（`BERTHBK1`）**：组织所有者可通过 [org backup-encryption-set](/docs/commands/org-backup-encryption-set) 配置或轮换至少 16 位的备份加密口令；数据库转储、PostgreSQL PITR 归档与业务卷备份均以 Argon2id + 分帧 XChaCha20-Poly1305 加密，历史密钥版本保留以兼容旧备份读取与离线解密。
- **一键恢复与受审下载**：可将成功的数据库备份一键恢复到全新数据库（[service backup-restore](/docs/commands/service-backup-restore)、[service backup-restores](/docs/commands/service-backup-restores)），或申请一次性下载链接获取原始密文或解密流（[service backup-download](/docs/commands/service-backup-download)，需 `secrets:reveal` 并留审计）。
- **应用数据卷备份**：挂载命名卷的普通服务支持配置 `online` / `quiesce` 一致性模式与 `exclude_globs` 排除规则（[service backup-settings-set](/docs/commands/service-backup-settings-set)），并支持原地代次切换（`in_place`）或克隆新服务（`clone`）恢复。
- **转储导入与备份计划**：支持 PostgreSQL、MySQL 和 MongoDB 的文件上传或 `http(s)` URL 导入（[database import-url](/docs/commands/database-import-url)、[database import-start](/docs/commands/database-import-start)，可选 `--backup-first`），以及按小时/天/周/月或 Cron 表达式结合时区与保留策略定时备份至组织 S3 目标（[org backup-target](/docs/commands/org-backup-target)）。

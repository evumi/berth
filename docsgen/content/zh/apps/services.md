---
nav: 服务、Git 与运维能力
summary: 服务类型（http、grpc、background）、GitLab 与 Gitea、自动伸缩、发布管控、暂停恢复、组织变量、自动 DNS、数据库导入与可移植导出
---
# 服务、Git 与运维能力

本页汇总控制台、CLI 和 MCP 中常用的应用生命周期与运维能力，与[第一次部署](/docs/cli/first-deploy)、[X-Berth 请求头](/docs/apps/headers)和 [OpenTelemetry](/docs/platform/otel) 配合阅读。

## 服务类型 {#kinds}

每个非数据库、非 Worker 服务都有一个 `kind`（默认为 `http`）。修改 `kind` 或 `health.command` 在下一次部署时生效，发布切换期间不会用错误协议探测旧实例：

| 类型 | 流量与域名 | 健康检查 | 说明 |
|---|---|---|---|
| `http` | 经 Berth 边缘与 Traefik 的公网或内网 HTTP/1.1 | HTTP `health.path` 或 TCP 建连 | 支持边缘缓存、工具栏、WAF、地域路由和统计 |
| `grpc` | 公网 TLS HTTP/2（Traefik `websecure`）→ 容器 `h2c://`；必须配置端口 | `grpc.health.v1.Health/Check`（可选 `health.grpc_service`） | 绕过 HTTP 边缘代理；开启登录保护、拦截模式 WAF 或脚本的域名返回 `EDGE_UNAVAILABLE` |
| `background` | 私有消费者/后台任务；`port` 必须为 `0`、`public` 为 false、无域名 | 可选 exec 形式 `health.command`（`["CMD", ...]`，不经 shell） | 忽略镜像自带 `HEALTHCHECK`；异常退出按重启策略拉起 |

可通过 [berth service create](/docs/commands/service-create) 或 [berth service update](/docs/commands/service-update) 配置。

## Git 平台：GitHub、GitLab 与 Gitea {#git}

除 GitHub App 外，组织还可以用访问令牌连接自托管或云端 **GitLab** 与 **Gitea** 实例：

- **推送部署与 MR/PR 预览**：关联仓库自动创建 Webhook，支持推送自动部署、合并请求/拉取请求预览环境、提交状态回写与预览地址评论。
- **安全边界**：Fork PR 永不自动部署，必须由成员批准；预览环境默认不继承生产变量。访问令牌加密存储（仅展示 `last4`）。
- **相关命令**：[git connect](/docs/commands/git-connect)、[git connections](/docs/commands/git-connections)、[git repos](/docs/commands/git-repos)、[git rotate](/docs/commands/git-rotate) 和 [git disconnect](/docs/commands/git-disconnect)。

## 自动伸缩、生产发布管控与暂停 {#releases}

- **原地扩缩与自动伸缩**：无状态服务支持无需重新构建的原地扩缩，或在生产环境配置 `autoscale`（`min`、`max`，以及 `cpu_percent`、`memory_percent`、`qps_per_replica` 的任意组合）。组织配额按 `max` 计入。通过 [service scale-events](/docs/commands/service-scale-events) 查看扩缩记录。
- **生产发布管控**：组织所有者可设置组织默认策略或项目覆盖策略，限定谁可发布到生产、所需审批数 `required_approvals`（`0–3`）、禁止自审 `forbid_self_approval`、回滚审批 `rollback_needs_approval`、审批超时 `approval_timeout_hours`（`1–168`），以及带时区的一次性（`once`）或每周（`weekly`）冻结窗口。回滚不受冻结窗口阻塞，自动伸缩也不受冻结或待审发布阻塞。详见 [org release-policy](/docs/commands/org-release-policy) 和 [org approvals](/docs/commands/org-approvals)。
- **暂停与恢复**：[service pause](/docs/commands/service-pause) 会取消排队和运行中的部署并停止该服务在所有环境中的容器，同时完整保留配置、变量、域名、数据卷和历史（公网域名返回 `503 SERVICE_PAUSED`，新部署返回 `409 service_paused`）。[service resume](/docs/commands/service-resume) 直接使用现有上线镜像恢复运行（不重新构建），并补跑暂停期间错过的推送或活跃 PR 预览。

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

## 数据库转储导入与备份计划 {#databases}

- **数据库导入**：支持 PostgreSQL、MySQL 和 MongoDB 的转储导入，可在网页上传文件或通过 `http(s)` URL 暂存拉取（[database import-url](/docs/commands/database-import-url)、[database import-start](/docs/commands/database-import-start)），支持导入前自动备份（`--backup-first`）与实时进度查看。
- **备份计划**：支持按小时、每天、每周、每月或自定义 Cron 表达式，结合显式时区与保留策略向组织 S3 备份目标定期备份（[org backup-target](/docs/commands/org-backup-target)）。

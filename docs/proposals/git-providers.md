# 方案：接入 GitLab 和 Gitea

> 状态：第 0 到 4 期已实现，OAuth 按"默认决定"不做（见下）。事实截至 2026-11-18，"现状"一节仍是实现前的代码；实现后的行为以 `docs/ARCHITECTURE.md` "GitLab and Gitea connections" 和 `docs/API.md` "GitLab and Gitea connections" 为准。
> 与方案的差异：仓库定位用 `core.RepoRef{Connection, ID}`，放在 `internal/core`（存储层也要用），`gitprovider` 只放事件和客户端接口；服务上新增 `git_connection_id`、`git_repo_id` 两列，GitHub 继续用 `github_repo_id`；推送去重表改名为 `git_push_heads`；回写复用 GitHub 的 outbox（`github.Forge` 接口），没有新表；`Build` 加了 `fetch_ref`、`allow_private_host` 和 `git_user`（`git_user` 给 GitLab 每次构建的 deploy token 用，其余仍用 `x-access-token`）；GitLab 推送和 Gitea 推送都不带推送时间，所以改为"推送的提交仍是分支最新提交才部署"；对真实 Gitea（1.24.7 容器）跑过一次完整流程并通过（连接、Webhook 签名、推送、PR、状态、评论、用 `x-access-token` 加令牌克隆私有仓库、断开），之后按要求删掉了这个容器测试和它的 CI 工作流；日常测试 Gitea 和 GitLab 都用 Go 替身（`giteatest`、`gitlabtest`）。vercel-labs/emulate（到 0.14.0）没有 GitLab 和 Gitea 服务，用不上。
> 【待验证】表示实现前需要对着真实实例确认。Forgejo 的 API 与 Gitea 兼容，下文的 Gitea 都包含 Forgejo【待验证】。

## 结论先行

- **连接方式用"实例地址 + 访问令牌"，不照搬 GitHub App。** GitLab 和 Gitea 没有 GitHub App 那种"按仓库安装、平台签发短期令牌"的机制。组织所有者填实例地址和一个令牌，Berth 用它列仓库、建 webhook、写提交状态和评论。OAuth 登录授权放到后面，作为可选的便利项。
- **先把预览流水线里的 GitHub 类型换成中立类型。** 推送、PR 事件的处理逻辑（去重、过期推送、fork 审批、预览上限）都在 `internal/panel/previews`，它本身不依赖 GitHub API，但入参是 `github.PushEvent` 这些具体类型。把事件类型抽出来，三家共用同一条流水线，硬性规则 7（fork 不自动部署）自然对三家都成立。
- **仓库用"连接 ID + 仓库数字 ID"定位。** 现在全靠 GitHub 的数字仓库 ID（`services.github_repo_id`）。GitLab 的 project id 和 Gitea 的 repo id 也是整数，但只在各自实例内唯一，所以要加一列连接 ID。
- **自建实例在内网，这是主要的安全决定。** Gitea 最常见的部署就是内网。panel 调 API 和 agent 克隆都要访问内网地址，而现有的防护默认拒绝内网。方案是：只有平台管理员能把某个主机加入"可信 Git 主机"，组织只能连接公网主机或已被信任的主机。
- **GitHub Actions 构建、从 GitHub 拉模板保持 GitHub 专属，** 不在本方案范围。

## 1. 现状

| 项 | 事实 | 位置 |
|---|---|---|
| 服务的源 | `Source` 有 `RepoURL`、`Branch`、`Subdir`、`DockerfilePath`、`GitHubRepoID int64`。没有连接 ID，没有令牌字段 | `internal/core/types.go:199` |
| 克隆凭据接口 | `GitCloneSource{GitClone(ctx, svc) (cloneURL, token, err)}`，部署优先用它 | `internal/panel/deploy/deps.go:96`、`internal/panel/deploy/run.go:570` |
| GitHub 的凭据 | 按仓库签发的安装令牌，只读，短期 | `internal/panel/github/tokens.go:32` |
| 任意 Git 地址 | 只有运维在启动参数里配的一个全局令牌，按主机和组织白名单发放。没有用户自己填的凭据 | `internal/panel/deploy/deps.go:111`、`cmd/berth-panel/main.go:156` |
| 令牌到 agent | proto `Build.git_token`，走 mTLS。go-git 用 Basic Auth，用户名写死 `x-access-token` | `proto/agent/v1/agent.proto:1152`、`internal/gitsrc/clone.go:33`、`:175` |
| agent 克隆的网络防护 | 只允许 https，拨号前检查地址，内网默认拒绝，`--allow-private-dials` 全局放开 | `internal/gitsrc/clone.go:442` |
| webhook | `POST /github/webhook`，校验 `X-Hub-Signature-256`，按投递 ID 和 body 哈希防重放 | `internal/panel/api/api.go:334`、`internal/panel/github/webhook.go:96`、`:177` |
| 事件到服务 | `ServicesByRepo(githubRepoID)`，按数字仓库 ID 匹配 | `internal/panel/store/store.go:525`、`internal/panel/previews/events.go:37` |
| fork 判定和审批 | `HeadRepoID != RepoID` 即 fork，环境进 `pending_approval` | `internal/panel/github/webhook.go:51`、`internal/panel/previews/events.go:173` |
| 预览流水线的入参 | `github.EventHandler{Push; PullRequest}`，用的是 github 包的具体事件类型 | `internal/panel/github/webhook.go:55`、`internal/panel/previews/events.go:16` |
| 回写 | 提交状态、PR 评论、GitHub Deployments，经 `deploy.StatusHook` 和 `previews.Notifier` 两个接口接入 | `internal/panel/github/app.go:606`、`:622`、`internal/panel/deploy/environment.go:15` |
| 表 | `github_installations`、`github_deliveries`、`github_push_heads`、`github_outbox`、`github_deployments`；`preview_links` 和 `environments.pr_repo_id` 名字中立但存的是 GitHub ID | `internal/panel/store/sqlite/migrations/` |
| panel 调 GitHub 的防护 | GitHub App 用普通 `http.Client`，不经 `outbound.PublicGuard`。地址由运维配置，所以今天没有问题 | `internal/panel/github/app.go:58` |
| 前端 | Git 设置页、新建服务的仓库选择器、i18n 文案全是 GitHub 专属 | `web/src/routes/o.$org.settings.git.tsx`、`web/src/components/github.tsx` |
| 测试替身 | `githubtest` 902 行，大部分在模拟 App 清单、安装页和 OAuth | `internal/panel/github/githubtest/githubtest.go` |

## 2. 设计

### 2.1 连接

组织级的新对象"Git 连接"：

| 字段 | 说明 |
|---|---|
| 类型 | `gitlab` 或 `gitea` |
| 实例地址 | 如 `https://gitlab.com`、`https://git.example.com`。只允许 https |
| 令牌 | 用组织密钥封存（和备份目标的密钥同一种做法），接口只返回后四位。遵守硬性规则 3 |
| 令牌到期日 | 能从 API 读到就存下来，到期前 14 天和 3 天各通知一次 |
| webhook 密钥 | Berth 生成，封存 |

**推荐的令牌类型和权限：**

| 平台 | 推荐 | 需要的权限 |
|---|---|---|
| GitLab | 群组访问令牌或项目访问令牌（它是一个机器人账号，范围限定在该群组或项目） | `api`（建 webhook、写状态和评论都需要它）、`read_repository`，角色 Maintainer【待验证最低角色】 |
| Gitea | 专门建一个机器人用户，用它的访问令牌 | 仓库读、写提交状态、写 issue 评论、管理 webhook【待验证各版本的权限名】 |

保存连接时，Berth 调一次"当前用户"接口验证令牌，并把缺的权限直接告诉用户。

**为什么不先做 OAuth：** OAuth 要求平台管理员先在每个实例上注册一个应用，拿到的还是某个人的用户令牌，权限比项目令牌宽，人离职令牌就失效。粘贴令牌一步到位，对内网实例也适用。

### 2.2 中立的事件类型和提供方接口

新包 `internal/panel/gitprovider`，只放类型和小接口：

- `Ref{ConnectionID string; RepoID int64}`：仓库的定位方式。GitHub 的 `ConnectionID` 为空，保持现有数据不变。
- `PushEvent`、`PullRequestEvent`：从 `github` 包搬过来，字段改用 `Ref`。`FromFork()` 仍然是"源仓库 ≠ 目标仓库"。
- `previews` 需要的接口（按"消费方定义接口"的约定，声明在 `previews` 包里）不变，只是类型换成中立的。

`internal/panel/gitlab` 和 `internal/panel/gitea` 各自实现：列仓库、列分支、取分支头、建和删 webhook、写提交状态、写和更新评论、解析 webhook。`internal/panel/github` 保持 GitHub App 的实现，只在边界上转成中立类型。

`main.go` 里装配一个按 `Ref.ConnectionID` 分发的组合实现，交给 `deploy.StatusHook`、`previews.Notifier` 和 `GitCloneSource`。这三个接口已经存在，不用改签名。

### 2.3 Webhook

- **路由：** `POST /api/v1/git/webhook/{connection}`。连接 ID 在路径里，用来找到组织和密钥。未知的连接 ID 返回 404。
- **自动建钩子：** 服务连接到某个仓库时，Berth 调 API 在该仓库建钩子；最后一个服务断开时删掉。用户不用手动配置。
- **校验：**
  - Gitea：`X-Gitea-Signature`，对 body 做 HMAC-SHA256，和 GitHub 的做法相同。
  - GitLab：`X-Gitlab-Token`，是一个明文共享密钥，不是签名。用常数时间比较。它不绑定 body，所以防重放和 body 哈希去重更重要【待验证新版 GitLab 是否已提供签名方式】。
- **防重放：** 沿用 `ClaimWebhookDelivery`（按投递 ID 和 body 哈希）。投递 ID 加上连接 ID 前缀，避免不同实例撞号。GitLab 用 `X-Gitlab-Event-UUID`，Gitea 用 `X-Gitea-Delivery`。
- **事件映射：**

| 中立事件 | GitLab | Gitea |
|---|---|---|
| 推送 | `Push Hook`，取 `project.id`、`ref`、`after` | `push`，取 `repository.id`、`ref`、`after` |
| PR 打开 / 重开 | `Merge Request Hook`，`action` 为 `open` / `reopen` | `pull_request`，`action` 为 `opened` / `reopened` |
| PR 有新提交 | `action` 为 `update` 且带 `oldrev` | `action` 为 `synchronized` |
| PR 关闭 / 合并 | `action` 为 `close` / `merge` | `action` 为 `closed` |
| fork 判定 | `source_project_id ≠ target_project_id` | `head.repo.id ≠ base.repo.id` |

事件进来后走的还是 `previews.Manager.Push` 和 `PullRequest`：过期推送判断、已部署提交跳过、预览上限、fork 进 `pending_approval`、CAS 写状态，全部复用。

### 2.4 克隆

- `GitCloneSource` 的组合实现：服务带连接 ID 时，返回仓库的 https 克隆地址和连接的令牌。
- **令牌的范围比 GitHub 大，这是已知的差距。** GitHub 每次构建拿到的是只对这一个仓库只读、一小时过期的令牌。GitLab 和 Gitea 第一期传给 agent 的是连接令牌本身，长期有效，还带写权限。它只走 mTLS，进脱敏列表，不落盘，不进 argv（硬性规则 1 和 5 不变），但泄露后的影响更大。
  - **第二期缓解（GitLab）：** 每次构建前由 panel 调 API 为该项目建一个只读的 deploy token，构建结束后撤销。效果接近 GitHub 的安装令牌。
  - **Gitea 没有等价物**（它的 deploy key 只支持 SSH）。文档里明确建议用权限最小的机器人账号。
- **Basic Auth 用户名：** go-git 现在写死 `x-access-token`。GitLab 的访问令牌接受任意非空用户名；Gitea 以密码位置的令牌为准【两者都待验证】。如果实测不行，在 proto `Build` 里加一个 `git_user` 字段，agent 没有该字段时沿用旧值。
- **fork 的 PR 头：** 从目标仓库拉 `refs/merge-requests/<iid>/head`（GitLab）或 `refs/pull/<n>/head`（Gitea），不需要访问 fork 仓库的权限。需要确认 `gitsrc` 现在按什么引用拉 GitHub 的 PR 头，再决定怎么传【待验证】。

### 2.5 内网实例

- 新的系统设置"可信 Git 主机"（主机名加端口的精确列表），只有平台管理员能改，写审计。
- **panel 侧：** 两个新提供方一律用 `outbound.Client`。默认经 `PublicGuard`，拒绝回环、内网、mesh、元数据地址。目标主机在可信列表里时放行该主机，仅此一个。
- **agent 侧：** 构建时 panel 把"本次克隆允许的内网主机"随 `Build` 下发，agent 的拨号检查只对这个精确的主机和端口放行。不需要给整个节点开 `--allow-private-dials`。需要 proto 加字段。
- 组织所有者创建连接时，实例地址解析到内网且不在可信列表里，返回 422 并提示联系平台管理员。
- 理由：否则任何组织所有者都能让 panel 和 agent 去访问运维内网里的任意 https 服务。

### 2.6 回写

| 能力 | GitLab | Gitea |
|---|---|---|
| 提交状态 | `POST /projects/:id/statuses/:sha` | `POST /repos/{owner}/{repo}/statuses/{sha}` |
| 预览评论（建一条，之后更新同一条） | MR notes 接口 | issue 评论接口（与 GitHub 同形） |
| Deployments | 第一期不做 | 没有 |

发送沿用 outbox 的做法（落库、重试、退避）。`github_outbox` 加连接 ID 列，或者新建中立的表，实现时二选一，倾向加列。

### 2.7 存储改动

- 新表 `git_connections`（组织级，全部经 `OrgStore`）。
- `services` 加 `git_connection_id`。数字仓库 ID 继续用现有的 `github_repo_id` 列，不改列名，避免动存量数据和 API 字段。API 上对新提供方用 `source.git_connection_id` 加 `source.git_repo_id`，GitHub 仍用 `source.github_repo_id`。
- `ServicesByRepo`、`EnvironmentForPR`、`PushHead`、`PreviewLink` 的键都加上连接 ID。`environments` 的唯一索引从 `(project_id, pr_repo_id, pr_number)` 改为包含连接 ID，否则不同实例上相同的仓库号和 PR 号会撞。
- 每个新的 `OrgStore` 方法都要有跨租户测试（`crosstenant_test.go`）。
- webhook 按连接 ID 找组织是系统级查询（和 `InstallationByGitHubID` 同类），放在 `SystemStore`。

### 2.8 界面和 CLI

- Git 设置页改成提供方卡片：GitHub（现有）、GitLab、Gitea。后两者是"添加连接"表单，列出已有连接、令牌后四位、到期日、状态。
- 新建服务的仓库选择器加一个连接下拉。
- 平台设置里加"可信 Git 主机"。
- i18n 把通用文案从 `github` 命名空间挪到新的 `git` 命名空间。
- CLI：`berth git connections | connect | repos | disconnect`，现有 `berth github ...` 保留。

## 3. 不做

- GitHub Actions 构建执行器（`remotebuild`、`ghoidc`）对应的 GitLab CI / Gitea Actions 版本。
- 从 GitLab / Gitea 仓库拉远程模板。
- SSH 克隆和 deploy key。
- Bitbucket。

## 4. 测试

- `gitlabtest`、`giteatest` 两个替身：仓库列表、分支、钩子、状态、评论。没有 App 清单和安装流程，每个预计 200 到 300 行。
- webhook：签名和密钥校验、重放、过期推送、fork 判定，表驱动。
- `previews` 现有测试改用中立类型后应全部通过，这是重构没有改变行为的证据。
- 带 `docker` 标签的端到端：起一个真实的 Gitea 容器跑完"连接 → 推送 → 部署 → PR 预览"。GitLab 镜像太重，只用替身。

## 5. 改动范围

| 路径 | 归属 | 改动 |
|---|---|---|
| `internal/core` | integrator | `Source.GitConnectionID`、连接类型 |
| `internal/panel/store/store.go` | integrator | 连接的存取、各查询键加连接 ID |
| `proto/` | integrator | `Build` 加允许的内网主机，可能加 `git_user` |
| `internal/panel/store/sqlite` | panel-core | 迁移、实现、跨租户测试 |
| `internal/panel/api` | panel-core | 连接接口、webhook 路由、服务校验 |
| `internal/panel/gitprovider`、`gitlab`、`gitea`（新） | 建议归 panel-core | 类型、两个实现、替身 |
| `internal/panel/github`、`internal/panel/previews` | 归属表里没有列 | 改用中立事件类型 |
| `internal/gitsrc`、`internal/agent/build` | builder | 单主机放行、PR 头引用、可能的用户名 |
| `cmd/berth-panel` | integrator | 装配 |
| `web/`、`cli/` | web / 未列 | 界面和命令 |

## 6. 分期和工作量

| 期 | 内容 | 工作量 |
|---|---|---|
| 0 | `previews` 和 `github` 改用中立类型，键加连接 ID。纯重构，行为不变 | M |
| 1 | Gitea：连接、列仓库、克隆、推送自动部署、可信主机 | M |
| 2 | GitLab：同上 | S 到 M（接口已定） |
| 3 | 两家的 PR / MR 预览、fork 审批、评论、提交状态 | M |
| 4 | GitLab 每次构建的 deploy token、令牌到期提醒（**已实现**）；OAuth 授权（**不做**，见默认决定 4） | M |

第 0 期单独合并。先做 Gitea 是因为它能用真实容器做端到端测试，接口也和 GitHub 最像。

## 7. 默认决定

以下取舍已按推荐方案定下，不需要逐条确认。不同意哪一条，直接说：现在还在方案阶段，改起来成本很低。

1. **第一期把连接令牌直接下发给构建节点。** 和 GitHub 令牌走同一条 mTLS 通道，同样脱敏。GitLab 每次构建单独签发只读 deploy token 放在第 4 期。文档里建议用户使用权限最小的令牌。
2. **内网实例通过"平台管理员的可信 Git 主机列表"支持。** 不在列表里的内网地址一律拒绝。
3. **API 字段不做统一。** 新提供方用 `git_connection_id` 加 `git_repo_id`，GitHub 保留 `github_repo_id`。现有客户端和存量数据不受影响。
4. **不做 OAuth 授权。** 机器人账号的访问令牌对内网实例同样适用，不需要平台管理员在每个实例上注册应用，也不会因为某个人离职而失效。令牌到期由提醒和每 12 小时的重新校验兜底。

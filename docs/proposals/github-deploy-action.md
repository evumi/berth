# GitHub 负责 CI、Berth 负责 CD：官方部署 Action

状态：第一版设计。阶段 1（Action，使用现有 API）和阶段 2（面板契约）的代码与测试已在本地完成；还没有在真实的 GitHub workflow 和面板上跑过，尚未发布。

## 目标

用户自己的 workflow 跑测试；测试通过后，一个 job step 请求 Berth 部署并等待结果。Berth 不反向 dispatch workflow，用户也不需要在仓库里放 `berth-build.yml`。

```yaml
deploy:
  needs: test
  environment: production
  permissions: { contents: read, id-token: write }
  steps:
    - uses: evumi/berth-deploy@v1
      with: { panel: https://berth.example.com, org: org_…, service: svc_…, environment: env_…, static-dir: dist }
```

现状的问题：GitHub App 的 `push` webhook 会立即排队生产部署，不等 CI；现有的 GitHub Actions 构建执行器方向相反（Berth 调 GitHub），`trigger: external` 被拒绝。两者都保留，不改变现有服务的行为。

## 部署类型

每个 step 只能选一种；同时给出两种输入直接报错，不猜测优先级。都不给就是「源码」。

| 类型 | 输入 | 使用的 API | 版本 |
|---|---|---|---|
| 静态目录 | `static-dir` | `POST …/static-upload` | 阶段 1 |
| 静态压缩包 | `static-archive`（zip / tar / tar.gz） | 同上，原样上传 | 阶段 1 |
| 源码 | 无，或 `ref` | `POST …/deployments` `{ref}`，默认 `github.sha`；Git Worker 走同一接口 | 阶段 1 |
| 重新拉取镜像 | `pull: true` | `POST …/deployments`，拉取服务已配置的 tag | 阶段 1 |
| 重新部署线上版本 | `redeploy: true` | `mode: redeploy` | 阶段 1 |
| 回滚 | `rollback-to: dep_…` | `POST /deployments/{id}/rollback` | 阶段 1 |
| 按 digest 部署镜像 | `image: repo@sha256:…` | `mode: image`（新） | 需要阶段 2 的面板 |

不进 v1：

| 能力 | 原因 | 以后怎么做 |
|---|---|---|
| 编辑器 Worker | `worker/deploy` 只部署已保存的版本；CI 创建版本要 `PUT …/worker`，需要 `services:write`，而且会覆盖工作台里的草稿 | 有需求再加「提交不可变版本但不动草稿」的接口。现在请用 Git Worker，它就是源码类型 |
| 更新 Compose 栈 | `POST …/compose` 只创建服务，重复调用会再建一套，没有更新语义 | 栈里的每个服务已经是普通镜像服务，用一个 matrix 按服务部署 digest |
| 环境间晋升 | 只有 Worker 有 `source_deployment_id`；普通服务没有晋升接口 | 镜像天然可以晋升：把同一个 digest 部署到另一个环境 |
| 预览环境和 fork PR | 由 GitHub App 负责审批和回收 | 不做 |

## 阶段 1：Action

- **TypeScript，零运行时依赖**，运行在 `node24`，`dist/` 提交进仓库。部署凭据会经过这个进程，依赖越少越好。
- **认证**：优先 `token`（项目级 `bmt_`，角色 `eng`）。只有 `deploy` 不够：读取状态需要 `services:read`，读日志需要 `logs:read`。缺 `services:read` 时，若要等待结果，在部署之前就报错；缺 `logs:read` 时照常部署，只是没有日志。没有 `token` 时使用 GitHub OIDC（阶段 2）。
- **等待**：每 3 秒读一次部署，它是唯一的结果来源；SSE 只用来显示日志，断线不影响结论。
- **不盲目重放 POST**：
  - 明确没有执行的请求可以重试：连接未建立、`429`。
  - 结果不明的请求（连接中断、无 JSON 错误体的 5xx）不重发。Action 在发送前记下现有部署，之后重新列出；恰好一条新部署且内容一致（commit、镜像或带 run id 的说明）才接管，否则报「结果不明」并失败。
- **结局**：

  | 情况 | 默认 |
  |---|---|
  | `live` | 成功 |
  | `superseded`（曾上线，随后被新版本替换） | 成功并提示 |
  | `failed`、`rolled_back`、被人取消 | 失败，附原因 |
  | 上线前被更新的部署取代 | 失败，`on-superseded: ignore` 可改为通过。绿色必须意味着这个版本上过线 |
  | 等待审批 | 继续等并给出审批链接；`on-approval: detach` 立即以成功结束，`status` 为 `awaiting_approval` |
  | 超时（默认 30 分钟） | 失败，Berth 上的部署继续 |
  | workflow 被取消 | 请求取消 Berth 部署；已进入切换阶段则保留。POST 正在途中时先等它返回，避免留下无人知道的部署 |

- **日志安全**：部署日志是不可信文本，输出时放在 `::stop-commands::` 之间，不能注入 workflow command；写入 summary 的文本做 HTML 转义。令牌和 OIDC JWT 一拿到就 `::add-mask::`。
- **只允许** `push`、`workflow_dispatch`、`release`、`schedule`、`repository_dispatch`，以及同仓库 `push` 触发且成功的 `workflow_run`。其余事件（包括全部 `pull_request*` 和 `issue_comment`）直接拒绝。`workflow_run` 的 `github.sha` 是默认分支最新提交而不是被测试的提交，所以源码类型改用事件里的 `head_sha`。
- **`.berthignore`** 与 CLI 同一语法；上传目录的单文件 32 MiB、2 万文件、256 MiB 限制在本地先检查，拒绝符号链接。

## 阶段 2：面板

### 按 digest 部署镜像

`POST /orgs/{org}/services/{service}/deployments`：`{environment_id, mode: "image", image: "repo@sha256:<64 hex>", ref?}`。

- **用新的 `mode`，而不是只加 `image` 字段。** 面板的 JSON 解码忽略未知字段，旧面板收到单独的 `image` 会去部署别的东西；未知 `mode` 则返回 422。没有 `mode: image` 却带了 `image` 同样是 422。
- **只接受 digest**，带 tag 也拒绝。
- **仓库必须等于服务已配置的仓库**（Docker Hub 的 `nginx`、`docker.io/library/nginx` 视为相同），部署记录使用服务自己的写法，因此请求者不能换仓库，也不能让凭据发往别的主机。
  - 镜像服务：`source.image` 去掉 tag 和 digest。
  - Git 服务：`build.actions.image_repository`，仅当所有者已选择 `github_actions` 执行器。没有配置就拒绝，不推断。
- **拉取凭据由面板决定**：沿用服务上的 registry credential，请求里没有这个字段。
- **版本证明**：`ref` 是完整 commit，会成为部署的 `commit_sha`；节点 agent 已经会对 digest 镜像核对 `org.opencontainers.image.revision`，不符则拒绝上线。Git 服务必填，因为它的提交状态、暂停恢复和「是否已部署」判断都读 `commit_sha`；镜像服务可选，因为普通 `docker build` 不写这个 label。
- **PR 预览环境拒绝** `mode: image`。
- 服务的 `source.image` 不变。之后在控制台点「部署」会拉取配置里的 tag；重新部署、回滚、扩容和故障转移都沿用 digest。

### 用 GitHub OIDC 换短期部署授权

所有者、项目管理员或工程师为一个服务的一个生产环境建立「部署信任」：`{repository_id, ref?, github_environment?}`，`ref` 与 `github_environment` 至少一个，都填则都要匹配。

`POST /api/v1/deploy-grants/github`，`Authorization: Bearer <GitHub OIDC JWT>`，正文 `{org_id, service_id, environment_id}`，返回 `{token, expires_in}`（秒）。

- **audience 是 `berth-deploy:<面板主机>`**，与构建回调的 `berth:<主机>` 不同，两种令牌不能互换。
- **`jti` 只能用一次**，与签发授权在同一个事务里。不匹配的请求不消耗 `jti`，也不说明哪一项不符；Action 会在自己的日志里打印声明供核对。
- **事件白名单**同上，但不含 `workflow_run`：fork PR 触发的 `workflow_run` 在 OIDC 声明里同样显示为默认分支，面板无法区分。`pull_request_target` 同理。所以 `deploy` 应与 `test` 在同一个 workflow，用 `needs` 连接。
- **授权（`bdg_`）** 15 分钟有效，只存哈希。Action 等待期间会重新换取。删除信任会级联删除授权，立即失效。
- **能力按路由白名单收紧**：读服务与域名、排队部署、上传静态文件、读部署与日志、取消。服务和环境都固定，访问其他对象是 404。回滚也允许，目标必须属于同一服务和环境。
- 授权以 `eng` 身份经过发布策略：审批和冻结照常生效，也不能用 `override_reason`。策略规定只有所有者能发布时，CI 的授权也会被拒绝，与机器令牌一致。

### 同一次 push 部署两次

`production_deploy: manual` 已经足够：`previews.Push`（GitHub App、GitLab、Gitea 共用）和恢复服务时的补部署都会跳过它，且不影响预览。它不会阻止变量变更等平台动作。Action 在 `push` 事件里发现服务仍为 `auto` 时给出警告，不擅自修改设置。

## `berth ci setup`：自动配置，不限于 GitHub

在仓库目录运行一条命令，不需要手填地址和 ID：

- **平台**：依次看 `origin` 的主机、组织的 Git 连接、主机名和已有的 CI 文件；仍认不出就问，或用 `--provider`。
- **服务**：用仓库地址匹配服务，monorepo 再按子目录区分。没有匹配或有多个时才列出来选；没有终端时报错，不猜。
- **GitHub** 用官方 Action 和部署信任。部署信任只用于 github.com：GitHub Enterprise Server 上的同名仓库或相同 id 在 github.com 上属于别人，所以必须用 `--use-token`。**GitLab、Gitea、Forgejo** 用 CLI 和项目级机器令牌（`BERTH_TOKEN`），因为面板的 OIDC 目前只认 GitHub。
- CLI 的版本和校验和写死在流水线里；校验和在运行 `ci setup` 时用发布签名验证。
- GitLab 的部署放在 `.post` 阶段的单个 job 里，所以无论项目怎样定义 stages，都最后运行；有 job 失败就不部署（`allow_failure` 的除外，也不等可选的手动 job）。已有 `.gitlab-ci.yml` 时不改它，另写一个文件供 include。
- 找不到测试命令时写入必定失败的步骤，不放一个会通过的占位。
- 所有可能的拒绝都在第一次修改之前检查；不提交、不推送、不自动创建机器令牌。

## 之后

- GitLab 的 ID token 免密钥登录：需要面板支持第二个 OIDC issuer，并按项目 id 和 ref 绑定。

- 控制台里管理部署信任；目前用 CLI（`berth service deploy-trust-create`）或 API。
- 仓库改名不影响信任（绑定数字 id）。仓库被转移给别人时信任仍然有效，因此可选填 `repository_owner_id`，转移后即失配。
- `trigger: external`：有了 `mode: image`，不再需要它。

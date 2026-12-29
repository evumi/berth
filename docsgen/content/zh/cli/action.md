---
nav: GitHub Action
summary: 在 workflow 里部署静态站点、镜像和源码
---
# 用 GitHub Action 部署

[`evumi/berth-deploy`](https://github.com/evumi/berth-deploy) 让 Berth 成为 GitHub Actions workflow 里的一个步骤。GitHub 负责跑测试；测试通过后，这个步骤发起部署、打印部署日志，并等到新版本上线。部署失败，步骤就失败。

本页适合自己编写 workflow 的人。[`berth ci setup`](/docs/cli/ci) 可以替你写好文件并填好所有值。

## 选择部署内容 {#choose}

| 你的服务 | 步骤里设置 | Berth 做什么 |
|---|---|---|
| 没有仓库的静态站点 | `static-dir` 或 `static-archive` | 发布 workflow 构建好的文件 |
| 镜像服务 | `image` | 运行 workflow 推送的那个镜像 |
| Git 服务、Git Worker | 不用设置 | 构建 workflow 测试过的提交 |
| 任意 | `redeploy` 或 `rollback-to` | 重新启动线上版本，或回到之前的部署 |

一个步骤只做一次部署，所以最多设置其中一项。Compose 应用的每个服务，用单独的步骤或 matrix job 部署。

## 开始之前 {#prepare}

**1. 找到 ID。** ID 不是密钥，可以直接写进 workflow。

```bash
berth project list --org org_example
berth service list --org org_example --project prj_example
berth environment list --org org_example --project prj_example
```

环境选 kind 为 `production` 的那个。

**2. 关闭 push 自动部署。** 服务连接了仓库时需要这一步，否则 Berth 会不等测试就自己部署每次 push。预览环境不受影响。

```bash
berth service update --org org_example --service svc_example --production-deploy manual
```

**3. 选择登录方式。**

| | 部署信任 | 机器令牌 |
|---|---|---|
| 需要保存的密钥 | 无 | GitHub 里的 `BERTH_TOKEN` |
| 能部署什么 | 一个服务，仅生产环境 | 令牌所属项目的服务 |
| 有效期 | 每次登录 15 分钟 | 直到过期或被撤销 |
| 要求 | 面板 v0.5.21 或更新，有公网 HTTPS 地址；仓库在 github.com | runner 能访问的任意面板 |

## 免令牌登录 {#trust}

GitHub 会向 Berth 证明 job 属于哪个仓库和分支。信任只需创建一次：

```bash
gh api repos/acme/web --jq .id
berth service deploy-trust-create --org org_example --service svc_example --env env_example \
  --repository acme/web --repository-id 123456789 --ref refs/heads/main
```

第一条命令打印仓库的数字 ID，仓库改名后它不变。用 `--github-environment production` 代替 `--ref`，可以改为要求某个 GitHub 环境；两个都写则都必须匹配。加上 `--repository-owner-id` 后，仓库转移给别人时信任随即失效。你的 CLI 登录需要 `services:write` 和 `deploy` 权限范围。

然后允许部署 job 申请身份令牌，并在步骤里去掉 `token`：

```yaml
    permissions:
      id-token: write
```

[berth service deploy-trusts](/docs/commands/service-deploy-trusts) 列出服务的信任；[删除信任](/docs/commands/service-deploy-trust-delete)后，用它登录的授权立即失效。

## 用机器令牌登录 {#token}

由组织所有者创建一个只限该项目的令牌：

```bash
berth org machine-token-create --org org_example --project prj_example --name ci-deploy \
  --role eng --scopes deploy,services:read,logs:read --expires-in-days 90
```

把它保存为仓库或环境的 secret `BERTH_TOKEN`，再传给步骤：

```yaml
          token: ${{ secrets.BERTH_TOKEN }}
```

`services:read` 让步骤可以跟随部署，`logs:read` 让它可以打印日志。

## 静态站点 {#static}

保存为 `.github/workflows/deploy.yml`。它在一个 job 里构建站点，在下一个 job 里发布同一份文件，所以有部署权限的 job 不会运行你的依赖包。

```yaml
name: Deploy
on:
  push:
    branches: [main]
concurrency: berth-production
jobs:
  test:
    runs-on: ubuntu-latest
    permissions: { contents: read }
    steps:
      - uses: actions/checkout@v4
      - uses: actions/setup-node@v4
        with: { node-version: 24, cache: npm }
      - run: npm ci
      - run: npm test
      - run: npm run build
      - uses: actions/upload-artifact@v4
        with: { name: site, path: dist, include-hidden-files: true }
  deploy:
    needs: test
    runs-on: ubuntu-latest
    permissions: { id-token: write }
    steps:
      - uses: actions/download-artifact@v4
        with: { name: site, path: dist }
      - uses: evumi/berth-deploy@v1
        with:
          panel: https://berth.example.com
          org: org_example
          service: svc_example
          environment: env_example
          static-dir: dist
```

- 目录里的所有普通文件都会发布，包括隐藏文件。目录里的 `.berthignore` 可以排除文件。
- 上限：20,000 个文件，单个文件 32 MiB，总计 256 MiB。不接受符号链接。
- 已经有 `.zip`、`.tar`、`.tar.gz` 或 `.tgz` 时，改用 `static-archive`。

## Docker 镜像 {#image}

需要面板 v0.5.21 或更新。workflow 推送镜像后，Berth 按 digest 运行它，中途标签被移动也不影响结果。

```yaml
name: Deploy
on:
  push:
    branches: [main]
concurrency: berth-production
jobs:
  test:
    runs-on: ubuntu-latest
    permissions: { contents: read }
    steps:
      - uses: actions/checkout@v4
      - run: make test
  image:
    needs: test
    runs-on: ubuntu-latest
    permissions: { contents: read, packages: write }
    outputs:
      digest: ${{ steps.push.outputs.digest }}
    steps:
      - uses: actions/checkout@v4
      - uses: docker/setup-buildx-action@v3
      - uses: docker/login-action@v3
        with:
          registry: ghcr.io
          username: ${{ github.actor }}
          password: ${{ secrets.GITHUB_TOKEN }}
      - id: push
        uses: docker/build-push-action@v6
        with:
          push: true
          tags: ghcr.io/acme/web:latest
          labels: org.opencontainers.image.revision=${{ github.sha }}
  deploy:
    needs: image
    runs-on: ubuntu-latest
    permissions: { id-token: write }
    steps:
      - uses: evumi/berth-deploy@v1
        with:
          panel: https://berth.example.com
          org: org_example
          service: svc_example
          environment: env_example
          image: ghcr.io/acme/web@${{ needs.image.outputs.digest }}
          verify-revision: true
```

- 服务必须已经使用同一个镜像仓库。设为 `ghcr.io/acme/web:latest` 的服务接受 `ghcr.io/acme/web` 的任意 digest，不接受其他仓库。
- Berth 用服务上保存的镜像仓库凭据拉取；私有镜像需要先保存凭据。
- 设了 `verify-revision` 后，镜像的 `org.opencontainers.image.revision` 标签必须等于本次运行的提交，否则 Berth 拒绝部署。
- 如果只推送会移动的标签，用 `pull: true` 代替 `image`，Berth 会重新拉取服务上配置的标签。

## 由 Berth 构建源码 {#source}

适用于 Git 服务和 Git Worker。Berth 构建的是 workflow 测试过的提交，即使分支上已经有了新提交。

```yaml
name: Deploy
on:
  push:
    branches: [main]
concurrency: berth-production
jobs:
  test:
    runs-on: ubuntu-latest
    permissions: { contents: read }
    steps:
      - uses: actions/checkout@v4
      - run: make test
  deploy:
    needs: test
    runs-on: ubuntu-latest
    permissions: { id-token: write }
    steps:
      - uses: evumi/berth-deploy@v1
        with:
          panel: https://berth.example.com
          org: org_example
          service: svc_example
          environment: env_example
```

`ref` 可以指定构建另一个提交。它只接受提交 SHA，不接受分支名或标签名。

## 手动回滚或重启 {#rollback}

再写一个 workflow，就可以在 Actions 页面点按钮运行：

```yaml
name: Roll back
on:
  workflow_dispatch:
    inputs:
      deployment:
        description: Deployment to return to (dep_...). Empty restarts the live version.
        required: false
concurrency: berth-production
jobs:
  rollback:
    runs-on: ubuntu-latest
    permissions: { id-token: write }
    steps:
      - uses: evumi/berth-deploy@v1
        with:
          panel: https://berth.example.com
          org: org_example
          service: svc_example
          environment: env_example
          rollback-to: ${{ inputs.deployment }}
          redeploy: ${{ inputs.deployment == '' }}
```

运行时要选信任里指定的分支。`berth deployment list --org org_example --service svc_example` 会打印部署 ID。

## 输入参数 {#inputs}

| 参数 | 默认值 | 作用 |
|---|---|---|
| `panel` | 必填 | 面板地址，HTTPS |
| `org`、`service`、`environment` | 必填 | ID，不是名称 |
| `token` | | 机器令牌。留空则用部署信任登录 |
| `static-dir` | | 要发布的目录 |
| `static-archive` | | 要发布的压缩包 |
| `image` | | `repository@sha256:...` |
| `ref` | 本次运行的提交 | Berth 构建的提交 SHA |
| `pull` | `false` | 重新拉取服务上配置的标签 |
| `redeploy` | `false` | 重新启动线上版本 |
| `rollback-to` | | 要回到的部署 ID |
| `message` | | 静态部署的备注 |
| `verify-revision` | `false` | 检查镜像的 revision 标签 |
| `wait` | `true` | 等待结果 |
| `timeout-minutes` | `30` | 等待多久，最多 360 |
| `on-approval` | `wait` | 设为 `detach` 时，遇到需要审批的发布就结束步骤 |
| `on-superseded` | `fail` | 设为 `ignore` 时，上线前被更新的部署取代也算通过 |

## 输出 {#outputs}

| 输出 | 值 |
|---|---|
| `deployment-id` | `dep_...` |
| `status` | `live`、`failed`、`cancelled`、`rolled_back`、`superseded`、`awaiting_approval`、`timed_out` 或 `unknown` |
| `url` | 服务地址 |
| `deployment-url` | 面板里的部署页面 |

给步骤设一个 `id`，后面就能使用这些值，例如做冒烟测试。没上线时步骤会失败，所以下面的检查只在新版本上线后运行：

```yaml
      - id: berth
        uses: evumi/berth-deploy@v1
        with:
          panel: https://berth.example.com
          org: org_example
          service: svc_example
          environment: env_example
      - run: curl --fail --silent --show-error "$URL/health"
        env:
          URL: ${{ steps.berth.outputs.url }}
```

## 各种情况下的行为 {#behavior}

- **部署失败**：步骤失败，并给出 Berth 的原因。旧版本继续服务，使用 recreate 策略的服务除外。
- **发布策略要求审批**：步骤会等待，并给出审批页面的链接。
- **取消 workflow**：部署也会取消，已经在切换流量的除外。
- **等待超时**：步骤失败，部署在 Berth 里继续进行。
- **面板重启**：Berth 会重新启动这次部署一次，步骤转而跟随新的部署。
- **发起部署时连接中断**：Action 不会重复发送请求。它会查找自己发起的部署并继续跟随；找不到就失败，并提示你去检查。

`concurrency` 要写在 workflow 顶层，不要写在部署 job 上。否则较旧提交的慢任务可能在新提交之后才部署。

## Pull request 与 fork {#pull-requests}

Action 拒绝在 pull request 事件中运行，所以 fork 的代码不会被部署。需要预览环境时，请在 Berth 里连接仓库；运行 fork 的代码之前会先请求审批。

`workflow_run` 只能配合机器令牌使用，并且只在同一仓库的 push 之后部署。使用部署信任时，请把测试和部署放在同一个 workflow 里，用 `needs` 连接。

## 常见问题 {#troubleshooting}

| 提示 | 处理办法 |
|---|---|
| `set token to a Berth machine token, or give the job "permissions: id-token: write"` | 给部署 job 加上这项权限，或传入 `token`。 |
| `The panel did not accept this workflow` | 日志里列出了 GitHub 提供的 job 信息，请把仓库 ID、ref 和环境与信任逐项对比。 |
| `this Berth panel cannot sign in GitHub workflows yet` | 把面板更新到 v0.5.21 或更新版本，或改用机器令牌。 |
| `this Berth panel cannot deploy an image by digest yet` | 更新面板，或改用 `pull: true`。 |
| `the panel has no such service for this sign-in` | 检查 `org` 和 `service`，并确认令牌属于该服务的项目。 |
| `the token needs the scope services:read` | 按上面的权限范围重新创建令牌，或设 `wait: false`。 |
| `Berth also deploys every push to this branch by itself` | 把生产部署改为手动，见[开始之前](#prepare)。 |
| `static-dir ... is not a directory` | 先在这个 job 里构建站点，或先下载它的 artifact。 |

## 其他平台 {#other}

这个 Action 只用于 GitHub。GitLab、Gitea 和 Forgejo 可以用 [`berth ci setup`](/docs/cli/ci) 生成使用 CLI 的流水线。在其他 CI 系统里，设好 `BERTH_PANEL` 和 `BERTH_TOKEN`，再运行 [`berth deploy --wait`](/docs/commands/deployment-create) 或 [`berth publish`](/docs/apps/static-sites)。

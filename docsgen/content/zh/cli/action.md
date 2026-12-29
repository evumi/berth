---
nav: GitHub Action
summary: 测试通过后，让 GitHub 自动部署到 Berth
---
# 用 GitHub Action 自动部署

配好以后，你只管推代码：GitHub 先跑测试，测试通过就通知 Berth 部署，等新版本上线后打一个绿勾。测试没过，或者部署失败，线上还是原来的版本，GitHub 上会显示红叉和原因。

```diagram:sequence
title: 从推送代码到上线
actors: 你 | GitHub | Berth 面板 | 你的服务器
你 -> GitHub: 推送代码
GitHub -> GitHub: 运行测试
GitHub -> Berth 面板: 测试通过，请求部署
Berth 面板 -> 你的服务器: 构建并启动新版本
你的服务器 --> Berth 面板: 健康检查通过
Berth 面板 -> 你的服务器: 把访问切到新版本
Berth 面板 --> GitHub: 已上线
GitHub --> 你: 显示绿勾
note: 测试没过就不会部署；部署失败时 GitHub 显示红叉和原因
```

最省事的办法是在项目目录里运行 [`berth ci setup`](/docs/cli/ci)，它会替你把下面的事都做完。想自己动手，或者想弄清楚每一步在做什么，就接着往下看。

## 三步配好 {#start}

这里以“代码在 GitHub，由 Berth 负责构建”的服务为例。如果你部署的是[静态网站](#static)或[自己打包的镜像](#image)，前两步一样，只有第三步的文件不同。

### 第一步：让 Berth 别再自己部署 {#step-1}

服务连着 GitHub 仓库时，Berth 默认一收到推送就部署，不会等测试。先把它关掉，不然每次推送会部署两遍：

```bash
berth service update --org org_example --service svc_example --production-deploy manual
```

命令里的 `org_...`、`svc_...`、`env_...` 是组织、服务和环境的 ID，可以这样查。环境请选 `production` 那个：

```bash
berth project list --org org_example
berth service list --org org_example --project prj_example
berth environment list --org org_example --project prj_example
```

### 第二步：告诉 Berth 信任哪个仓库 {#step-2}

这样 GitHub 来部署时，Berth 就认得它，你不用在 GitHub 里存任何密码。先查出仓库的数字 ID：

```bash
gh api repos/acme/web --jq .id
```

再把它填进来。下面的意思是：`acme/web` 仓库的 `main` 分支，可以部署这个服务。

```bash
berth service deploy-trust-create --org org_example --service svc_example --env env_example \
  --repository acme/web --repository-id 123456789 --ref refs/heads/main
```

这一步需要面板 v0.5.21 或更新的版本，并且 GitHub 能从公网访问你的面板。条件不满足的话，[改用令牌](#token)。

### 第三步：添加 workflow 文件 {#step-3}

在仓库里新建 `.github/workflows/deploy.yml`，粘贴下面的内容，然后改两处：把 `make test` 换成你的测试命令，把最后四行换成你自己的面板地址和 ID。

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

提交并推送到 `main`，打开 GitHub 的 Actions 页面就能看到它在跑。部署日志会直接显示在那里。

有两行最好别动：

- `id-token: write` 让 GitHub 能向 Berth 证明自己的身份，少了它就登录不了。
- `concurrency` 让多次推送排队部署。它要留在文件最外层，否则旧代码可能在新代码之后才部署上去。

## 部署静态网站 {#static}

网站由 GitHub 构建好，再把成品交给 Berth 发布。第三步的文件换成这个：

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

如果你的网站不是构建到 `dist` 目录，记得把三处 `dist` 都改掉。

发布前留意一下目录里有什么：除了 `.git` 这类文件，**里面的所有文件都会公开**，包括隐藏文件。不想发布的，写进该目录下的 `.berthignore`。单个文件不能超过 32 MiB，总共不能超过 256 MiB 或 20,000 个文件。

已经有现成的压缩包时，把 `static-dir` 换成 `static-archive`，支持 `.zip`、`.tar`、`.tar.gz` 和 `.tgz`。

## 部署自己打包的镜像 {#image}

GitHub 构建并推送镜像，Berth 运行的就是刚推上去的那一个。它认的是镜像的 digest，也就是内容的唯一指纹，所以就算 `latest` 后来指向了别的镜像，也不会部署错。需要面板 v0.5.21 或更新的版本。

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

有两点要先准备好：

- 服务在 Berth 里要已经设置成同一个镜像，比如 `ghcr.io/acme/web:latest`。Berth 不接受别的镜像仓库。
- 私有镜像要先在服务上保存拉取用的账号，否则 Berth 拉不下来。

`verify-revision: true` 是多一道保险：Berth 会检查镜像确实是用这次提交构建的。

如果你的流程只能推送 `latest` 这样的标签，拿不到 digest，就把 `image` 那行换成 `pull: true`，并删掉 `verify-revision`。

## 改用令牌登录 {#token}

面板版本较旧，或者用的是 GitHub Enterprise Server 时，用令牌代替第二步。请组织所有者创建一个：

```bash
berth org machine-token-create --org org_example --project prj_example --name ci-deploy \
  --role eng --scopes deploy,services:read,logs:read --expires-in-days 90
```

令牌只显示一次。把它存到 GitHub 仓库的 Settings → Secrets and variables → Actions，名字叫 `BERTH_TOKEN`，然后在 workflow 的 `with` 下面加一行：

```yaml
          token: ${{ secrets.BERTH_TOKEN }}
```

令牌能部署这个项目里的所有服务，90 天后过期，记得到期前换新的。

## 加一个回滚按钮 {#rollback}

再建一个文件 `.github/workflows/rollback.yml`。之后在 Actions 页面点 Run workflow，填上想回到的部署 ID 就行；什么都不填，则重启当前版本。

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

部署 ID 在面板的部署记录里能看到，也可以运行 `berth deployment list --org org_example --service svc_example`。

## 上线后再检查一下 {#after}

想在部署成功后自动访问一次网站，确认它真的正常，可以这样写：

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

没有上线时，部署这一步会失败，后面的检查也就不会运行。

## 你可能想知道 {#faq}

### 部署失败会影响线上吗？ {#faq-failure}

一般不会，旧版本会继续运行。例外是发布策略设为 recreate 的服务：它要先停旧版本再启动新版本。

### 在 GitHub 上取消了，部署会停吗？ {#faq-cancel}

会一起取消。但如果 Berth 已经开始把访问切到新版本，就会让它做完。

### 等太久会怎样？ {#faq-timeout}

默认最多等 30 分钟，超时后这一步显示失败，但 Berth 会继续部署，可以去面板看结果。构建比较慢的话，用 `timeout-minutes` 调长。

### 发布需要审批怎么办？ {#faq-approval}

步骤会停下来等，并给出审批页面的链接。不想让它一直等，就设 `on-approval: detach`。

### 别人提的 pull request 会被部署吗？ {#faq-fork}

不会。这个 Action 在 pull request 里会直接拒绝运行。想预览 PR，请在 Berth 里连接仓库，用它的预览环境。

### 一次能部署多个服务吗？ {#faq-many}

一个步骤部署一个服务。有几个服务就写几个步骤，Compose 应用也一样。

### 不用 GitHub 可以吗？ {#faq-other}

GitLab、Gitea 和 Forgejo 请用 [`berth ci setup`](/docs/cli/ci)。其他 CI 里，设好 `BERTH_PANEL` 和 `BERTH_TOKEN` 两个变量，再运行 [`berth deploy --wait`](/docs/commands/deployment-create) 就行。

## 报错了怎么办 {#troubleshooting}

| 看到这句 | 这样处理 |
|---|---|
| `give the job "permissions: id-token: write"` | 部署的 job 少了 `id-token: write`，参照第三步补上。 |
| `The panel did not accept this workflow` | Berth 不认识这个仓库或分支。日志里列出了 GitHub 报上来的信息，和第二步填的对比一下。 |
| `this Berth panel cannot sign in GitHub workflows yet` | 面板版本太旧。更新面板，或[改用令牌](#token)。 |
| `this Berth panel cannot deploy an image by digest yet` | 面板版本太旧。更新面板，或改用 `pull: true`。 |
| `the panel has no such service for this sign-in` | 组织或服务的 ID 填错了，或者令牌属于另一个项目。 |
| `the token needs the scope services:read` | 令牌权限不够，按[上面的命令](#token)重新创建一个。 |
| `Berth also deploys every push to this branch by itself` | 忘了做[第一步](#step-1)，现在每次推送会部署两遍。 |
| `is not a directory. Did the build step run in this job` | 找不到要发布的目录。检查构建输出到了哪里，路径有没有写对。 |

## 全部参数 {#inputs}

平时用不到这么多，需要时再来查。前四个必填；`static-dir` 到 `rollback-to` 这几项最多写一个，都不写就由 Berth 构建当前提交。

| 参数 | 不写时 | 作用 |
|---|---|---|
| `panel` | 必填 | 面板地址，以 `https://` 开头 |
| `org` | 必填 | 组织 ID |
| `service` | 必填 | 服务 ID |
| `environment` | 必填 | 环境 ID |
| `token` | 免密码登录 | 机器令牌 |
| `static-dir` | | 要发布的目录 |
| `static-archive` | | 要发布的压缩包 |
| `image` | | 要运行的镜像，写成 `镜像名@sha256:...` |
| `ref` | 当前提交 | 让 Berth 构建另一个提交，填提交 SHA，不能填分支名 |
| `pull` | `false` | 重新拉取服务上设置的镜像 |
| `redeploy` | `false` | 重启当前版本 |
| `rollback-to` | | 要回到的部署 ID |
| `message` | | 给静态网站的这次发布写句备注 |
| `verify-revision` | `false` | 检查镜像是不是用这次提交构建的 |
| `wait` | `true` | 是否等到部署结束 |
| `timeout-minutes` | `30` | 最多等几分钟，上限 360 |
| `on-approval` | `wait` | 需要审批时：`wait` 继续等，`detach` 不等 |
| `on-superseded` | `fail` | 还没上线就被更新的部署顶替时：`fail` 算失败，`ignore` 算通过 |

## 后续步骤能拿到的结果 {#outputs}

| 名称 | 内容 |
|---|---|
| `url` | 网站地址 |
| `status` | 部署结果，成功时是 `live` |
| `deployment-id` | 部署 ID |
| `deployment-url` | 面板里这次部署的页面 |

用法见[上线后再检查一下](#after)。

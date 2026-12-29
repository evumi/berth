---
nav: GitHub Actions Runner
summary: 用自己的服务器跑 GitHub Actions：三步配好，需要 Docker 时怎么办，任务会在哪里运行，以及怎么排查一直排队的任务
---
# 用自己的服务器跑 GitHub Actions

GitHub Actions 的任务默认在 GitHub 的机器上运行，私有仓库超出免费额度要付费。你也可以让它们在自己的服务器上跑，只要在工作流里改一行 `runs-on`。

每个任务都在全新的环境里运行，跑完就删，不会影响同一台服务器上的网站。

```diagram:sequence
title: 推送代码之后
actors: GitHub | Berth 面板 | 你的服务器
GitHub -> Berth 面板: 有一个测试任务
Berth 面板 -> Berth 面板: 检查标签和仓库是否允许
Berth 面板 -> 你的服务器: 启动一个临时环境
你的服务器 -> GitHub: 领取任务并运行
你的服务器 --> GitHub: 结果和日志
note: 跑完后临时环境会删掉，结果和平时一样在 GitHub 上看
```

## 三步配好 {#setup}

### 1. 让 GitHub 通知 Berth {#github-app}

面板要有一个公网能访问的 HTTPS 域名。

- **还没有创建 GitHub App**：在**设置 → Git 配置**里创建时，打开**同时启用 GitHub Actions 自托管 Runner**。
- **已经有了**：到 GitHub 的 App 设置里，给仓库权限加上 **Administration（读写）**，确认 **Actions** 至少是只读，并勾选 **Workflow job** 事件。GitHub 会要求安装了它的账号重新确认权限。

然后把 App 安装到你的账号，并连接到当前组织。

### 2. 选一台服务器来跑 {#capacity}

在**节点**里打开那台服务器的菜单，点**配置 Runner 与成本层级**，打开**允许运行 GitHub Actions Runner**。

这台服务器要用 Docker，并且装了 gVisor。gVisor 会把任务和你的网站隔开。

### 3. 新建 Profile，改工作流 {#profiles}

Profile 决定哪些任务由 Berth 来跑。组织所有者在**设置 → Git 配置 → GitHub Runner** 里点**新建 Profile**，匹配标签填 `self-hosted, berth`，其他用默认值就行。

然后在仓库的工作流里写上同样的标签：

```yaml
name: CI
on: [push, pull_request]

jobs:
  test:
    # 普通任务
    runs-on: [self-hosted, berth]
    steps:
      - uses: actions/checkout@v4
      - uses: actions/setup-node@v4
        with:
          node-version: 22
      - run: npm ci && npm test

  docker-test:
    # 需要 Docker 的任务，见下一节
    runs-on: [self-hosted, berth, docker]
    steps:
      - uses: actions/checkout@v4
      - run: docker compose up --abort-on-container-exit
```

这个环境比 GitHub 的干净，Node、Go、Python 这些没有预装，要像上面那样用 `setup-node` 这类步骤安装。

推送后，在同一页的**最近 Runner 作业**里能看到它在哪里运行。

```diagram:runner-console-preview
设置 -> Git 配置 -> GitHub Actions 自托管 Runner
- Runner 路由配置：default-ci（sandbox，self-hosted/berth）、docker-ci（vm，Docker，云池回退）
- 最近 Runner 作业：免费静态节点 ($0) 21s · 整点复用云机 ($0 增量) 12s · 弹性云 VM 16s
- 节点计算角色：Runner + Tier 0 免费优先（gVisor）与专用 CI 机配置
```

## 需要 Docker 怎么办 {#docker}

普通服务器上的临时环境里没有 Docker，因为给它 Docker 就等于给它整台服务器。需要 `docker build`、Compose 或 Testcontainers 时，有两个选择：

| 做法 | 适合 |
|---|---|
| 用一台空闲的服务器专门跑 CI | 手里有闲置的机器，不想多花钱 |
| 自动开云主机，用完就删 | 用得不多，或者需要更大的机器 |

**专用服务器**：先给这台机器的 `berth-agent` 加上启动参数 `--allow-dedicated-ci-runner`，再在**配置 Runner 与成本层级**里勾选**标记为专用 CI 节点**。它不能同时跑网站，也不能当访问入口。

**云主机**：在[云算力](/docs/platform/cloud-compute)里建一个“独立 GitHub Runner VM”的机器池，然后在 Profile 里选它。

再新建一个 Profile，标签填 `self-hosted, berth, docker`，打开**需要完整 Docker**。

## 任务会在哪里运行 {#tiers}

执行模式是“自动”时，Berth 从最省钱的开始试：

```diagram:runner-tiers-flow
收到任务，先检查仓库是否允许，然后依次尝试：
  1. 你的服务器（不花钱）：不需要 Docker 的任务，和网站互相隔离
  2. 专用 CI 服务器（不花钱）：有的话，需要 Docker 的任务也能跑
  3. 已经付过钱的云主机（不再加钱）：按小时计费，这个小时还没用完就接着用
  4. 新开一台云主机（按用量付费）：前面都不行时才开，用完自动删除
```

都没有空位时，任务会排队等着。

想固定在某一种上，把 Profile 的执行模式改成沙箱、专用 CI 节点或云 VM。

## 让构建更快 {#cache-proxy}

`actions/cache` 可以直接用，不用改。缓存保存在你的面板里，不走 GitHub。

- 每个仓库的缓存互相分开。
- 7 天没用到会清理，总共最多 10 GiB。
- PR 和公开仓库的任务只能读缓存，不能写，防止有人往里面放恶意内容。

## 公开仓库和外部 PR {#security}

默认只接受私有仓库的任务，**Fork 来的 PR 一律拒绝**。

别人提交的 PR 可以修改工作流，相当于能在你的服务器上运行任何代码。除非完全清楚风险，不要打开**允许 Fork Pull Request**。

其他保护：

- 普通服务器上的任务用 gVisor 隔离，不用 root 运行，碰不到服务器的文件和 Docker。
- 每个任务用一次性的凭证向 GitHub 注册，用完就失效。
- 云主机只给同一个组织的私有仓库复用，PR 的任务不会复用，每次用完都会清空。

## 任务一直排队怎么办 {#troubleshooting}

| 现象 | 怎么办 |
|---|---|
| Berth 里看不到这个任务 | 检查 GitHub App 有没有勾选 Workflow job 事件，以及 `runs-on` 有没有包含 Profile 的全部标签 |
| 状态是“排队中” | 没有能跑它的机器：检查服务器在不在线、有没有打开 Runner、CPU 架构对不对、内存够不够 |
| 状态是“已拒绝” | 公开仓库或 Fork 的 PR，默认不允许 |
| 提示找不到 `docker` | 见[需要 Docker 怎么办](#docker) |
| 跑到一半被停掉 | 超过了 Profile 里的超时时间，默认 60 分钟，最长 6 小时 |

## 命令行 {#cli}

```bash
berth node update --node nod_example --runner=true

berth runner profile-create --name default-ci --match-labels self-hosted,berth
berth runner profile-create --name docker-ci --match-labels self-hosted,berth,docker \
  --require-docker=true --pool-ids mpl_example

berth runner job-list --status running
berth runner job-cancel --job rjb_example
```

全部参数见 [runner profile-create](/docs/commands/runner-profile-create)。

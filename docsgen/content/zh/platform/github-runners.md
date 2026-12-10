---
nav: GitHub Actions Runner
summary: 成本优先的 GitHub Actions 自托管 Runner 平台，支持免费静态 gVisor 沙箱、专用 CI 机、按小时暖机复用、弹性云 VM 与持久化缓存代理
---
# GitHub Actions 自托管 Runner

Berth 可以把你现有的静态服务器与弹性云机器池统一变成**成本优先的 GitHub Actions 自托管 Runner 平台**。当 GitHub 推送 `workflow_job` Webhook 时，Berth 会匹配组织下的 Runner Profile、通过 GitHub API 签发一次性 JIT Runner 配置，并自动选择满足隔离与 Docker 要求的最低成本算力层级执行作业。

## 成本优先调度层级 {#tiers}

在创建任何按量付费云机器之前，Berth 始终优先消耗已有的免费算力：

```diagram:runner-tiers-flow
GitHub workflow_job Webhook -> 安全策略校验（默认拒绝公开/Fork PR）-> 签发一次性 JIT Config
  1. Tier 0a（$0）       : static_free / sandbox       — 共享静态节点，gVisor (runsc)，非 root，无 docker.sock
  2. Tier 0b（$0）       : static_free / dedicated_ci  — 专用免费静态 CI 机（worker=false, ingress=false），原生 Docker
  3. Tier 1（$0 增量）   : hourly_reuse / vm           — 按小时云已付整点内的暖机复用，作业间彻底清理工作区与 Docker
  4. Tier 2（按需弹性）  : elastic_vm / elastic_node   — 全新 Spot/按需云 VM，空闲或作业结束自动回收
```

| 层级与模式 | 边际成本 | 隔离边界与适用场景 |
|---|---|---|
| **Tier 0a** · `static_free`（`sandbox`） | **$0** | 共享静态节点上的 gVisor（`runsc`）一次性容器，非 root、`CapDrop: ALL`、无 `docker.sock`。适合 Go / Node / Python / Rust / Java 与单测。 |
| **Tier 0b** · `static_free`（`dedicated_ci`） | **$0** | 专用免费静态 CI 机（`worker=false`、`ingress=false`），与生产业务物理隔离，可运行完整 Docker、Compose 与 Testcontainers。 |
| **Tier 1** · `hourly_reuse`（`vm`） | **已付小时内 $0 增量** | Vultr / Hetzner 等按小时云上启用 `same_org_hourly` 的暖机；仅限同组织私有非 Fork 仓库，每次作业后清空 `_work` 与 Docker 容器/卷。 |
| **Tier 2** · `elastic_vm` / `elastic_node` | 按秒或按小时计费 | 全新 Spot 或按需云 VM（`ephemeral_vm`），作业结束或空闲到期自动销毁。适合突发溢流、Docker 构建与 `amd64` / `arm64` 多架构 CI。 |

## 前置条件与 GitHub App 配置 {#github-app}

1. **配置面板公网 HTTPS 域名**：在 **设置 → 平台 → 访问域名** 为面板绑定公网 HTTPS 域名，确保 GitHub 能投递 `workflow_job` Webhook，且 Runner 能访问面板的引导与缓存代理接口。
2. **配置 GitHub App 权限与事件**：
   - **新建 GitHub App（一键启用）**：在 **设置 → Git 配置** 创建平台 GitHub App 前，打开**「同时启用 GitHub Actions 自托管 Runner（可选）」**开关，Berth 会自动在清单中附加 `Repository administration: Read & write` 权限与 `workflow_job` 事件。
   - **已有 GitHub App（补充权限）**：在 GitHub App 设置页补充授予 **Repository administration（Read & write）**（用于调用 `generate-jitconfig`）和 **Actions（Read）** 权限，并在 Webhook 事件中勾选 **`workflow_job`**。
3. **授权并连接到组织**：将 GitHub App 安装到目标账号/组织并勾选仓库，随后在 **设置 → Git 配置** 中连接到当前 Berth 组织。

## 准备静态节点与云机器池 {#capacity}

### 免费静态 gVisor Runner 节点（Tier 0a）

任意在线且已启用 gVisor（`runsc`）的 Docker 节点都可以在不影响在线服务的前提下运行 `$0` 成本的纯语言 CI 作业：

1. 进入 **节点**（`/o/<org>/nodes`），点击目标节点操作菜单中的 **配置 Runner 与成本层级**。
2. 开启 **允许运行 GitHub Actions Runner** 并保持 **成本层级 = 0**（也可使用命令 `berth node update --node <node-id> --runner true --cost-tier 0`）。

### 免费专用 CI 静态节点（Tier 0b，可选）

如果你有闲置的免费主机（如 Oracle Always-Free ARM 或空闲 VPS），希望无需开付费云 VM 就能跑完整 Docker CI：

1. 在该主机上启动 `berth-agent` 时传入 `--allow-dedicated-ci-runner`（若已安装 Sysbox 可选配 `--dedicated-ci-runtime=sysbox-runc`）。
2. 在 **节点 → 配置 Runner 与成本层级** 中勾选 **标记为专用 CI 节点（Dedicated CI）**（系统会自动关闭 `worker` 角色且拒绝 Ingress 节点，确保生产业务与 CI 完全物理隔离）。

### 备用弹性云机器池（Tier 1 / Tier 2，可选）

在 **设置 → 云算力**（`/o/<org>/settings/cloud`）添加云厂商凭据并创建 `standalone_runner`（完整原生 Docker VM）或 `berth_node`（弹性 gVisor 节点）机器池。详细配置见 [云算力与弹性机器](/docs/platform/cloud-compute)。

## Runner Profile 与 Workflow 接入 {#profiles}

组织 Owner 可在 **设置 → Git 配置 → GitHub Runner**（`/o/<org>/settings/git?section=runners`）创建路由 Profile：

```diagram:runner-console-preview
设置 -> Git 配置 -> GitHub Actions 自托管 Runner
- Runner 路由配置：default-ci（sandbox，self-hosted/berth）、docker-ci（vm，Docker，云池回退）
- 最近 Runner 作业：免费静态节点 ($0) 21s · 整点复用云机 ($0 增量) 12s · 弹性云 VM 16s
- 节点计算角色：Runner + Tier 0 免费优先（gVisor）与专用 CI 机配置
```

- **`match_labels`**：匹配规则；仅当 `workflow_job` 的 `runs-on` 包含这里列出的全部标签时才会命中（例如 `["self-hosted", "berth"]` 或 `["self-hosted", "berth", "docker"]`）。
- **`execution_mode`**：
  - `auto`（推荐）：无需 Docker 时优先走免费 gVisor 沙箱；需要 Docker 时自动路由到专用 CI 静态机或独立云 VM。
  - `sandbox`：仅在共享/弹性 Berth 节点以 gVisor 一次性容器运行（无 Docker 守护进程）。
  - `dedicated_ci`：仅调度到专用 CI 静态节点。
  - `vm`：仅调度到 `standalone_runner` 独立弹性云 VM（原生 Docker / Compose / Testcontainers）。
- **`pool_ids`**：回退使用的弹性云机器池列表（调度器始终按最低 `cost_tier` 排序尝试）。
- **资源与安全策略**：可配置 `arch`（`amd64` / `arm64` / 不限）、`cpu_milli`、`memory_mb`、`timeout_minutes`、`cache_enabled`、`allow_public_repos` 与 `allow_fork_prs`。

在仓库的 `.github/workflows/ci.yml` 中直接引用对应标签即可：

```yaml
name: CI
on: [push, pull_request]

jobs:
  unit-tests:
    # 命中纯语言 Profile（优先调度到 $0 免费静态节点 gVisor 沙箱）
    runs-on: [self-hosted, berth]
    steps:
      - uses: actions/checkout@v4
      - uses: actions/cache@v4
        with:
          path: ~/.cache/go-build
          key: go-${{ runner.os }}-${{ hashFiles('**/go.sum') }}
      - run: go test ./...

  integration-docker:
    # 命中 require_docker=true 的 Profile（专用 CI 机 -> 整点复用暖机 -> 弹性云 VM）
    runs-on: [self-hosted, berth, docker]
    steps:
      - uses: actions/checkout@v4
      - run: docker compose up --abort-on-container-exit
```

## 持久化 Actions 缓存代理 {#cache-proxy}

当 Runner Profile 开启 `cache_enabled: true` 时，Berth 会为每个作业自动注入短时效 HMAC 签名的 `ACTIONS_CACHE_URL` 与 `ACTIONS_RUNTIME_TOKEN`，指向面板内置缓存代理（`/api/v1/runner-cache/...`）：

- **租户与仓库级隔离**：缓存数据按 `(org_id, repo_id)` 严格分区，不同组织与仓库之间不可互通。
- **PR 与公开库只读保护**：PR 与公开仓库作业仅签发只读缓存令牌，防止缓存投毒。
- **重启持久化与容量上限**：通过磁盘原子写入的 `index.json` 在面板重启后保留缓存索引，并受 7 天 TTL 与 10 GiB LRU 空间上限保护。

## 安全边界 {#security}

- **共享节点强隔离**：共享静态与弹性 Berth 节点上的 Runner 容器严格运行在 gVisor（`runsc`）内，强制 `CapDrop: ALL`、`Privileged: false`、非 root（`uid=1001`），绝不挂载宿主机目录或容器引擎套接字。
- **默认拒绝公开仓库与 Fork PR**：Profile 默认 `allow_public_repos: false` 且 `allow_fork_prs: false`；即使开启公开仓库支持，外部 Fork PR 仍默认拦截，除非显式开启 `allow_fork_prs`。
- **一次性 JIT 注册**：每次作业动态签发单次有效的 GitHub `--jitconfig`，不留存长期注册的静态 Runner 令牌。
- **`same_org_hourly` 洗净复用**：仅对同一组织的私有非 Fork 仓库开放整点暖机复用，每次作业完成后自动清空工作目录与全部 Docker 容器/卷，并在进入下一个计费小时前 5 分钟强制销毁。

## CLI 命令参考 {#cli}

可通过 `berth` CLI 管理节点 Runner 角色、组织 Profile 与实时作业：

```bash
# 为静态节点开启免费 gVisor GitHub Actions Runner 角色
berth node update --node nod_example --runner true --cost-tier 0

# 创建纯语言与 Docker 两种 Runner Profile
berth runner profile-create \
  --org org_example \
  --name default-ci \
  --match-labels self-hosted,berth \
  --execution-mode auto \
  --cpu-milli 2000 \
  --memory-mb 4096

berth runner profile-create \
  --org org_example \
  --name docker-ci \
  --match-labels self-hosted,berth,docker \
  --execution-mode vm \
  --require-docker true \
  --pool-ids mpl_example

# 查看实时/历史 Runner 作业或取消卡住的作业
berth runner job-list --org org_example --status running
berth runner job-cancel --org org_example --job rjb_example
```

完整参数见 [runner profile-create](/docs/commands/runner-profile-create)、[runner profile-list](/docs/commands/runner-profile-list)、[runner profile-update](/docs/commands/runner-profile-update)、[runner job-list](/docs/commands/runner-job-list)、[runner job-cancel](/docs/commands/runner-job-cancel) 与 [node update](/docs/commands/node-update)。

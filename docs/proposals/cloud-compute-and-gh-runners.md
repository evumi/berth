# Berth 统一弹性算力与 GitHub Actions Runner 设计方案

> **状态**：Phase 1 + Phase 2 + 5 家云厂商驱动 + Web UI + CLI/MCP + 黄金镜像脚本 + 全部生产增强项（Cache Proxy 持久化/清盘、`min_instances` 暖池、无状态 Worker 自动扩机、弹性 Builder BuildKit 远程层缓存、UI 远端目录选择、云告警通知、GitHub App Manifest 可选开关）均已全部实现并入库。
> **相关文档**：[ARCHITECTURE.md](../ARCHITECTURE.md)、[API.md](../API.md)、[CLOUD-COMPUTE-SETUP.md](../CLOUD-COMPUTE-SETUP.md)、[AGENTS.md](../../AGENTS.md)

---

## 1. 整体架构：统一算力层 + 多业务复用

核心原则：**把“开机器、初始化、扩缩容、租约管理、空闲回收、孤儿清理、成本熔断”做成一层独立的平台级通用基础设施**；对下通过统一 `Provider` 接口屏蔽不同云厂商（GCP / Vultr / AWS / Hetzner / OCI / 自定义扩展），对上以统一的 **Pool + Lease（算力池 + 租约）** 服务所有业务。

```mermaid
flowchart TD
    subgraph Consumers["上层业务消费方（统一通过 Lease 申请算力）"]
        C1["Berth Builder\n(镜像构建自动扩容)"]
        C2["Berth Worker / Autoscale\n(无状态应用扩容)"]
        C3["GitHub Actions Runner\n(Phase 2 成本优先 CI)"]
        C4["Isolated Sandboxes\n(AI / 代码隔离沙箱)"]
        C5["未来扩展服务\n(GPU / 批处理 / 压测)"]
    end

    subgraph Core["统一主机生命周期引擎 (internal/panel/machines)"]
        PM["Pool Manager & Lease Scheduler\n(静态免费机优先 -> 弹性云兜底)"]
        SM["Machine Lifecycle State Machine\n(intent -> creating -> booting -> ready -> draining -> deleting)"]
        RC["Cloud Reconciler & Cost Guard\n(孤儿机对账 / 计费对齐 / TTL / 全局熔断)"]
        BS["Bootstrap Broker\n(3 分钟一次性 Token 换取凭据)"]
    end

    subgraph Providers["可插拔云驱动层 (internal/panel/cloudprov)"]
        P1["GCP Compute Engine\n(Spot / 按秒计费)"]
        P2["Vultr v2\n(Snapshot / 按小时对齐)"]
        P3["AWS EC2\n(SigV4 / Spot / 按秒)"]
        P4["Hetzner Cloud\n(ARM64 cax* / 按小时)"]
        P5["Oracle Cloud OCI\n(Flex / Always-Free ARM / 按秒)"]
    end

    subgraph Static["Tier 0：静态免费 / 闲置机器池 ($0 边际成本)"]
        S1["共享静态节点 (runner=true, gVisor 沙箱)"]
        S2["专用 CI 静态节点 (dedicated_ci=true, worker=false, ingress=false)"]
    end

    C1 --> PM
    C2 --> PM
    C3 --> PM
    C4 --> PM
    C5 --> PM

    PM -->|"优先消耗免费静态节点 ($0)"| Static
    PM -->|"容量不足 / 需完整独立 VM"| SM
    SM --> BS
    SM --> Providers
    RC --> Providers
    RC --> SM
```

### 为什么这样分层？
1. **不绑定任何云厂商**：任何云平台（甚至未来的 DigitalOcean / Proxmox / 私有云）只需实现 `cloudprov.Provider` 接口并注册进 `cloudprov.Registry`，零改动复用整个生命周期、租约、回收和 UI 体系。
2. **不绑定单一业务**：构建机、无状态 Worker、GitHub Actions Runner、AI 沙箱和未来算力业务共享同一套开机、引导、租约保活、排水关机与防烧钱逻辑。
3. **静态免费机与弹性云统一编排**：把用户已有的闲置/免费机器（GCP / Vultr / Oracle Always-Free ARM / 自有主机）标为 `cost_tier = 0`，云上弹性池标为更高 `cost_tier`，天然做到**先榨干免费机，不够再弹性开机**。

---

## 2. Phase 1：统一多云主机生命周期引擎

### 2.1 可插拔 `Provider` 驱动层（`internal/panel/cloudprov`）

统一接口定义在 [internal/panel/cloudprov/provider.go](../../internal/panel/cloudprov/provider.go)，所有内置驱动均采用**纯 Go REST + 标准库加密签名**（不依赖外部 CLI、不引入重型云 SDK、严守 Hard Rule 1）：

```go
type Provider interface {
    Kind() core.CloudProviderKind
    Capabilities() Capabilities
    Validate(ctx context.Context) error
    CreateInstance(ctx context.Context, req CreateInstanceRequest) (Instance, error)
    GetInstance(ctx context.Context, providerInstanceID string) (Instance, error)
    ListInstances(ctx context.Context, labels map[string]string) ([]Instance, error)
    DeleteInstance(ctx context.Context, providerInstanceID string) error
    ListRegions(ctx context.Context) ([]RegionOption, error)
    ListInstanceTypes(ctx context.Context, region string) ([]InstanceTypeOption, error)
}
```

#### 已内置 5 家云厂商驱动（`internal/panel/cloudprov/builtin`）

| Kind | 驱动包 | 认证方式 | 计费粒度 | Spot / 抢占式 | 核心特性与省钱建议 |
|---|---|---|---|---|---|
| `gcp` | `cloudprov/gcp` | Service Account RSA-RS256 OAuth2 JWT | **按秒** (`second`) | 支持 | 优先 Spot VM + Golden Image，空闲满 `idle_ttl` 即销毁 |
| `vultr` | `cloudprov/vultr` | API Key Bearer | **按小时** (`hour`) | 否 | Snapshot 极速启动 + `same_org_hourly` 整点内洗净复用，距整点前 5 分钟自动销毁 |
| `aws` | `cloudprov/aws` | EC2 Query API 纯 Go AWS SigV4 | **按秒** (`second`) | 支持 | 支持 `c7g`/`t4g` ARM64 与 x86_64 Spot 实例 + AMI |
| `hetzner` | `cloudprov/hetzner` | Cloud REST v1 Bearer + Label Selector | **按小时** (`hour`) | 否 | 高性价比 ARM64 (`cax*`) + 按小时整点对齐回收 |
| `oci` | `cloudprov/oci` | 纯 Go RSA-SHA256 HTTP Request Signatures v1 | **按秒** (`second`) | 支持 | 原生支持 `.Flex` `shapeConfig`（适配 Oracle Always-Free 4C24G `VM.Standard.A1.Flex`） |

> **凭据安全（Hard Rule 3）**：云凭据使用 `secrets.Box.SealSystemSecret`（`purpose = "cloud-provider"`）加密入库，任何 list/write API 仅返回 `credentials_last4`，日志与报错绝不泄露密文或明文。

---

### 2.2 两种引导模式与零明文密钥 `BootstrapBroker`

| Bootstrap 模式 | 适用场景 | 是否加入 Headscale Mesh | 安全隔离边界 |
|---|---|---|---|
| **`berth_node`** | Berth Builder、无状态 Worker、Sandbox、轻量 gVisor Runner | 是 | 以 `ephemeral=true` 节点注册；调度器硬禁有状态 Volume / 数据库 / DuckDB 落到此节点 |
| **`standalone_runner`** | 需原生 Docker / `docker compose` / Testcontainers 的 GitHub Actions Runner | **否（绝不进 Mesh）** | 不安装 `berth-agent`，无 Panel mTLS 证书，无法触碰业务网络与私有 Registry |

#### 零明文 Cloud-Init 引导链路（[bootstrap.go](../../internal/panel/machines/bootstrap.go)）
1. 创建 VM 前，Panel 生成一个 **3 分钟有效、仅可消费 1 次** 的 `bootstrap_token`（数据库仅存 SHA-256 哈希）。
2. `user_data` 仅写入 Panel HTTPS 地址与该一次性 `bootstrap_token`，绝不写入任何云凭据、`join_token` 或 GitHub JIT Config。
3. VM 启动后调用 `POST /api/v1/internal/bootstrap/exchange`（响应强制 `Cache-Control: no-store`）：
   - `berth_node`：消费 token 后换取预绑定角色/成本层级的 `join_token`，走自动注册；
   - `standalone_runner`：消费 token 后换取每机独立 `runner_token` 与首个作业的 `encoded_jit_config`（及可选的 Actions Cache Proxy 令牌）。
4. 黄金镜像加速：提供 [prepare-berth-node.sh](../../scripts/golden-image/prepare-berth-node.sh) 和 [prepare-standalone-runner.sh](../../scripts/golden-image/prepare-standalone-runner.sh)，预装 Docker、gVisor `runsc`、Tailscale 或 GitHub Actions Runner，冷启动从 2–4 分钟压缩到约 20–40 秒；未配置快照时也可回退裸 Ubuntu 镜像自动安装。

---

### 2.3 统一生命周期状态机、租约与防失控保险

```mermaid
stateDiagram-v2
    [*] --> intent : 1. Intent-First 先落库
    intent --> creating : 2. 调用 Provider.CreateInstance
    creating --> booting : 3. 拿到 provider_instance_id
    creating --> failed : API 错误 / 配额拒绝
    booting --> ready : 4. Bootstrap 完成并就绪
    booting --> deleting : 超过 boot_timeout 未上线
    ready --> ready : Lease 申请 / 续期 / 释放
    ready --> draining : 空闲回收 / 整点前 5 分钟 / 达 max_lifetime / 人工排水
    draining --> deleting : 确认零租约并移除 Node
    deleting --> deleted : Provider.DeleteInstance 幂等删除
    failed --> deleting : 清理可能残留的云端实例
    deleted --> [*]
```

#### 四道防失控 / 防烧钱机制（[reconciler.go](../../internal/panel/machines/reconciler.go)）
1. **Intent-First + 统一云标签**：所有云实例携带 `berth-panel=<panel_id>`、`berth-machine=<mch_id>`、`berth-pool=<pool_id>`。
2. **后台 Cloud Reconciler 周期巡检**：
   - 清理过期 Lease；
   - 强杀超 `boot_timeout` 仍未就绪的卡死 VM；
   - 强制回收超过 `max_lifetime` 的长寿 VM；
   - 按 `billing_unit` 回收空闲机（`second` 按 `idle_ttl_seconds`；`hour` 对齐至下个整点前 5 分钟）；
   - 按 `berth-panel` 标签全量拉取云端实例，销毁 DB 无记录或已终止的**孤儿 VM**。
3. **三级数量与速率上限**：Pool 级 `max_instances` + Provider 级 `max_instances` + Provider 级 `max_creates_per_hour`。
4. **全局 Kill Switch（紧急熔断开关）**：持久化在 `system_settings`（`cloud_compute.kill_switch`），面板 UI 一键暂停所有云扩容，并支持二次确认后“暂停并销毁全部弹性云机”（不影响静态自有节点）。

---

## 3. Phase 2：成本优先 GitHub Actions Runner 平台

### 3.1 四档成本优先调度（Cost-First Placement）

| 优先级 | 执行档位 (`tier_used` / `execution_mode`) | 边际成本 | 启动延迟 | 隔离与适用场景 |
|---|---|---|---|---|
| **Tier 0a** | `static_free` / `sandbox`（共享静态节点 `runner=true`） | **\$0** | **1–3s** | 强制 gVisor `runsc` + `BERTH-SBX-FWD/IN` 防火墙、非 root `1000:1000`、`CapDrop: ALL`、无 `docker.sock`、无宿主机挂载（Hard Rule 6）。适合 Go/Node/Python/Rust/Java/单测/Lint |
| **Tier 0b** | `static_free` / `dedicated_ci`（专用 CI 静态机 `dedicated_ci=true`） | **\$0** | **2–5s** | 强制校验 `worker=false && ingress=false`，且 Agent 必须显式启用 `--allow-dedicated-ci-runner`。适合在闲置自有免费机上跑完整 Docker/Compose/Testcontainers |
| **Tier 1** | `hourly_reuse`（按小时云机 `same_org_hourly` 热复用） | **\$0 增量**（已付费小时内） | **2–5s** | 严格绑定**单一 Org 的私有非 Fork 仓库**；每次作业后彻底清空 `_work` 并强清全部 Docker 容器与卷；距下一计费整点前 5 分钟自动销毁 |
| **Tier 2** | `elastic_vm`（新开 `standalone_runner` 独立云 VM） | Spot / 按需 | **25–45s** | 完整原生 Docker/Compose/Testcontainers，独立整机隔离，绝不进生产 Mesh；`ephemeral_vm` 跑完即毁 |

### 3.2 GitHub Webhook 与端到端执行时序

```mermaid
sequenceDiagram
    participant GH as GitHub Actions
    participant Panel as Berth Panel (ghrunner)
    participant Mach as Machines Engine
    participant Static as Tier 0 免费静态节点 (berth-agent)
    participant Cloud as Tier 1/2 独立云 VM

    GH->>Panel: Webhook: workflow_job (queued, labels)
    Panel->>Panel: 校验 Org 归属 / 拦截公仓与 Fork PR (Hard Rule 7)
    Panel->>Panel: 匹配 RunnerProfile (labels / arch / require_docker)
    Panel->>GH: POST generate-jitconfig (签发一次性 JIT Config)
    GH-->>Panel: encoded_jit_config (仅内存临时持有)

    alt Tier 0a/0b 免费静态节点满足隔离与并发要求
        Panel->>Static: gRPC mTLS: RunEphemeralRunner (JIT 走 env, 不走 argv)
        Static->>GH: gVisor 沙箱或专用 CI 容器执行 Job
        Static-->>Panel: 退出并彻底销毁容器
    else 命中 Tier 1 same_org_hourly 热机 或 Tier 2 新开独立 VM
        Panel->>Mach: Acquire(Consumer="github_runner", ReusePolicy)
        Mach->>Cloud: 下发/拉取一次性 JIT Config (通过 HTTPS bootstrap/claim)
        Cloud->>GH: 启动一次性 actions/runner 执行完整 Docker/CI
        Cloud-->>Panel: POST /internal/runner/complete (洗净复用或销毁 VM)
    end
```

### 3.3 安全红线（AGENTS.md Hard Rules 1–7）核对

| Hard Rule | 落地保障 |
|---|---|
| **1. 禁拼 Shell 字符串** | 5 个云驱动全为纯 Go HTTP Client；Agent 走 Moby Go Client API；JIT Config 走容器环境变量与 HTTPS JSON，绝不走命令行参数 |
| **2. 所有租户查询 Org 隔离** | `runner_profiles`、`runner_jobs` 严格通过 `store.Org(orgID)` 访问并覆盖反射跨租户测试；`cloud_providers` / `machine_pools` / `machines` 归 `store.System()` |
| **3. 密钥默认隐藏** | 云凭据 `secrets.Box.SealSystemSecret` 密封仅返 `last4`；`bootstrap_token` 仅存 SHA-256 哈希；交换接口返回 `Cache-Control: no-store` |
| **4. 构建密钥不作 Build Arg** | 弹性 Builder 完全沿用 BuildKit Secret Mounts |
| **5. Agent 日志脱敏** | Runner 输出经现有 `redact.Stream` 脱敏，不泄露 JIT Token 或敏感变量 |
| **6. 禁 Docker Socket / 宿主机挂载 / 特权容器** | 共享节点 Runner 强制 `runsc`、`CapDrop: ALL`、`Privileged: false`、零 `docker.sock` 与宿主机挂载；需要原生 Docker 强制落专用 CI 机或独立 VM |
| **7. Fork PR 不自动跑可信设施** | `allow_public_repos=false`、`allow_fork_prs=false` 为默认值；开启公仓仍 fail-closed 校验 `IsWorkflowRunFromFork`；PR/公仓缓存令牌强制只读 |

---

## 4. 数据库表、代码模块与 REST API 总览

### 4.1 核心数据库表（Migration `0117` — SQLite & PostgreSQL 双写）
- **平台系统表（`store.System()`）**：`cloud_providers`、`machine_pools`、`machine_instances`、`machine_leases`，及 `nodes` / `join_tokens` 新增 `runner`、`dedicated_ci`、`ephemeral`、`machine_id`、`cost_tier` 字段。
- **组织租户表（`store.Org(orgID)`）**：`runner_profiles`、`runner_jobs`。

### 4.2 代码模块索引

| 模块路径 | 职责 |
|---|---|
| `internal/core/{machines,ghrunner,types}.go` | 核心数据结构、Provider 类型、节点计算角色扩展 |
| `internal/panel/store/{machines,ghrunner}.go` & `sqlite/{machines,ghrunner}.go` | System/Org 存储契约、SQLite/PG 实现、0117 迁移与跨租户测试 |
| `internal/panel/cloudprov/{gcp,vultr,aws,hetzner,oci,fake,builtin}` | 统一云驱动接口与 5 家内置纯 Go 云驱动 |
| `internal/panel/machines/{manager,bootstrap,reconciler,builder_scaler}.go` | 状态机、Lease、零密钥 Bootstrap、计费对齐回收、孤儿清理、Builder 自动扩容 |
| `internal/panel/scheduler/` & `internal/panel/deploy/machines_scale.go` | 成本优先调度、有状态禁落弹性机、节点排空与 Builder 扩容钩子 |
| `internal/panel/github/{actions,webhook}.go` & `internal/panel/ghrunner/{manager,cacheproxy}.go` | `workflow_job` Webhook、JIT 签发、四档调度、60s 对账、Actions Cache Proxy |
| `proto/agent/v1/agent.proto` & `internal/agent/docker/runner.go` | Agent Ephemeral Runner 执行器（gVisor 沙箱 & 专用 CI 模式） |
| `internal/panel/api/cloud_machines.go` & `cmd/berth-panel/cloud_compute.go` | 平台管理 API、组织 Runner API、内部引导/缓存 API 及 Panel 启动装配 |
| `web/src/components/{cloud-compute-settings,github-runners}.tsx` & `web/src/routes/o.$org.nodes.tsx` | 平台云算力页、节点 Runner/CostTier 配置、组织 GitHub Runner 配置与作业监控 UI |
| `scripts/golden-image/prepare-{berth-node,standalone-runner}.sh` | 黄金镜像一键制作脚本 |

### 4.3 REST API 路由汇总（详参 [docs/API.md](../API.md)）
- **平台管理员**：
  - `GET / POST / PATCH / DELETE /api/v1/platform/cloud-providers`、`POST .../validate`、`GET .../regions`、`GET .../instance-types`
  - `GET / POST / PATCH / DELETE /api/v1/platform/machine-pools`
  - `GET / POST / DELETE /api/v1/platform/machines`、`POST .../drain`
  - `GET / PUT /api/v1/platform/machines/kill-switch`
  - `PATCH /api/v1/nodes/{node}`（支持 `runner`、`dedicated_ci`、`cost_tier`）
- **组织级**：
  - `GET / POST / PATCH / DELETE /api/v1/orgs/{org}/runner-profiles`
  - `GET /api/v1/orgs/{org}/runner-jobs`、`POST .../cancel`
- **内部机密交换与执行回调**：
  - `POST /api/v1/internal/bootstrap/exchange`（3 分钟单次 `bootstrap_token`，`Cache-Control: no-store`）
  - `POST /api/v1/internal/runner/claim`、`POST /api/v1/internal/runner/complete`（Bearer `runner_token`）
  - `GET / POST / PATCH /api/v1/internal/runner/cache/*`（HMAC 签名缓存代理）

---

## 5. 实现状态核对与后续可选增强项

### 已全部完成（生产闭环）
- [x] **M1 多云底座**：双引擎迁移 `0117`、`cloudprov` 抽象 + 5 家纯 Go 云驱动（GCP / Vultr / AWS / Hetzner / OCI）、`machines` 生命周期/租约/零密钥 Bootstrap/Reconciler（含 `min_instances` 主动暖池、孤儿清理、按秒/按小时计费对齐）/Kill Switch、连续建机失败与孤儿机清理接入 `notify.Notifier.CloudAlert` 告警通道、平台管理 REST API。
- [x] **M2 调度与弹性联动**：`Node` & `JoinToken` 计算角色扩展、调度器 `CostTier` 免费优先与有状态服务禁落弹性机守卫、Builder 缺节点与无状态服务缺 Worker 均自动弹性扩容、`AllLiveInstances` 保护在役弹性 Worker 不被空闲回收、弹性 Builder 自动启用基于 Panel Registry 的 BuildKit 远程层缓存（按 `org/service/production|preview-<env>` 严格隔离）。
- [x] **M3 GitHub Actions Runner 平台**：GitHub `workflow_job` Webhook + `generate-jitconfig`、GitHub App Manifest 创建页可选 `enable_runners` 开关、Agent `RunEphemeralRunner`（gVisor 沙箱 + `dedicated_ci` 专用机）、`standalone_runner` 独立云 VM（含 `same_org_hourly` 洗净复用与整点前 5 分钟回收）、60s 作业对账、持久化 Actions Cache Proxy（`index.json` 原子持久化 + 7 天 TTL + 10 GiB LRU 自动清盘 + 启动孤儿清理）、组织 Runner REST API。
- [x] **M4 控制台、CLI/MCP 与文档**：Web 控制台完整 UI（4 语言 i18n + 云端区域/规格目录拉取联动）、23 条 `berth cloud` / `berth runner` CLI & MCP 命令（凭据写入标记 `secretInputs` 阻断 MCP 泄露，与 `bearerScopes` 双向一致校验）、黄金镜像脚本、[CLOUD-COMPUTE-SETUP.md](../CLOUD-COMPUTE-SETUP.md) / [ARCHITECTURE.md](../ARCHITECTURE.md) / [API.md](../API.md) 文档同步。

### 唯一待线下实操项
- **真实云账号实机冒烟**：所有 5 家云厂商驱动、状态机、缓存、CLI/MCP、Web UI 均已通过本地 Stub/Fake 与 `-race` 自动化测试；在真实部署环境中填入 GCP / Vultr / AWS / Hetzner / OCI 凭据后点击「校验连通性」与「手动开一台」即可完成真机验证。

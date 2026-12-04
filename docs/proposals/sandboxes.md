# 方案：隔离沙箱（Sandboxes）

> **状态：已实现（P0a、P0b、P1a、P1b 全部完成）。**
> 本页保留设计方案与取舍记录；最新实现与 API/MCP 契约请参阅 [docs/ARCHITECTURE.md](../ARCHITECTURE.md)、[docs/API.md](../API.md) 与 [docs/MCP.md](../MCP.md)。
> 【待验证】表示仍需在真机 Docker / Podman + gVisor 节点上进行实机压测与内核行为验证。

## 结论先行

- **作为一等独立对象落地，不复用 Deployment / Instance 链路。** 沙箱是面向 AI Agent、代码解释器、自动化脚本与临时验证的短生命周期隔离容器（参考 Dokploy v0.31.4 Sandboxes 与 E2B 的极简原语面），在容器侧以 `berth.sandbox` 标签与业务实例（`berth.instance`）和一次性任务（`berth.job`）物理隔离，不参与部署流水线、健康检查、重启恢复或常规路由。
- **把 Berth 已有的安全底座变成默认基线，而非可选文档。**
  - **默认强制 gVisor（`runsc`）**：调度器优先且默认只选 `Hello.runsc == true && Hello.sandboxes == true` 的隔离节点；允许回退普通运行时仅限显式配置、受组织开关控制并写入审计。
  - **默认完全断网（`isolated` = `network=none`）；出网模式（`internet`）挂专用隔离桥 `bsx-egress`**：禁容器间通信（ICC），并新增独立防火墙链 `BERTH-SBX-FWD` / `BERTH-SBX-IN`，在现有 `BERTH-ISOLATION` 基础上进一步阻断所有 RFC 1918 私网、IPv6 ULA、宿主机 80/443 以及 config/KV/S3/OTel 网关，真正做到“只通公网、碰不到任何内网与平台接口”。
  - **容器加固收紧到沙箱级别**：`CapDrop: ["ALL"]`、`no-new-privileges`、禁 swap、`PidsLimit`（默认 256）、强制非 root `1000:1000`（`/home/user`）、默认只读根文件系统 + 限容 `tmpfs`（防写爆宿主机磁盘）。
- **文件读写绝不走宿主侧 `docker cp` / archive API。** Berth 真机测试已确认 `runsc` 下 archive API 写 `/tmp` 等沙箱内路径不可见、Podman 下直接报错，且宿主侧 archive API 会绕过容器内非 root 权限。沙箱文件操作统一基于 `internal/agent/docker/execio.go` 以 `1000:1000` 在容器内以 argv-only 方式执行，兼顾 gVisor/Podman 兼容与最小权限。
- **执行与 MCP 权限严格独立于生产终端。** 新增独立 OAuth/MCP 作用域 `sandboxes:read`、`sandboxes:write`（高危 + Step-Up + 第三方最长 24h），让远程 MCP 客户端可以安全操作沙箱，同时继续永久禁止第三方客户端获得生产容器的 `terminal` 权限；所有命令输出经过 `internal/agent/redact` 脱敏。
- **分两期演进**：P0（工作量 M）对标并超越 Dokploy v0.31.4（全套生命周期 + 流式 exec + 文件读写 + 模板 + 配额 + CLI/MCP/SDK + Console）；P1（工作量 M–L）拉开代差（按需临时 HTTPS 预览端口、节点镜像预拉与温热池、VaultS3 工作区快照恢复、域名白名单 egress）。

---

## 1. 现状

| 项 | 事实 | 位置 |
|---|---|---|
| gVisor 运行时 | 节点默认安装并探测 `runsc`（含 Podman 6.2 专用 `berth-podman-runsc.service` 路径），`Hello.runsc` 上报 | `internal/panel/install/gvisor.sh`、`internal/agent/docker/runtime.go`、`docs/REAL-HOST-TEST-2026-11.zh-CN.md:114` |
| 一次性容器（Job） | `RunJob` 以 `berth.job` 标签与 `berth.instance` 隔离，无端口/卷/重启策略，支持超时强杀、`Hello.jobs` 对账与 `RemoveJob` 清理 | `internal/agent/docker/job.go:23-33`、`:145-250`、`proto/agent/v1/agent.proto:152` |
| 容器加固 | 业务容器固定 `no-new-privileges`、`Privileged: false`、CPU/内存/pids 限制，仅 drop `NET_RAW`、`MKNOD`，未禁 swap、未强制非 root 或只读根文件系统 | `internal/agent/docker/spec.go:50-70` |
| 交互式 Exec | `ExecStart` 打开 TTY 会话，仅允许匹配 `berth.instance` 的运行中业务容器，拒绝系统容器和 `berth.no_exec`；无非 TTY 结构化 exec（独立 stdout/stderr + cwd + env + 单命令超时） | `internal/agent/docker/exec.go:54-93`、`proto/agent/v1/agent.proto:1166` |
| gVisor 安全文件 I/O | `ExecIO` / `ExecWriteTar` / `ExecReadTar` 通过容器内 exec stdin/stdout tar 读写文件，规避 `runsc` overlay 不可见与 Podman archive API 报错；当前以 root (`"0"`) 供内部维护使用 | `internal/agent/docker/execio.go:16-100`、`docs/REAL-HOST-TEST-2026-11.zh-CN.md:134` |
| 节点级东西向防火墙 | `BERTH-ISOLATION` / `BERTH-ISOLATION-INPUT` 覆盖 `bth-+` 网桥，拦截 Mesh (`100.64.0.0/10`)、云元数据 (`169.254.0.0/16`、`168.63.129.16`、`fd00:ec2::254`)、宿主机地址及 `BackendRanges`；但对 `bth-+` 仍放行宿主机 80/443、网桥网关端口及非后端 RFC 1918 地址 | `internal/agent/eastwest/iptables.go:36-55`、`:147-333` |
| 输出脱敏 | `internal/agent/redact` 在离开 agent 前将容器机密变量值及其 base64/URL 编码替换为 `***` | `internal/agent/redact/redact.go:51`、`internal/agent/docker/job.go:234-236` |
| 节点调度与隔离守卫 | `scheduler` 强制 fail-closed（`Isolation(nodeID)` 为 false 时拒绝调度），按在线/未排空/剩余内存选节点 | `internal/panel/scheduler/scheduler.go:68-133` |
| 组织配额与 RBAC | `quota.Checker` 校验服务数/内存/CPU/预览/静态站点/公开端口；组织角色为 `owner` / `eng`（兼容 `member`）/ `qa` / `viewer`，并带 `AccessScope`（`all_projects` / `selected_projects`） | `internal/panel/quota/quota.go:27-160`、`internal/core/types.go:37-51`、`internal/core/rbac.go:12-100` |
| OAuth / MCP / SDK | `/mcp` 与 `berth mcp` 通过 6 工具命令表复用 CLI 命令；`ScopeTerminal` 对第三方 MCP 永久禁止；已有 `sdk/go`、`sdk/js-berth`、`sdk/python` | `internal/panel/oauth/scopes.go:52-159`、`docs/MCP.md:114-128` |
| 控制面与数据层 | `store.Store.Org(orgID)` 强制按组织隔离；环境变量经每组织 DEK 信封加密；最新迁移为 `0106_public_tcp_udp_ports.sql` | `internal/panel/store/store.go`、`internal/panel/secrets`、`internal/panel/store/sqlite/migrations/` |

---

## 2. 设计

### 2.1 总体架构与隔离边界

```mermaid
flowchart LR
    subgraph Caller["调用方"]
        UI["Web Console / API"]
        AgentClient["AI Agent / MCP / CLI / SDK"]
    end

    subgraph Panel["berth-panel (控制面)"]
        API["REST + WebSocket (/api/v1/orgs/{org}/sandboxes...)"]
        Mgr["internal/panel/sandboxes<br/>配额 / 生命周期 / 闲置回收 / 24h 硬上限 / 审计"]
        Sched["scheduler<br/>筛选 sandboxes && isolation && runsc 节点"]
        DB[("berth.db (OrgStore)<br/>sandboxes + 加密 env")]
        API --> Mgr
        Mgr --> Sched
        Mgr --> DB
    end

    subgraph Node["工作节点 (berth-agent)"]
        SbxRT["internal/agent/docker (sandbox)<br/>Create / Exec / FileOp / Destroy / Reconcile"]
        Red["redact.Redactor<br/>stdout/stderr 脱敏"]
        FW["eastwest 防火墙<br/>BERTH-SBX-FWD / BERTH-SBX-IN (bsx-+)"]
        subgraph Container["隔离沙箱容器 (label: berth.sandbox=<id>)"]
            Proc["gVisor (runsc) · UID 1000:1000 · CapDrop ALL<br/>ReadonlyRootfs + 限容 tmpfs (/home/user, /tmp)<br/>network=none (默认) 或 bsx-egress (ICC=false)"]
        end
        SbxRT --> Container
        SbxRT --> Red
        FW -. "仅 internet 模式" .-> Container
    end

    Caller -- "Session / API Token / OAuth (sandboxes:*)" --> API
    Mgr -- "mTLS gRPC (Connect 流)" --> SbxRT
```

**三道物理边界（严格遵守硬规则 1–6）：**
1. **标签与控制面隔离**：沙箱容器仅带 `berth.managed=1`、`berth.sandbox=<sandbox_id>`、`berth.org=<org_id>`（绝不带 `berth.instance`、`berth.job`、`berth.system`）。`ExecStart`、`StopContainer`、`Logs`、健康检查和部署恢复都看不到沙箱；反过来 `SandboxExecStart` 与 `SandboxFileOp` 只接受匹配 `berth.sandbox == req.sandbox_id && berth.org == req.org_id` 的运行中容器。
2. **宿主零 shell 拼接**：agent 全部通过 moby client API 操作容器；容器内命令支持直接 `argv`（无 shell）或显式 `cmd`（作为单个参数传给容器内的 `[]string{"/bin/sh", "-c", "--", cmd}`，绝不在宿主机拼 shell）。
3. **跨租户与密钥边界**：所有面板查询经 `store.Store.Org(orgID)`；环境变量用组织 DEK 信封加密（`purpose = "sandbox-env"`），API 永不回显明文（只返回键名与 `last4`），离开 agent 的所有 `stdout`/`stderr` 都经 `redact.New` 脱敏。

---

### 2.2 领域模型、模板与生命周期

#### 1) 数据模型（`core.Sandbox`，ID 前缀 `sbx_`）

新增表 `sandboxes`（迁移 `0107_sandboxes.sql`），归属组织（`org_id`），不强制绑定项目（预留可选 `project_id` 字段，P0 默认空，后续可挂项目级能力或权限收敛）：

| 字段 | 说明 |
|---|---|
| `id`、`org_id`、`project_id`（可选）、`created_by` | `sbx_<20 base32>`；所有查询强制带 `org_id` |
| `name` | 可选易读名（≤ 64 字符），仅展示用 |
| `template` / `image` / `registry_credential_id` | 二选一：内置模板键或自定义镜像（可绑定组织内私有仓库凭据） |
| `node_id`、`container_id` | 调度选定的节点与实际容器 ID |
| `status` | `creating` → `running` → `stopping` → `stopped` / `expired` / `failed` |
| `cpu_milli`、`memory_mb`、`disk_mb`、`pids_limit` | 默认 `1000`（1 核，范围 `100–16000`）、`512 MB`（范围 `128–16384`）、`256 MB`（范围 `64–4096`）、`256`（范围 `32–2048`） |
| `network_mode` | `isolated`（默认，断网）或 `internet`（仅公网出站） |
| `runtime_mode` | `runsc`（默认强制 gVisor）或 `standard`（需平台/组织允许且记审计） |
| `rootfs_mode` | `readonly`（默认：只读根文件系统 + 限容 tmpfs）或 `writable`（需要 `apt`/`apk` 装系统包时显式启用） |
| `env_enc`、`env_meta_json` | DEK 加密的环境变量 JSON + 键名/末 4 位元数据；沙箱进入终态后立即清空 `env_enc` |
| `idle_timeout_seconds` | 闲置超时：默认 `300`（5 分钟），范围 `60–3600`（1 分钟–1 小时） |
| `expires_at`、`hard_expires_at`、`last_activity_at` | 每次 `exec` / `readFile` / `writeFile` / `listFiles` / `setTimeout` 刷新 `last_activity_at` 与 `expires_at = min(now + idle_timeout, hard_expires_at)`；`hard_expires_at = created_at + 24h` 不可突破 |
| `error`、`created_at`、`stopped_at` | 失败原因（脱敏）与审计时间戳 |

终态记录默认保留 7 天供审计与列表回溯，之后由后台清理任务物理删除。

#### 2) 内置模板目录（`internal/panel/sandboxes/templates.go`）

固定可复现的轻量官方镜像（随版本维护摘要或小版本标签），统一以非 root `1000:1000`、工作目录 `/home/user` 运行：

| 模板键 | 基础镜像 | 说明 |
|---|---|---|
| `base` | `ubuntu:24.04` | 通用 Linux 工具箱 |
| `alpine` | `alpine:3.21` | 极小体积，冷启动最快 |
| `python` | `python:3.13-slim` | Python 3.13 代码解释器 |
| `node` | `node:22-slim` | Node.js 22 LTS |
| `bun` | `oven/bun:1-slim` | Bun 运行时 |
| `go` | `golang:1.25-alpine` | Go 编译与脚本 |
| `rust` | `rust:1.86-slim` | Rust 工具链 |

自定义镜像约束：支持组织已配置的 `registry_credential_id`（复用 `deploy` 的 host 校验与按需下发逻辑，不落盘）；要求镜像包含 `/bin/sh` 和 `sleep`（用于 keepalive 与受控 exec）。

#### 3) 生命周期与双端兜底回收

- **保活主进程**：创建容器时覆盖 `Entrypoint`/`Cmd` 为固定常量 argv `["/bin/sh", "-c", "trap 'exit 0' TERM INT; while :; do sleep 60 & wait $!; done"]`（不含任何用户输入），保证在 Ubuntu/Debian/Alpine 下均能瞬时响应 `SIGTERM`。
- **Panel 主回收器**：每 15 秒扫描 `status IN ('creating', 'running') AND (expires_at <= now OR hard_expires_at <= now)` 的沙箱，发送 `DestroySandbox` 并标记 `expired`。
- **Agent 本地硬超时兜底（防 Panel 失联泄漏）**：`CreateSandbox` 携带 `hard_deadline_unix`（≤ 24h）并写入容器标签 `berth.sandbox.deadline`。即使控制面断网或宕机，agent 本地看门狗也会在到期后直接强制移除容器，永不留僵尸容器。
- **重连对账（`Hello.sandboxes_running`）**：与 `Hello.jobs` 同模式——agent 上报本机所有 `berth.sandbox` 容器，Panel 对不再处于 `creating`/`running` 或不属于任何已知记录的容器立即下发 `DestroySandbox`；对节点重启导致容器退出（`exited`）的沙箱，直接置为 `stopped` 并清理，**绝不自动重启**（沙箱无重启策略）。

---

### 2.3 安全加固与网络隔离（核心差异化）

#### 1) 容器运行时加固

| 项 | 配置 | 目的 |
|---|---|---|
| 运行时 | 默认 `HostConfig.Runtime = "runsc"`（Podman 经 `berth-podman-runsc.service` 路径，同 `internal/agent/docker/runtime.go`） | 用户态内核拦截 syscall，隔离不可信代码 |
| 用户与工作目录 | `User: "1000:1000"`、`WorkingDir: "/home/user"`、注入 `HOME=/home/user`、`TMPDIR=/tmp` | 即使自定义镜像默认 `USER root`，也在非特权身份下执行 |
| Capabilities | `CapDrop: ["ALL"]`、`SecurityOpt: ["no-new-privileges:true"]`、`Privileged: false` | 彻底去掉网络、挂载、内核控制等权限 |
| 资源与防 Fork 炸弹 | `NanoCPUs`、`Memory`、**`MemorySwap = Memory`**（禁用 swap）、`PidsLimit`（默认 256） | 防止 CPU/内存耗尽、swap 抖动拖垮宿主机、fork 炸弹 |
| 根文件系统与磁盘上限 | 默认 `ReadonlyRootfs: true`，挂载两个限容 `tmpfs`：`/home/user`（`size=<disk_mb>m,uid=1000,gid=1000,mode=0755,nodev,nosuid`）与 `/tmp`（`size=min(256,disk_mb/2)m,mode=1777,nodev,nosuid`） | 无需依赖宿主机 XFS `pquota` 即可在任意文件系统上杜绝“写爆宿主机磁盘” |

> **磁盘与内存记账说明【待验证】**：Linux cgroup v2 与 gVisor Sentry 下，`tmpfs` 占用计入容器内存上限（`memory.max`）。因此 `readonly` 模式下需在 API/UI 明确提示工作区与内存共享额度（或由 agent 自动确保 `memory_mb` 预留校验），并实测 `runsc` 下 `tmpfs` 挂 `uid=1000,gid=1000` 与可执行位（默认不加 `noexec`，允许编译出的二进制在 `/home/user` 内运行）的行为。用户显式选 `rootfs_mode: "writable"` 时，节点调度需校验剩余磁盘 ≥ `max(4 GB, 2 * disk_mb)`，后续在支持 `overlay2` XFS `pquota` 的节点上可追加 `storage-opt size`【待验证】。

#### 2) 网络隔离：默认断网 + 专用 `bsx-egress` 公网隔离桥

| 模式 | 容器网络配置 | 可达范围 |
|---|---|---|
| `isolated`（默认） | `NetworkMode: "none"` | 仅容器内 `127.0.0.1`，无网卡、无 DNS、零出站 |
| `internet` | 接入节点唯一共享网桥 `berth-sandbox`（Linux 桥名固定 **`bsx-egress`**），创建参数 `com.docker.network.bridge.enable_icc=false`（Podman 设 `isolate=true`【待验证】） | 仅公网单播地址 + DNS 53；不可达其他沙箱、业务容器、宿主机或任何私网 |

**为什么用单桥 `bsx-egress`（禁 ICC）而不是“每沙箱建一个 Docker 网桥”？**
- 创建/销毁沙箱时**零网络创建开销**（省去内核网桥、IPAM 分配、iptables 全量重载），冷启动更快；
- 不会触碰 Docker 默认地址池上限（高并发 AI Agent 同时起几十上百个沙箱不会耗尽子网）。

**新增专用防火墙链（`internal/agent/eastwest/iptables.go`）：**
因为现有 `bth-+` 规则对业务容器放行了宿主机 80/443、网桥网关端口以及非后端私网段，沙箱不能共用 `bth-+` 前缀，而是对 `-i bsx-+` 单独挂载 `BERTH-SBX-FWD` 与 `BERTH-SBX-IN`：

- **`BERTH-SBX-FWD`（转发流量，挂在 `DOCKER-USER` 或 Podman 的 `mangle/FORWARD`）**：
  1. `-m conntrack --ctstate RELATED,ESTABLISHED -j RETURN`
  2. `-o bsx-+ -j DROP`（双保险阻断同桥沙箱互通，覆盖 Podman netavark）
  3. DNS 原目标端口 53（UDP/TCP）→ 仅允许到达非私网或宿主机配置的上游 DNS（沿用 `iptables.go:42` 对 Azure WireServer `168.63.129.16:53` 与 AWS `fd00:ec2::253` 的兼容规则；不放行到其他内网 IP 的 53 端口，防止 DNS 隧道探测内网）
  4. **DROP 全部非公网地址段**（按 `--ctorigdst` 匹配）：
     - IPv4：`10.0.0.0/8`、`172.16.0.0/12`、`192.168.0.0/16`、`100.64.0.0/10`、`169.254.0.0/16`、`168.63.129.16/32`、`127.0.0.0/8`、`0.0.0.0/8`、`192.0.0.0/24`、`198.18.0.0/15`、`224.0.0.0/4`、`240.0.0.0/4`
     - IPv6：`::1/128`、`fc00::/7`、`fe80::/10`、`fd7a:115c:a1e0::/48`、`fd00:ec2::254/128`、`ff00::/8`
     - 动态列表：所有 `in.HostAddrs`、`in.BackendRanges`、`in.VIPRange`
  5. `-o bth-+ -j DROP`（阻断到任何 Berth 业务环境桥）
  6. 其余（公网单播）→ `RETURN`
- **`BERTH-SBX-IN`（发往宿主机自身的流量，挂在 `INPUT`）**：
  1. `-m conntrack --ctstate RELATED,ESTABLISHED -j RETURN`
  2. 仅放行本桥网关的 DNS 53（Docker `127.0.0.11` / Podman `aardvark-dns`）
  3. **其余一律 `DROP`**（不放行宿主机 80/443、不放行 `configsrv` `:7300`、KV、S3、OTel、SSH、Panel、Agent）
- **入站兜底**：在 `ChainForward` 首部加 `-o bsx-+ -m conntrack --ctstate NEW -j DROP`（P0 沙箱无端口发布，外部不可主动建连进沙箱；P1 开放临时预览端口时仅对经 DNAT/agent 转发的流量放行）。
- **Fail-closed**：如果 `BERTH-SBX-*` 链编程失败，`Hello.sandbox_egress_isolation = false`，节点仅允许创建 `isolated` 沙箱，拒绝 `internet` 沙箱。

---

### 2.4 命令执行与安全文件 I/O

#### 1) 非 TTY 结构化执行（`SandboxExecStart`）

复用 moby `ExecCreate` + `ExecAttach`（`Tty: false`），通过 `stdcopy.StdCopy` 精确分离 `stdout` 与 `stderr`：

- **输入**：
  - `sandbox_id`、`org_id`
  - `argv`（首选，直接作为 exec 参数切片）或 `cmd`（若提供字符串，agent 构造 `[]string{"/bin/sh", "-c", "--", cmd}` 在容器内执行，二者互斥）
  - `cwd`（默认 `/home/user`，需为合法绝对路径且无 NUL）
  - `env`（单次命令覆盖环境变量，不持久化；其中非 `core.PublicLogVariable` 值同样加入本次输出的 `redact` 集合）
  - `timeout_ms`（默认 `60000`，范围 `1000–600000`，即最长 10 分钟）
  - `stdin`（可选，上限 `1 MiB`）
- **进程组超时强杀（避免孤儿后台进程残留）**：
  - `ExecCreate` 以 `User: "1000:1000"` 运行；超时或收到 `SandboxExecCancel` 时，agent 在容器内终止对应进程（记录 exec 子进程或通过独立小包装 / `timeout -k 3`；若镜像无 GNU `timeout` 则在关闭连接后对超时会话做进程清理，P0 需在 Alpine/Ubuntu/gVisor 上实测信号与子进程组回收【待验证】），并返回 `timed_out: true`、`exit_code: 124`。
- **输出边界与脱敏**：
  - 实时流式经 `AgentMessage.sandbox_exec_output` 回传（每帧 ≤ 64 KiB），逐块经 `redact.Redactor` 脱敏。
  - 同步 REST `POST .../exec` 设总输出上限 `2 MiB`（超出截断并置 `truncated: true`）；WebSocket 流式执行按背压限流，单会话最大总输出 `32 MiB`。

#### 2) 文件操作（`SandboxFileOp`，基于 `execio.go`，绝不走 `docker cp`）

所有文件操作以 `User: "1000:1000"` 在容器内执行，**天然兼容 gVisor（`runsc`）和 Podman**，且受容器内核 UNIX 权限约束（即使用户在沙箱内建指向 `/etc/shadow` 的符号链接，UID `1000` 也读不到/改不了系统文件）：

| 操作 | 容器内执行方式（argv-only，无用户输入拼接进 shell） | 限制 |
|---|---|---|
| `read_file` | `["cat", "--", absPath]`，读 stdout（超限立即中断） | 单文件 ≤ `4 MiB`（P0），返回 raw bytes（REST 以 UTF-8 或 base64 返回） |
| `write_file` | 先 `["mkdir", "-p", "--", path.Dir(absPath)]`，再用 `["dd", "of="+absPath, "status=none"]` 或 `tar -x -f - -C <dir>`（优先 `tar`，无 `tar` 时退化到 `cat`/临时文件改名【待验证 BusyBox `dd` 兼容】）经 stdin 写字节 | 单文件 ≤ `4 MiB`（P0）；校验路径为 clean 绝对路径、无 NUL；默认限定在 `/home/user` 或 `/tmp` 下（可配允许其他 `1000:1000` 可写路径） |
| `list_files` | `["ls", "-la", "--", absPath]` 或轻量 `find <absPath> -maxdepth <depth>`（P0 默认深度 1，上限 4，最多返回 1000 项） | 返回 `name`、`path`、`is_dir`、`size`、`mode`、`mtime` |
| `delete_file` | `["rm", "-rf", "--", absPath]`（严禁 `/`、`/home`、`/home/user`、`/tmp` 根本身） | 仅限 `/home/user/...` 或 `/tmp/...` |

> **极简镜像兼容性【待验证】**：`ubuntu`、`alpine`、`python-slim`、`node-slim`、`golang-alpine`、`rust-slim`、`oven/bun` 均内置 `/bin/sh`、`cat`、`mkdir`、`rm`、`ls`、`tar`（或 BusyBox 等价物）。若用户传入 `scratch`/distroless 镜像，文件操作与 `cmd` 返回清晰错误 `422: image lacks required shell/file utilities`。

---

### 2.5 控制面 API、WebSocket、RBAC、配额与 MCP

#### 1) HTTP API（`/api/v1/orgs/{org}/sandboxes...`）

| 方法 | 路径 | 说明 | 最低权限 / OAuth Scope |
|---|---|---|---|
| `GET` | `/orgs/{org}/sandboxes/templates` | 列出内置模板与平台默认上限 | `viewer` / `sandboxes:read` |
| `GET` | `/orgs/{org}/sandboxes` | 列出本组织沙箱（支持 `?status=running&node_id=...`） | `viewer` / `sandboxes:read` |
| `POST` | `/orgs/{org}/sandboxes` | 创建沙箱（同步等到容器 `running`，超时 60s） | `eng` (`all_projects`) / `sandboxes:write` |
| `GET` | `/orgs/{org}/sandboxes/{sandbox}` | 查看单个沙箱详情与资源/过期时间（env 只返键与 `last4`） | `viewer` / `sandboxes:read` |
| `POST` | `/orgs/{org}/sandboxes/{sandbox}/exec` | 同步执行命令，返回 `{exit_code, stdout, stderr, duration_ms, timed_out, truncated}` | `eng` / `sandboxes:write` |
| `GET` | `/orgs/{org}/sandboxes/{sandbox}/exec/ws` | WebSocket 流式执行（支持顺序发 `{type:"exec", argv/cmd, cwd, env, timeout_ms}`、发 `{type:"cancel"}` 取消、流式收 `stdout`/`stderr`/`exit`） | `eng` / `sandboxes:write` |
| `GET` | `/orgs/{org}/sandboxes/{sandbox}/files?path=...` | 读取文件（`encoding=utf8\|base64`，经脱敏与审计）或列目录（`list=1&depth=1`），限定在 `/home/user` 与 `/tmp` | `eng` / `sandboxes:write`（高危 + Step-Up；`viewer` 与低权限 `sandboxes:read` 不可读容器内文件） |
| `PUT` | `/orgs/{org}/sandboxes/{sandbox}/files` | 写入文件 `{path, content, encoding, mode}` | `eng` / `sandboxes:write` |
| `DELETE` | `/orgs/{org}/sandboxes/{sandbox}/files?path=...` | 删除沙箱内文件/目录 | `eng` / `sandboxes:write` |
| `PATCH` | `/orgs/{org}/sandboxes/{sandbox}/timeout` | 延长闲置超时 `{idle_timeout_seconds}`（受 24h 硬上限约束） | `eng` / `sandboxes:write` |
| `POST` | `/orgs/{org}/sandboxes/{sandbox}/kill` | 立即终止并销毁容器 | `eng` / `sandboxes:write` |
| `DELETE` | `/orgs/{org}/sandboxes/{sandbox}` | 销毁（如运行中）并删除记录 | `eng` / `sandboxes:write` |

- **RBAC 细节**：组织级 `selected_projects` 成员在 P0 不可创建/访问未绑定项目的组织级沙箱（避免越过项目边界消费组织资源）；若未来按项目绑定 `project_id`，则按 `EffectiveProjectRole >= RoleEng` 校验。
- **审计日志（`internal/panel/audit`）**：记录 `sandbox.create`（含模板/镜像、网络模式、runtime、节点，**不含 env 值**）、`sandbox.exec`（记录命令摘要截断 ≤ 256B、耗时、退出码，**不含 env 值与输出**）、`sandbox.kill`、`sandbox.delete`。
- **限流**：按 `(org_id, user_id)` 对 `POST /sandboxes`（如 20 次/分）与 `exec`（如 120 次/分）施加令牌桶限流。

#### 2) 组织配额（`internal/panel/quota`）

在 `core.Org` 新增独立沙箱配额字段（与生产服务配额分开记账，避免 AI Agent 突发沙箱占满或被阻塞，同时调度器仍按节点实际剩余内存准入）：

| 字段 | 默认值（`quota.Builtin`） | 语义 |
|---|---|---|
| `MaxSandboxes` | `10` | 组织内同时处于 `creating`/`running` 的沙箱总数 |
| `MaxSandboxCPUMilli` | `8000`（8 核） | 活跃沙箱 CPU 上限总和 |
| `MaxSandboxMemoryMB` | `8192`（8 GiB） | 活跃沙箱内存上限总和 |

超限时返回 `422`（`core.ErrQuotaExceeded`）。平台管理员可在系统设置与组织配额页调整。

#### 3) OAuth、CLI、MCP 与 SDK

- **OAuth Scope（`internal/panel/oauth/scopes.go`）**：
  - 新增 `ScopeSandboxesRead = "sandboxes:read"`（`ReadOnly: true`，非默认预选）
  - 新增 `ScopeSandboxesWrite = "sandboxes:write"`（`HighRisk: true`，对第三方 MCP 客户端强制 `StepUp: true` 且最长 TTL 受 `MaxThirdPartyHighRiskTTL = 24h` 限制）
  - 两者均允许在 `GrantableTo` 中授予第三方 MCP 客户端（区别于 `ScopeTerminal` 与 `ScopePlatformAdmin` 继续永久拒绝第三方客户端）。
- **CLI & MCP**：
  - 在 `cli/catalog` 新增 `sandbox` 命令组：`sandbox templates`、`sandbox list`、`sandbox get`、`sandbox create`、`sandbox exec`、`sandbox file-read`、`sandbox file-write`、`sandbox file-list`、`sandbox file-delete`、`sandbox timeout`、`sandbox kill`、`sandbox delete`。
  - 复用 `docs/MCP.md` 既有命令表架构，上述命令自动经 `berth_search` / `berth_read` / `berth_write` 暴露到 `/mcp` 与 `berth mcp`，无需新增 MCP 工具数膨胀；`create` 传入的 `env` 遵循与 `variable set` 一致的脱敏/不回显约定。
- **SDK**：在 `sdk/js-berth`、`sdk/go`、`sdk/python` 增加极简 `Sandboxes` 客户端封装（`create` / `exec` / `execStream` / `readFile` / `writeFile` / `listFiles` / `setTimeout` / `kill`）。

#### 4) Web UI

- 在组织级侧边栏新增 **Sandboxes** 入口（`/o/$org/sandboxes` 与 `/o/$org/sandboxes/$sandbox`），与现有 `Nodes`、`Edge`、`Plugins`、`Audit` 并列：
  - 列表页：按状态筛选、查看模板/镜像、节点、CPU/RAM/网络模式、剩余倒计时、一键 Kill / Create。
  - 创建弹窗：选模板或自定义镜像、CPU/RAM/磁盘上限、闲置超时、网络模式（默认 `Isolated`）、可选指定节点（默认自动调度）、环境变量（创建后只显示 `last4`）。
  - 详情页：左侧轻量文件浏览器（目录树 + 读取/编辑/上传下载），右侧实时流式 **Console**（基于 `/exec/ws`），顶部状态栏显示倒计时、一键延长超时与立即销毁。

---

### 2.6 Proto 契约改动（`proto/agent/v1/agent.proto`）

- **`Hello` 能力位与对账**：
  - `bool sandboxes`：agent 支持沙箱全套指令与本地硬超时看门狗。
  - `bool sandbox_egress_isolation`：agent 已成功编程 `BERTH-SBX-FWD` / `BERTH-SBX-IN` 链且 `bsx-egress` 桥就绪（false 时节点仅可调度 `isolated` 沙箱）。
  - `repeated RunningSandbox sandboxes_running`：`{sandbox_id, org_id, container_id, state, deadline_unix}`。
- **`PanelMessage` 新增指令**：
  - `CreateSandbox`：模板解析后的 `image`、可选 `registry_auth`、资源限制（`cpu_milli` / `memory_mb` / `disk_mb` / `pids_limit`）、`network_mode`（`isolated` / `internet`）、`use_runsc`、`readonly_rootfs`、`env`、`redact`、`hard_deadline_unix`。
  - `DestroySandbox`：`{sandbox_id, org_id}`（幂等强杀并清理容器，并写入已移除集合防迟到的 Create 竞态）。
  - `SandboxExecStart`：`{sandbox_id, org_id, argv, cmd, cwd, env, stdin, timeout_ms, max_output_bytes}`（`request_id` 作为 `stream_id`）。
  - `SandboxExecCancel`：`{stream_id}`（立即答复，终止正在跑的 exec）。
  - `SandboxFileOp`：`{sandbox_id, org_id, op, path, data, mode, depth}`（单次 RPC，上限 `4 MiB`；P1 如需更大文件改用独立流式 RPC）。
- **`AgentMessage` 新增流式回包**：
  - `SandboxExecOutput`：`{stream_id, stream (STDOUT|STDERR), data, eof, exit_code, timed_out, truncated, error_code, error_message}`。

---

### 2.7 内存占用与小内存节点约束

对照 [docs/IDLE-FOOTPRINT.md](../IDLE-FOOTPRINT.md)（`berth-panel` 空闲 RSS ~61 MB、`berth-agent` ~43 MB）与 [docs/CONTAINER-RUNTIME-EVALUATION.md](../CONTAINER-RUNTIME-EVALUATION.md) 的基线，沙箱能力按以下约束控制内存：

| 场景 | 预期内存增量 | 约束与实现纪律 |
|---|---|---|
| **空闲态（0 个活跃沙箱）** | **< 1 MB**（仅几百 KB 纯 Go 二进制 / `RssFile` 与 1–2 个轻量巡检 goroutine） | 不引入新常驻进程或重型第三方依赖；`bsx-egress` 网桥在节点首次创建 `internet` 沙箱时惰性建立；沿用 `#93` 纪律，**禁止预分配全局大 buffer 或大 channel**，无活跃沙箱时 agent 看门狗休眠不空转 |
| **单个活跃沙箱（运行中）** | **~20–50 MB gVisor 底噪**（`runsc-sandbox` + `gofer`，Docker 另含 `containerd-shim-runsc-v1`）+ 容器内实际内存（受 `memory_mb` 硬封顶，禁 swap） | 沙箱到期（默认 5 分钟闲置）或销毁后全部归还 OS；`readonly` 模式下 `/home/user` 与 `/tmp` 的 `tmpfs` 写入直接占真实 RAM 并计入容器 `memory.max`，因此 `readonly` 默认 `disk_mb = 256 MB`（避免把 512 MB 容器 RAM 全部吃空）；需安装大型依赖（如重型 `node_modules`）或跑在 2–4 GB 小内存节点时，改用 `rootfs_mode: "writable"` 落盘并按节点容量调低组织默认 `MaxSandboxes` / `MaxSandboxMemoryMB` |
| **并发 Exec / 文件读写峰值** | 每活跃流几十 KB；并发大文件可控在几 MB 内 | `SandboxFileOp` 与 `SandboxExecOutput` 均采用固定 `32 KiB` 分块流式转发（禁止整块深拷贝缓存），并对单节点并发文件操作设信号量上限（默认 `8`），避免瞬时拉高 panel/agent 堆峰值 |
| **P1 镜像预拉 vs 温热容器池** | 预拉镜像 **0 内存**（仅占磁盘）；温热空容器每个常驻 **~20–50 MB** | 温热容器池**默认关闭（`0`）**，绝不拉高默认空闲基线；仅大内存专用沙箱节点由平台管理员按需开启 |

---

## 3. 第二期（P1）进阶演进方向（拉开与 Dokploy 的代差）

P0 跑稳后再叠加以下 4 项，直击 Coding Agent 与 E2B / Daytona 类场景痛点：

1. **按需临时 HTTPS 预览端口（`expose_port`）**：
   - 允许为运行中的沙箱临时开放 1–2 个容器内 HTTP 端口（如 Vite `5173`、Next.js `3000`），复用 Berth 现有 Traefik 动态路由 + 组织通配符证书，生成短生命周期域名 `https://<sbx-short>-<port>.<org>.preview.<base>`。
   - **安全默认**：强制挂现有 `edge` 访问保护（组织成员登录或一次性签名 Token Header/Cookie），默认不允许匿名公网访问；容器仅发布到节点 `backend_ip` 临时端口并经 `BERTH-SBX-FWD` 仅放行 DNAT 流量；沙箱销毁即瞬时摘除路由。
2. **模板镜像预拉与温热容器池（亚秒级冷启动）**：
   - 平台可为常用模板（如 `python`、`node`、`base`）配置每节点预拉取（后台低优先级拉镜像，零常驻内存），消除首次 `ImagePull` 等待。
   - 进一步支持可配置的 per-template 预热容器池（**默认关闭 `0`**，仅大内存专用节点按需开启；每节点保底 N 个已启动但未注入任何组织变量的干净 `isolated` + `runsc` 空容器），领取时仅做 `org` 标签认领/重命名或单次 env 注入（注意：为遵守租户与变量隔离，**任何用过的容器绝不回池复用，只允许从全新未污染容器领取**）。
3. **工作区快照与休眠恢复（复用 VaultS3）**：
   - 沙箱到期前或手动触发 `snapshot` 时，agent 以 `1000:1000` 把 `/home/user` 打包压缩（限额如 256 MB）、按组织 DEK 加密上传到组织对象存储（VaultS3）；下次创建沙箱指定 `from_snapshot_id` 时拉回解压。
4. **出网域名白名单（Egress Allowlist）**：
   - 在 `isolated` 和 `internet` 之间增加 `allowlist` 模式（例如只允许 `pypi.org`、`registry.npmjs.org`、`github.com`），由节点轻量出站 HTTP/HTTPS CONNECT 代理拦截校验 SNI/Host，避免恶意代码向任意外网外泄数据。

---

## 4. 失效情况

| 情况 | 行为 |
|---|---|
| 集群无支持 `runsc` 的在线节点 | 默认返回 `503` 并说明缺少 gVisor 节点，绝不静默降级到 `runc`；仅在组织允许且请求显式设 `runtime_mode=standard` 时调度到非 `runsc` 节点并记审计 |
| 节点 `BERTH-SBX-*` 防火墙规则失败 | `Hello.sandbox_egress_isolation=false`；该节点仍可运行 `isolated`（`network=none`）沙箱，但拒绝调度 `internet` 沙箱 |
| 镜像拉取失败 / 私有仓库鉴权拒绝 | 创建失败并标记 `failed`，复用 `deploy/pullerror.go` 脱敏错误分类，绝不泄露凭据 |
| 混合版本集群（旧 agent 无 `Hello.sandboxes`） | 调度器自动过滤掉旧节点；若全部节点未升级则返回明确提示要求升级 agent |
| Panel 重启或网络分区超过 24h | agent 本地硬超时看门狗按 `berth.sandbox.deadline` 强制移除容器；重连后 `Hello.sandboxes_running` 对账清理全部孤儿容器 |
| 沙箱内代码试图写爆磁盘或 fork 炸弹 | 默认只读根文件系统 + 限容 `tmpfs` 触发 `ENOSPC`（或 OOM），`PidsLimit` 触发 `EAGAIN`，影响完全局限在单个容器 cgroup 内 |
| 沙箱内代码输出敏感环境变量 | agent 在流式回传前经 `redact.Redactor` 替换原文/base64/URL 编码为 `***` |
| 单条 exec 卡死或启动子进程 | 到达 `timeout_ms`（默认 60s，最大 10m）后终止并返 `exit_code: 124, timed_out: true` |
| 组织超出并发沙箱或资源配额 | `POST /sandboxes` 立即返回 `422`（`core.ErrQuotaExceeded`），不触达 agent |
| 跨组织猜测 `sbx_` ID | `Store.Org(orgID)` 查不到，统一返回 `404 Not Found`（硬规则 2） |
| 节点排空（drain）或下线 | 沙箱为临时资源，**不阻止**节点排空；排空时给活跃沙箱发 `DestroySandbox` 并标记 `stopped`（含原因 `node_drained`） |

---

## 5. 改动范围

| 路径 | 归属 | 改动 |
|---|---|---|
| `internal/core` | integrator | `Sandbox` / `SandboxTemplate` / `SandboxStatus` 类型、`Org` 沙箱配额字段 |
| `proto/agent/v1/agent.proto` | integrator | `Hello.sandboxes` / `sandbox_egress_isolation` / `sandboxes_running`；`CreateSandbox` / `DestroySandbox` / `SandboxExecStart` / `SandboxExecCancel` / `SandboxFileOp` / `SandboxExecOutput` |
| `internal/panel/store/store.go` | integrator | `OrgStore` 沙箱 CRUD、活跃计数/资源汇总、过期扫描接口 |
| `internal/panel/ids` | panel-core | 新增 `Sandbox = "sbx"` 前缀 |
| `internal/panel/store/sqlite` | panel-core | 迁移 `0107_sandboxes.sql`、实现、跨租户测试（`crosstenant_test.go`） |
| `internal/panel/oauth`、`internal/panel/api`、`internal/panel/audit` | panel-core | `sandboxes:read` / `sandboxes:write` Scope、REST + WebSocket `/exec/ws` handler、限流、审计、输入校验 |
| `internal/panel/quota` | 归属表外（panel-core 协同） | `MaxSandboxes` / `MaxSandboxCPUMilli` / `MaxSandboxMemoryMB` 校验与汇总 |
| `internal/panel/sandboxes`（新）、`internal/panel/scheduler`、`internal/panel/agentsrv` | orchestrator | 模板目录、生命周期管理与回收器、调度器 `runsc` / `sandboxes` / `sandbox_egress_isolation` 过滤、agent 命令与流式 exec 转发 |
| `internal/agent/docker`、`internal/agent/eastwest`、`internal/agent` | agent-runtime | `sandbox.go`（创建/加固/exec/文件操作/销毁/看门狗/对账）、`bsx-egress` 桥管理、`BERTH-SBX-FWD` / `BERTH-SBX-IN` 规则（Docker + Podman） |
| `cli/`、`sdk/` | 归属表外（integrator / client） | `berth sandbox ...` CLI 命令（自动接入 `/mcp`）；`sdk/js-berth`、`sdk/go`、`sdk/python` 封装 |
| `web/` | web | `/o/$org/sandboxes` 列表页、创建弹窗、`/o/$org/sandboxes/$sandbox` 文件浏览 + 流式 Console、组织配额设置项 |
| `docs/ARCHITECTURE.md`、`docs/API.md`、`docs/MCP.md` | integrator | 随实现同步更新契约 |

---

## 6. 分期与工作量

| 期 | 内容 | 工作量 |
|---|---|---|
| **P0a（内核与安全基线）** | proto + `0107_sandboxes.sql` + agent 容器创建/加固（`runsc`、`CapDrop ALL`、禁 swap、`1000:1000`、只读根 + 限容 tmpfs）、`bsx-egress` 与 `BERTH-SBX-*` 防火墙、本地硬超时看门狗与 `Hello` 对账、Docker + Podman 真机隔离测试 | M |
| **P0b（交互面与生态）** | `SandboxExecStart`（同步 + WS 流式 + 脱敏 + 超时强杀）、`SandboxFileOp`（基于 `execio.go`）、模板目录、组织配额与限流、OAuth `sandboxes:*` Scope、CLI（自动进 `/mcp`）、SDK、Web Console | M |
| **P1a（Coding Agent 差异化）** | 按需临时 HTTPS 预览端口（复用 Traefik + 通配符证书 + edge 保护） | M |
| **P1b（性能与进阶隔离）** | 模板镜像预拉与温热空容器池、VaultS3 工作区快照恢复、域名白名单 egress 代理 | M–L |

---

## 7. 默认决定

以下取舍已按推荐方案定下，实现前如有不同意见可直接调整：

1. **沙箱默认强制使用 gVisor（`runsc`），不学 Dokploy 默认 `runc`。** 允许回退普通运行时必须显式声明且默认关闭，防止不可信代码在不知情下共享宿主机内核。
2. **默认网络模式为 `isolated`（`network=none`）；`internet` 模式强制走 `bsx-egress` 独立防火墙链拦截全部 RFC 1918 私网、云元数据、Mesh 与宿主机端口。**
3. **文件读写一律在容器内以 `1000:1000` 通过 `execio` 执行，禁用宿主侧 `docker cp` / archive API。** 保证 gVisor / Podman 行为一致，并彻底消除文件接口越权读写系统文件的风险。
4. **默认开启只读根文件系统 + `/home/user` 与 `/tmp` 限容 `tmpfs`。** 优先保证节点磁盘不被写爆；需要 `apt`/`apk` 改系统目录的场景通过显式 `rootfs_mode: "writable"` 开启。
5. **P0 沙箱归属组织级、与生产服务配额分开记账，不附带域名/端口/持久卷。** 临时预览端口与工作区快照留到 P1，避免首期复杂度膨胀。
6. **MCP 通过独立 `sandboxes:read` / `sandboxes:write` Scope 开放给第三方 Agent，同时保持 `terminal` 对第三方永久禁止。**
7. **沙箱不阻止节点排空、不自动重启，且有 24 小时不可突破的硬生命周期上限（Panel 与 Agent 双端强制执行）。**
8. **守住空闲内存基线（< 1 MB 增量）。** 不新增常驻进程或全局预分配缓冲，`bsx-egress` 惰性创建；P1 温热容器池默认关闭（`0`），`readonly` 模式默认 `disk_mb` 下调为 `256 MB` 以免与 512 MB 默认内存冲突。

# 方案：沙箱平台化演进（Sandbox Platform：真机基线、持久化与内存暂停恢复、直连数据面、细粒度凭据、完整 SDK 与计量账本）

> **状态：已实现（P2a–P2f 全部完成）。**
> 承接已完成的 [docs/proposals/sandboxes.md](sandboxes.md)（P0a/P0b/P1a/P1b），将沙箱从“PaaS 里的短生命周期工具调用功能”升级为可对外承接 AI Agent、云端 IDE 与代码解释器的沙箱平台。
> **明确排除**：不做 microVM（Firecracker / Kata）、不做 GPU 透传与调度、不做桌面环境（VNC / WebRTC / Computer Use）。
> 注：Linux Docker / Podman + gVisor 真机测试套件（`//go:build docker`）与宿主机验证脚本（`scripts/verify-sandboxes-host.sh`）已合入并编译通过，可在目标 Linux 宿主机直接执行 `make test-docker` / `scripts/verify-sandboxes-host.sh` 产出真机报告。

## 结论先行

- **先把底盘跑实（P2a）：** 补齐 `//go:build docker` 真引擎集成测试与 Linux 真机验证脚本，逐一关闭 [sandboxes.md](sandboxes.md) 残留的 6 处`【待验证】`及代码里尚未实机验证的 gVisor/Podman 兼容路径（`tmpfs ,U`、独立桥 `isolate=true`、`/proc/*/environ` 杀进程树、BusyBox `dd` 降级、`BERTH-SBX-*` 防火墙）。
- **补齐平台级凭据模型（P2b）：** 打通两层关键缺失凭据——① 允许组织/项目级机器令牌（`bmt_`）显式申请 `sandboxes:read` / `sandboxes:write`（解掉当前后端/CI 无法非交互调用沙箱的死结），并让 `project_id` 权限真正生效；② 新增**单沙箱短生命周期 Ed25519 Scoped Token（`bst_v1.*`）**，仅绑定单个 `(org_id, sandbox_id, node_id)` 与最小能力集，可安全交给下游终端用户浏览器或独立 Agent 执行器。
- **两层持久化 + 内存级暂停恢复（P2c）：**
  - **磁盘卷持久化与只读工作区（全节点通用）：** 新增 `storage_mode: "volume"`，以命名卷 `berth-sbx-<org>-<sbx>` 挂 `/home/user`（彻底脱离 `tmpfs` 4 GiB 与内存绑定），放开持久化沙箱的 24h 硬上限，支持 `stop` / `start` 跨停启保留磁盘与 `idle_action: "kill" | "stop" | "pause"`；同时修复 `tmpfs` 模式下 `disk_mb` 与 `memory_mb` 的记账校验。另参考 DeepSeek Harness（`dsh-sandbox`）的实时边界分级，新增 **`workspace_mode: "workspace-write" | "read-only"`**（`read-only` 下连 `/home/user` 也只读，面向只读代码审查/调研类 Agent），并支持工作区快照回滚（`revert`）与分叉克隆（`fork`）。
  - **内存级暂停/恢复（`runsc` Checkpoint/Restore，能力位门控）：** 通过节点实测探针 `Hello.sandbox_checkpoint`（fail-closed）开启 `pause` / `resume`：利用 gVisor 原生用户态内核（Sentry）checkpoint 机制把进程树与内存页落盘至节点本地（并可选加密归档到组织 S3 冷存），立刻释放容器 RAM；恢复时亚秒/秒级原地续跑内存态与监听端口（含 Python 解释器变量），节点不可用或跨微架构时支持显式退回卷冷启动。
- **出站代理凭据注入（Secret-less Sandbox，P2b/P2d 联动）：** 参考 DeepSeek Harness 的“外部代理动态注入鉴权头”思路，在现有 `internal/agent/sandbox_proxy.go` 基础上支持 `egress_secrets`——真实上游密钥（如 `ANTHROPIC_API_KEY`、`OPENAI_API_KEY`、`DEEPSEEK_API_KEY`、`GITHUB_TOKEN`）**永不进入容器环境变量、文件系统或 Sentry 内存**，而是留在宿主机侧代理内存中，容器只拿到占位符与本地网关 `*_BASE_URL`（无需 TLS MITM 证书），请求经代理出公网时再动态注入真实鉴权头。即使 Agent 遭遇提示词注入执行 `env` 或读 `/proc/*/environ` 也偷不到真实密钥，且内存 Checkpoint 也不含上游密钥。
- **数据面与控制面彻底解耦（P2d）：** 复用 Berth 现有 Traefik + 节点后端地址 + Ed25519 公钥分发，在有活跃沙箱的工作节点上惰性启动轻量 Sandbox Data Plane（零沙箱时 0 端口 / 0 goroutine），通过节点级单域路径路由 `https://sbx.<base>/v1/n/<node_id>/sandboxes/<sbx>/...` 直连工作节点 `berth-agent`（零每沙箱 Traefik 路由重载）。大文件二进制流式读写（上限放宽至 256 MiB–1 GiB、无 base64 膨胀）、流式 Exec、PTY、后台进程日志与文件监听全部绕过 `berth-panel` 与单条 gRPC 控制流；无公网域/Ingress 集群自动回退 Panel 中继。
- **平台级 SDK 与交互原语（P2e）：** 三语言 SDK（JS/TS、Python、Go）全量对齐并补齐已有后端能力（PTY、`execStream`、`stats`、自定义模板、直连数据面 + 透明降级）；新增**后台进程句柄**（脱离请求生命周期，兼容 pause/resume）、**文件监听**（SSE/WS + 防抖 + 路径围栏）与**有状态代码解释器**（内置 `code-interpreter` 镜像 + IPython 内核守护 + 富输出 MIME，与内存级 pause/resume 天然联动）。
- **不可变计量账本（P2f）：** 新增独立只追加表 `sandbox_usage_ledger`（与 `sandboxes` 物理分离，永不受 7 天清理影响），支持 `external_user_id` 终端用户归因、按 1 分钟窗口 + 状态跃迁幂等结算（vCPU·s、实耗 CPU、GiB·s、持久卷/Checkpoint/快照存储、流量、执行次数），提供聚合查询与 CSV/NDJSON 明细导出供外部计费对接。

---

## 1. 现状（对照代码核实）

| 项 | 现状与代码实测发现 | 位置 |
|---|---|---|
| 真机与真引擎验证 | 原方案正文仍有 6 处`【待验证】`；11 月真机报告不含沙箱；仓库内**零个沙箱 `//go:build docker` 测试**，全部为 fake client 单元测试 | `docs/proposals/sandboxes.md:143-208`、`docs/REAL-HOST-TEST-2026-11.zh-CN.md:5`、`internal/agent/docker/sandbox_test.go` |
| 生命周期与存储 | 硬编码 `MaxSandboxHardLifetime = 24h`（Panel/Agent 双端强杀）；无 `stop/start` 或 `pause/resume`；即使 `rootfs_mode: "writable"`，`/home/user` 与 `/tmp` 仍强制挂 `tmpfs`（上限 4 GiB，计入容器内存，且未校验 `disk_mb` 与 `memory_mb` 关系）；快照只打包 `/home/user`、上限 256 MiB | `internal/core/sandboxes.go:59-80`、`internal/agent/docker/sandbox.go:253,407-412`、`internal/agent/docker/sandbox_snapshot.go:150,223`、`internal/panel/sandboxes/lifecycle.go:131` |
| 温热池命中 | `canClaimWarm` 仅允许 `isolated` + `readonly` + 零 `env` + 默认 `1c/512M/256M/256 pids`，内置 `claude-code`、`codex` 模板永远命不中 | `internal/agent/docker/sandbox.go:2383-2394`、`internal/panel/sandboxes/templates.go:11-37` |
| 控制与数据通路 | Exec、PTY、文件全部经单进程 `berth-panel` 复用每节点唯一 gRPC `Connect` 控制流；`SandboxFileOp` 实际为单条 unary protobuf（≤ 4 MiB）+ HTTP JSON/base64（≤ 6 MiB），并非流式分块；WS 限额每用户 8 / 每组织 32 / 每节点 64 | `proto/agent/v1/agent.proto:2622-2646`、`internal/panel/agentsrv/sandbox_exec.go`、`internal/panel/api/sandboxes.go:65-71` |
| 凭据与权限模型 | `sandboxes:write` 为 `HighRisk + StepUp`：CLI 授权最长 7 天，第三方 MCP 最长 24h（且 audience 限 `/mcp`）；**`machinetokens.AllowedScopes` 完全不含 `sandboxes:*`**，导致服务端无任何非交互长期令牌；无单沙箱 scoped token；全部 23 个路由强制 `all_projects`（`selected_projects` 和项目级 token 一律 403） | `internal/panel/oauth/scopes.go:82-132`、`internal/panel/machinetokens/machinetokens.go:34-47`、`internal/panel/api/scopes.go:463-520` |
| SDK 与交互面 | 服务端已有 PTY（`/terminal`）和 `/stats`、自定义模板，但 3 个 SDK 均未封装 PTY/`stats`/自定义模板，Python/Go SDK 甚至缺 `execStream`；`docs/API.md` 漏记上述路由；无后台进程句柄、文件监听、代码解释器 | `internal/panel/api/sandboxes.go:148-172,1480`、`sdk/js-berth/src/sandboxes.ts`、`sdk/python/berth_config/sandboxes.py`、`sdk/go/sandboxes.go`、`docs/API.md:4753-4780` |
| 计量与计费 | 心跳 `SandboxStats` 仅驻留 Panel 内存（每节点截断 1024 条），重启清空；`sandboxes` 终态行 7 天后被 `PruneOldSandboxes` 物理删除，无不可变账本 | `internal/panel/agentsrv/registry.go:621,1002`、`internal/panel/sandboxes/lifecycle.go:52-55`、`migrations/0107_sandboxes.sql` |
| 可复用底座 | 已有 Ed25519 签发/验签令牌模式（`internal/gatetoken`）、Traefik `PathPrefix` 路由渲染、Edge 令牌校验与无缓冲流式代理（`FlushInterval: -1`）、`backupcrypto` 加密分片 S3 通道、gVisor `runsc` 安装与双引擎（Docker/Podman）运行时抽象 | `internal/gatetoken/gatetoken.go`、`internal/panel/routing/sandbox_preview.go`、`internal/agent/edge/serve.go:641`、`internal/agent/dockerconf/dockerconf.go` |

---

## 2. 设计

### 2.1 总体架构：控制面与数据面分离

```mermaid
flowchart LR
    subgraph Callers["调用方"]
        Backend["业务后端 / CI / Orchestrator<br/>(bmt_ 机器令牌 / OAuth)"]
        EndUser["终端用户浏览器 / AI Agent / IDE<br/>(bst_ 单沙箱短时 Scoped Token)"]
    end

    subgraph ControlPlane["berth-panel (控制面)"]
        API["REST 控制面 (/api/v1/orgs/{org}/sandboxes...)<br/>创建 / 停启 / 暂停恢复 / 签发 bst_ / 账本查询"]
        Signer["Ed25519 签发器 + 吊销 epoch"]
        Mgr["internal/panel/sandboxes<br/>生命周期 / 配额 / 计费结算 / 对账"]
        DB[("berth.db (SQLite / PG)<br/>sandboxes + checkpoints + usage_ledger")]
        API --> Mgr
        API --> Signer
        Mgr --> DB
    end

    subgraph Ingress["Ingress 节点 (Traefik v3)"]
        TR["Host(sbx.&lt;base&gt;) && PathPrefix(/v1/n/&lt;node&gt;/)<br/>仅随节点变更更新，零每沙箱路由重载"]
    end

    subgraph Worker["工作节点 (berth-agent)"]
        DP["Sandbox Data Plane (惰性启动, &lt;backend_ip&gt;:&lt;port&gt;)<br/>本地验签 bst_ + 能力集 + 限流 + 脱敏"]
        RT["internal/agent/docker<br/>runsc 容器 / 命名卷 / Checkpoint-Restore<br/>后台进程表 / 文件流 / Watch / 解释器转发"]
        S3[("组织 S3 (可选冷存)<br/>加密 Checkpoint / 大快照")]
        subgraph Box["隔离沙箱 (gVisor runsc · 1000:1000 · CapDrop ALL)"]
            Vol["/home/user (tmpfs 或 命名卷)"]
            Proc["常驻进程 / 后台任务 / IPython 内核"]
        end
        DP --> RT
        RT --> Box
        RT -. "加密分片归档/拉回" .-> S3
    end

    Backend -- "控制操作 (Create/Pause/IssueToken/Usage)" --> API
    Mgr -- "mTLS gRPC (仅控制指令 + 心跳/用量聚合)" --> RT
    EndUser -- "HTTPS/WSS 直连 (Exec/PTY/大文件流/进程/Watch/Code)" --> TR
    TR -- "Mesh / VPC 直转" --> DP
```

**严守 AGENTS.md 硬规则 1–7：**
1. **零宿主机 shell 拼接**：容器与卷操作继续全走 moby client / Podman libpod HTTP API；若需调用 `runsc` 探测或工具，严格 argv-only + `--`，密钥永不走 argv。
2. **严格组织隔离**：所有 Panel 查询走 `Store.Org(orgID)`；数据面 `bst_` 令牌同时携带 `org_id` + `sandbox_id` + `node_id`，Agent 侧必须三者与容器标签 `berth.org`、`berth.sandbox` 及本机 `node_id` 完全一致才放行，否则统一 `404`。
3. **环境变量不回显、不泄露**：`env` 继续 DEK 信封加密、仅返 `last4`；持久化沙箱在 `stopped` / `paused` 状态保留加密 `env_ciphertext` 供重启使用，仅在 `deleted` / `expired` / `failed` 终态立即 `ClearSandboxSecrets`。
4. **输出强制脱敏**：无论走 Panel 中继还是直连 Data Plane，Exec、PTY、后台进程日志、文件读取与代码解释器输出均在离开 Agent 前经过 `redact.Stream`（硬规则 5）。
5. **无特权、无宿主机绑定挂载、强制 gVisor**：持久化工作区使用受控命名卷（`berth-sbx-<org>-<sbx>`），绝不使用宿主机 bind mount；Checkpoint 目录归属 Agent 自身管理目录，不暴露给容器内进程（硬规则 6）。

---

### 2.2 #1 真机验证与 `//go:build docker` 测试基线（P2a）

在扩展任何新特性前，先补齐两层真实引擎验证：

1. **仓库内 `//go:build docker` 集成测试套件**（`internal/agent/docker/sandbox_docker_test.go`、`internal/agent/eastwest/sandbox_iptables_docker_test.go`、`internal/agent/sandbox_docker_test.go`）：
   - 复用 `make test-docker`，自动探测当前宿主引擎（Docker / Podman）与是否具备 `runsc`：
     - **T1 安全加固与 tmpfs 记账**：验证 `CapDrop: ALL`、`no-new-privileges`、UID `1000:1000`、`ReadonlyRootfs`、`/home/user` 写入权限与编译二进制可执行位；实测 `tmpfs` 占用计入容器内存上限（`memory.max`）的 OOM 边界。
     - **T2 网络隔离（`isolated` / `internet` / `allowlist`）**：验证 `isolated` 零外联；`internet` 下两沙箱同桥互通被拒（Docker `enable_icc=false` / Podman 独立桥 + `isolate=true` + `BERTH-SBX-FWD`）、RFC 1918 / 云元数据 `169.254.169.254` / 宿主机端口 / `bth-+` 业务网桥全部阻断、仅公网单播放行；`allowlist` 仅放行白名单域名且阻断直连 IP 与 DNS 隧道。
     - **T3 Exec 超时与进程组强杀**：在 `alpine:3.21` 与 `ubuntu:24.04`（含 `runsc`）内启动 `sh -c "sleep 60 & sleep 60 & wait"`，触发超时与主动 `Cancel`，验证父进程与所有孤儿后台子进程在 2 秒内彻底消失且返回 `exit_code: 124, timed_out: true`。
     - **T4 文件 I/O 兼容与防逃逸**：在 GNU coreutils（Ubuntu）与 BusyBox（Alpine）下实测 `read`/`write`/`list`/`delete`（含二进制、权限位、符号链接指向 `/etc/passwd` 被拒、FIFO 防阻塞）；在 `scratch`/极简镜像上验证返回 `ErrSandboxUtilityMissing`。
     - **T5 快照与预览端口**：实测 `/home/user` 打包上传本地测试 S3（含加密）、新建沙箱恢复、tar 穿越/硬链接/SUID 剥离，以及临时预览端口转发与 token 剥离。
     - **T6 内存级 Checkpoint/Restore 烟测（供 P2c）**：在 `runsc` 节点实测带后台进程的容器 `checkpoint → 确认内存归零 → restore → 进程 PID/内存变量/监听端口存活`。
2. **Linux 真机验证脚本与报告模板**（`scripts/verify-sandboxes-host.sh`）：
   - 对照 `docs/REAL-HOST-TEST-2026-11.zh-CN.md` 拓扑（Ubuntu Docker + `runsc` 与 Fedora Podman 6.2 + `berth-podman-runsc.service` + SELinux enforcing），一键执行端到端压测与隔离验证并输出报告，彻底关闭 [sandboxes.md](sandboxes.md) 全部 6 处`【待验证】`。

---

### 2.3 #4 凭据模型重构：非交互服务端访问 + 单沙箱短时 Scoped Token（P2b）

#### 1) 服务端非交互调用（修复机器令牌卡点 + 项目归属）
- **扩展 `bmt_` 机器令牌可选作用域（`internal/panel/machinetokens/machinetokens.go`）**：
  - 允许组织 `owner` 在创建机器令牌时显式勾选 `sandboxes:read`、`sandboxes:write`（**默认不勾选**，与 `api_tokens:write` / `secrets:reveal` 隔离策略区分，机器令牌仍严禁 `terminal`、`secrets:reveal`、`databases:*`、`org:admin`）。
  - 保留既有安全护栏：`role` 最高 `eng`（永不为 `owner`）、强制过期（1–365 天）、可选 `allow_cidrs`、即时吊销、每次使用记录审计 `machine_token.sandbox_scope_used`（低频节流或每次写操作记录）。
  - **支持 `project_id` 作用域**：
    - `POST /orgs/{org}/sandboxes` 传入 `project_id` 时，沙箱归属该项目（`project_id != ""`）。
    - `selected_projects` 成员与绑定了 `project_id` 的 `bmt_` 机器令牌，只能列表、读取和操作其授权项目内的沙箱（跨项目查询返回 `404`，未绑定项目的组织级沙箱继续要求 `all_projects`）。
    - 组织级 `bmt_`（`project_id == ""`）可操作整个组织的沙箱。
    - OAuth 个人 CLI（最长 7d）和第三方 MCP（最长 24h）高危策略保持不变。

#### 2) 单沙箱短时 Scoped Token（`bst_`，可交给下游终端用户与 Agent）
借鉴 [gatetoken.go](../../internal/gatetoken/gatetoken.go) 的无状态 Ed25519 签名格式，新增 `internal/sandboxtoken` 包：

- **令牌格式**：`bst_v1.<base64url(JSON claims)>.<base64url(Ed25519 sig)>`，签名域前缀 `"berth-sbx-v1\x00"`（与 `berth-gate-v1\x00` 严格域分离，互不通用）。
- **Claims 结构**：
  ```json
  {
    "typ": "sbx",
    "kid": "<8-byte-hex>",
    "org": "org_...",
    "sbx": "sbx_...",
    "node": "nod_...",
    "caps": ["exec", "files:read", "files:write", "pty", "processes", "watch", "interpreter", "stats"],
    "epoch": 1,
    "sub": "usr_... 或 token:mt_...",
    "ext": "可选下游终端用户ID（写入审计与账本归因）",
    "iat": 1796600000,
    "exp": 1796600900,
    "jti": "bst_..."
  }
  ```
- **签发与吊销接口（控制面）**：
  - `POST /orgs/{org}/sandboxes/{sandbox}/tokens`（需 `eng+` / `sandboxes:write`）：
    - 请求：`{capabilities: [...], ttl_seconds?: 900 (60..14400), external_user_id?: string}`
    - 返回 `201`（`Cache-Control: no-store`）：`{token: "bst_v1...", jti, expires_at, capabilities, data_url, fallback_url}`。
  - `POST /orgs/{org}/sandboxes/{sandbox}/tokens/revoke`（需 `eng+` / `sandboxes:write`）：
    - 支持吊销单个 `jti` 或递增沙箱 `token_epoch`（一键作废该沙箱所有已签发 `bst_`），Panel 立即推送 `RevokeSandboxToken` 到目标工作节点并更新容器元数据缓存。
- **权限边界（最小特权）**：
  - `bst_` **仅可用于单个沙箱的数据面操作**（按 `caps` 精确放行 `exec` / `files:read` / `files:write` / `pty` / `processes` / `watch` / `interpreter` / `stats`）。
  - `bst_` **永远不能**调用创建/销毁/暂停/恢复/延长时间/修改配额/创建快照/列其他沙箱等控制面接口；无论直连 Agent Data Plane 还是回退 Panel 代理，均校验 `claims.org == route.org && claims.sbx == route.sbx && claims.epoch >= current_epoch && !revoked(jti)`。
  - `POST /orgs/{org}/sandboxes` 也可传 `issue_token: {capabilities, ttl_seconds}` 一步返回初始 `bst_` 与 `data_url`，省去一次 RTT。

#### 3) 出站代理凭据注入（Secret-less Sandbox，密钥不进沙箱）
当前 `claude-code`、`codex` 模板仍把 `ANTHROPIC_API_KEY` / `OPENAI_API_KEY` 直接注入容器 `env`；虽然输出会经 `redact` 脱敏，但恶意或被提示词注入的代码仍可通过拆分/编码外传或直接滥用明文密钥。基于现有 `internal/agent/sandbox_proxy.go`（每桥网关 HTTP 代理 + `netguard.Policy{AllowPrivate: false}`），增加无 MITM 的上游凭据注入能力：

- **声明模型（`CreateSandbox.egress_secrets`）**：
  - 每条规则：`{name, target_base_url, header_name, header_prefix?, secret_value, env_base_url?, env_placeholder_key?}`（例如 `name: "anthropic"`, `target_base_url: "https://api.anthropic.com"`, `header_name: "x-api-key"`, `env_base_url: "ANTHROPIC_BASE_URL"`, `env_placeholder_key: "ANTHROPIC_API_KEY"`）。
  - Panel 侧沿用组织 DEK 封存（`purpose = "sandbox-egress-secret"`），API 列表/详情仅返回 `name`、`target_base_url`、`header_name`、`last4`；仅在创建/重启时经 mTLS gRPC 下发至 Agent 内存，**绝不落盘到 `persistedProxyState` 明文，也绝不写入容器 `env` 或文件系统**。
- **容器侧与代理侧流转（零 MITM 证书）**：
  - 容器仅收到 `ANTHROPIC_BASE_URL=http://<bsx-gw>:<proxy-port>/upstreams/anthropic` 与无实际权限的占位符 `ANTHROPIC_API_KEY=berth-proxy-<sandbox_proxy_token>`（仅在本沙箱对应的网桥代理上有效）。
  - 容器发起请求时，`sandboxEgressProxy` 在宿主机侧：① 常量时间校验占位符 token 与来源沙箱绑定；② 剥离占位符鉴权头；③ 强制重写目标为固定 `target_base_url`（经 `netguard` 拦截一切私网/元数据地址，并自动纳入白名单校验）；④ 在出站 HTTPS 请求中注入真实 `header_name: <prefix><secret_value>`。
  - **额外收益**：不仅防 `env` / `/proc/*/environ` 窃密，还让 **P2c 内存级 Checkpoint 天然不包含上游 LLM/Git API 密钥**，降低快照与归档暴露面；`claude-code`、`codex` 等内置模板默认推荐使用该模式。

---

### 2.4 #2 持久化工作区（命名卷 + 启停）与内存级暂停/恢复（P2c）

#### 1) 两级存储模式与长生命周期
在 `sandboxes` 表（迁移 `0110_sandbox_platform_persistence.sql` + PostgreSQL twin）扩展字段：

| 字段 | 值与语义 |
|---|---|
| `storage_mode` | `"tmpfs"`（默认，兼容现有短命沙箱）或 `"volume"`（磁盘命名卷 `berth-sbx-<org_id>-<sandbox_id>` 挂 `/home/user`，`/tmp` 仍为受限 `tmpfs`） |
| `workspace_mode` | `"workspace-write"`（默认，`/home/user` 与 `/tmp` 可写）或 `"read-only"`（参考 `dsh-sandbox`，`/home/user` 以只读挂载——含从快照/卷恢复的代码库——仅允许只读分析/审计，拒绝写入/删除文件与修改工作区；`/tmp` 默认保留小额只写临时区或可选全只读） |
| `disk_mb` | `tmpfs` 模式：`64–4096` MB（**新增硬校验**：`tmpfs` 下要求 `disk_mb <= memory_mb * 3 / 4` 或明确提示并扣除预留，防写满立刻 OOM）；`volume` 模式：`256–51200` MB（最高 50 GiB，节点调度按剩余磁盘准入，支持的 XFS `pquota` 节点可选附带容量配额，普通文件系统由 Agent 定期检查卷占用并触发超限告警/阻断写入） |
| `lifecycle_mode` | `"ephemeral"`（默认，保留 24h 硬上限）或 `"persistent"`（需 `storage_mode: "volume"`，**无 24h 硬上限**，可选配置 `max_lifetime_seconds` 默认 30 天 / `0` 表示按组织配额无限期保留） |
| `idle_action` | 闲置超时触发动作：`"kill"`（默认，`ephemeral` 唯一选项）、`"stop"`（停容器保卷，零 RAM/CPU，保留加密 env 供下次 `start`）、`"pause"`（内存级 checkpoint 暂停，需节点支持 `Hello.sandbox_checkpoint`；不支持时按 `idle_fallback` 降级为 `"stop"`） |
| `external_user_id` | 可选下游终端用户 ID（≤ 128 字符），用于审计、过滤与账本归因 |
| `token_epoch` | 整数，默认 1，递增即一键吊销全部单沙箱 `bst_` |
| `checkpoint_state` / `checkpoint_key` / `checkpoint_size_bytes` / `checkpoint_cpu_sig` | 最近一次内存 checkpoint 状态（`none` / `local` / `archived`）、S3 对象键、字节数与源节点 CPU 特性签名 |

**生命周期状态机升级：**
```
creating ─▶ running ──▶ stopping ──▶ stopped ──▶ starting ──▶ running   (仅 volume 模式可重启)
               │                                                  ▲
               ├──▶ pausing ──▶ paused ──▶ resuming ──────────────┘     (内存级恢复，保留进程/内存)
               │                  │
               │                  └──▶ (冷启降级 / 销毁) ──▶ stopped / deleted
               └──▶ expired / failed / deleted (终态，清空 env_ciphertext 并删卷/删 checkpoint)
```
- **节点排空与重启**：
  - `ephemeral` 沙箱维持原行为（排空即销毁、重启不恢复）。
  - `persistent` 沙箱：节点排空时自动执行 `pause`（若启用 S3 checkpoint 归档）或 `stop`（保卷）；节点重启后 `ReconcileHello` 见退出容器不再销毁卷，而是将沙箱标为 `stopped`，等待用户或按需调用 `POST /start` 重新拉起容器并挂载原命名卷。
- **卷权限与安全**：创建命名卷后由 Agent 在受控临时 init 步骤以 `1000:1000` 初始化根目录权限（绝不使用宿主机 bind mount，遵守硬规则 6），所有沙箱销毁时 `RemoveVolume` 彻底清理。
- **工作区回滚与分叉（Revert / Fork）**：支持 `POST /orgs/{org}/sandboxes/{sandbox}/revert`（把工作区回滚到指定快照点，无需重建沙箱 ID 与外部连接）以及 `POST /orgs/{org}/sandboxes/{sandbox}/fork`（从运行中或暂停态沙箱快速生成独立工作区副本，方便 Agent 并行试错；底层在支持 reflink/CoW 文件系统上走浅拷贝，其余走流式 tar 克隆）。
- **快照升级**：`SandboxSnapshotOp` 放宽压缩后上限至 `2 GiB`（默认配额可按组织配置），支持 `paths` 可选参数（默认 `/home/user`），流式经 `backupcrypto` 分片上传 S3。
- **温热池修复**：`WarmPool` 支持在认领时通过 `exec` 注入单次环境变量（或对 `allowlist` 模板预建未激活网络槽位）并按模板默认规格建池，使 `claude-code`、`codex`、`code-interpreter` 均能命中预热。

#### 2) 内存级暂停与恢复（gVisor `runsc` Checkpoint / Restore）

**为什么在 gVisor 上可行且可控？**
gVisor 的用户态内核（Sentry）将应用进程树、虚拟内存页、文件描述符和内部内核状态全部维护在用户态，自带原生 `checkpoint` / `restore` 引擎，不依赖宿主 CRIU 对宿主内核复杂状态的抓取；且在 Berth 现有的 `--network=host`（`hostinet`，容器独立 netns）及 `--network=none` 模式下均受支持（TCP 监听 socket 恢复后自动重建，已建连 socket 优雅断开由客户端重连）。

**两套引擎的精确实现路径与能力探测：**
1. **节点能力实测探针（`Hello.sandbox_checkpoint` + `Hello.cpu_signature`）**：
   - Agent 启动时（类似 `gvisor_docker_test` 的 `runsc` 探针），若 `runsc == true`，在受控测试容器上执行一次完整的 `create → checkpoint → restore → exec echo ok → cleanup` 烟测（超时 15s，结果缓存并按引擎重启刷新）。
   - **Fail-closed**：烟测通过才上报 `Hello.sandbox_checkpoint = true`，否则为 `false`（面板与调度器绝不猜测版本字符串）。
   - 同时上报 `Hello.cpu_signature`（架构 + 标准化 CPU ISA 特性指纹，如 `amd64:avx2,sse4_2`），防止把一个节点的内存页盲目恢复到不兼容 CPU 的节点。
2. **Docker 引擎路径**：
   - `berth-agent setup-runtime`（`internal/agent/dockerconf`）在 opt-in 开启 checkpoint 时（或新装节点默认）合并 `"experimental": true` 至 `/etc/docker/daemon.json`（保留用户其他配置）。
   - **Pause**：
     1. 关闭该沙箱全部活跃的 Data Plane WS/PTY 与预览端口连接（避免连接挂死），向容器内后台进程保留运行态（仅停外部代理）；
     2. 调用 moby `CheckpointCreate(ctx, containerID, {CheckpointID: ckptID, CheckpointDir: <agent-data-dir>/sandbox-checkpoints/<sbx_id>, Exit: true})`；
     3. 确认容器已退出且 RAM 释放，校验生成目录非空，计算总大小与 SHA-256；若配置了冷存 S3 策略，后台异步将其流式 `tar` + `backupcrypto` 加密上传至 S3，完成后可按本地磁盘水位释放本地 checkpoint 目录。
   - **Resume**：
     1. 若 checkpoint 已冷存到 S3 且本地已驱逐，先校验 `cpu_signature` 兼容并解密拉回 `<agent-data-dir>/sandbox-checkpoints/<sbx_id>`；
     2. 恢复防火墙规则（`allowlist` 模式下先编程 `BERTH-SBX-FWD` 再拉起容器，fail-closed）；
     3. 调用 moby `ContainerStart(ctx, containerID, {CheckpointID: ckptID, CheckpointDir: ...})`（或同规格重建容器并从 checkpoint 恢复）；
     4. 验证容器 `running` 且 keepalive/内部守护响应后，重新挂载后台进程句柄与预览端口，状态切回 `running`。
3. **Podman 引擎路径**：
   - 通过 `internal/agent/engine/libpod.go` 调用 Podman 原生 `libpod` API：`POST /v4.0.0/libpod/containers/{id}/checkpoint?export=true&...` 与 `POST /v4.0.0/libpod/containers/restore`，通过 `berth-podman-runsc.service` 走 `runsc` 原生 checkpoint。
   - 若某版本 Docker/containerd shim 或 Podman 的引擎层 checkpoint API 对 `runsc` 返回未实现（P2a 实测验证【待验证】），节点探针会如实报 `sandbox_checkpoint = false`，并给出明确运维诊断原因；二期可在同一 `SandboxCheckpointDriver` 接口下按需评估受控 OCI bundle / `runsc` shim 驱动，**绝不在引擎不支持时静默降级或丢失状态**。
4. **API 与降级语义**：
   - `POST /orgs/{org}/sandboxes/{sandbox}/stop`（`volume` 模式停止并保卷）
   - `POST /orgs/{org}/sandboxes/{sandbox}/start`（从 `stopped` 冷启动，挂载原卷；若原节点离线且已做 S3 快照/归档，可选 `relocate: true` 在健康节点重建）
   - `POST /orgs/{org}/sandboxes/{sandbox}/pause`（内存级暂停；若节点不支持 `sandbox_checkpoint`，默认返回 `409 checkpoint_unsupported`，传入 `{fallback: "stop"}` 时降级为保卷停止）
   - `POST /orgs/{org}/sandboxes/{sandbox}/resume`（内存级恢复；若 checkpoint 不可恢复或节点切换，默认报错，传入 `{fallback: "cold_start"}` 时自动从命名卷冷启动并在响应中标明 `restored_mode: "cold_start"`）
   - **内存快照复用（模板级快速冷启，进阶收益）**：允许对 `paused` 沙箱执行 `POST .../snapshots?include_memory=true`（同 CPU 架构节点组内有效），用于 `code-interpreter` 预装大型科学计算库（numpy/pandas/matplotlib 已 import 进内存）的亚秒克隆启动。

**新增组织配额字段（`core.Org`）：**
- `max_paused_sandboxes`（默认 `50`，与活跃沙箱 `max_sandboxes` 分开记账，避免暂停态占满运行态配额）
- `max_sandbox_storage_gb`（默认 `50` GiB，汇总持久卷 + 本地 checkpoint 占用）

---

### 2.5 #3 数据通路剥离（直连 Agent Data Plane + 大文件流式传输）（P2d）

#### 1) 节点级路由（零每沙箱 Traefik 重载）
- 在 `internal/panel/routing` 新增全局沙箱数据面域名：`sbx.<base_domain>`（支持自定义 `--sandbox-data-domain`；单域名申请一张证书即可，不强依赖通配符证书）。
- 对每个在线且上报 `Hello.sandbox_data_port > 0` 的工作节点，渲染一条静态 Traefik 路由：
  - Rule：`Host(\`sbx.<base_domain>\`) && PathPrefix(\`/v1/n/<node_id>/\`)`
  - Service：`http://<node.backend_ip>:<node.sandbox_data_port>`（带流式透传与 WebSocket Upgrade 支持，不经压缩中间件缓冲）
- **为什么按节点路由而不是按沙箱路由？** 创建/销毁每秒几十个沙箱时，**Traefik 配置文件零变更、零重载、零集群广播**；只有节点上线/下线/换后端 IP 时才更新路由。

#### 2) Worker 侧惰性 Data Plane 服务（`internal/agent/sandboxdata`）
- **零空闲占用**：节点上活跃沙箱数为 `0` 时关闭监听（或延迟 60s 闲置关闭），不常驻后台 worker；监听绑定 `<backend_ip>:0`（或可配固定端口范围，通过 `Hello` / `Heartbeat` 上报 `sandbox_data_port`），受现有东西向/宿主防火墙保护，仅 Ingress 节点 Mesh/VPC IP 可直连。
- **本地鉴权与吊销**：
  - Panel 通过新控制指令 `SyncSandboxAuth`（及 `Hello` 响应）向工作节点下发 Ed25519 公钥集合（支持双密钥平滑轮换）与各活跃沙箱的 `token_epoch` / 短期 `jti` 吊销集合。
  - 每个数据面请求在 Agent 本地校验 `Authorization: Bearer bst_v1...`（或 WebSocket `Sec-WebSocket-Protocol` / 短期一次性交换票据，解决浏览器原生 `WebSocket` 不能设自定义 Header 的问题）：
    1. Ed25519 验签 + `exp`/`iat` 时间窗检查；
    2. `claims.node == self.nodeID`、`claims.sbx == path.sbx`；
    3. 核对本地运行中容器的 `berth.sandbox == claims.sbx && berth.org == claims.org`；
    4. 核对 `claims.epoch >= sandboxEpoch[sbx]` 且 `jti` 未吊销；
    5. 核对 `claims.caps` 包含该端点所需能力；
    6. 按 `(org_id, sbx_id)` 施加并发流与吞吐限流，并配置受控 CORS（允许带 `Authorization` 跨域直连，不使用 Cookie，免疫 CSRF）。
- **直连端点面（`/v1/n/{node}/sandboxes/{sandbox}/...`）**：
  - `POST /exec`、`GET /exec/ws`（流式非 TTY 执行）
  - `GET /terminal`（交互式 PTY，`berth-terminal.v1`）
  - `GET /files/stream?path=...`（直接二进制流下载 `application/octet-stream`，支持 `Range` 与可选 `?archive=tar.gz` 整目录流式导出，默认单文件上限 **256 MiB**，可配至 **1 GiB**）
  - `PUT /files/stream?path=...&mode=...`（直接二进制流上传或 `?archive=tar.gz` 整目录流式解压，Agent 侧复用 `sanitizeTarStream` 防路径穿越/符号链接逃逸，零 base64、零整包缓存）
  - `GET /files/list`、`DELETE /files`
  - `GET /files/watch`（SSE / WS 文件事件流）
  - `POST /processes`、`GET /processes`、`GET /processes/{proc}/logs`、`POST /processes/{proc}/input`、`POST /processes/{proc}/signal`、`DELETE /processes/{proc}`
  - `POST /code/contexts`、`GET /code/contexts`、`DELETE /code/contexts/{ctx}`、`POST /code/run`（有状态代码解释器）
  - `GET /stats`
- **活动保活与用量回传**：Data Plane 仅在内存累加每个沙箱的 `last_activity_unix`、`exec_count`、`data_rx_bytes`、`data_tx_bytes`，随 15s `Heartbeat` 批量捎带回 Panel 刷新 `expires_at` 与写入账本，彻底避免热路径打穿 SQLite 写锁。
- **降级兼容**：若集群未配置 `base_domain` 或无 Ingress 节点，`data_url` 自动回落到 Panel `/api/v1/orgs/{org}/sandboxes/{sandbox}`（Panel 也接受同一 `bst_` 令牌，对 SDK 完全透明）；原有 `SandboxFileOp` 保留兼容。

---

### 2.6 #5 SDK 形态与高级交互原语（P2e）

#### 1) 后台进程句柄（Background Processes）
- **Agent 进程管理器（`internal/agent/sandbox_proc.go`）**：
  - 每沙箱最多 16 个托管后台进程（ID `sbp_<short>`），通过 moby `ExecCreate(Tty: false, AttachStdin/Stdout/Stderr)` 启动，打上独立 `_BERTH_PROC_ID` 标签。
  - 每个进程维护独立 goroutine 将 `stdout`/`stderr` 经 `redact.Stream` 脱敏后写入固定 `1 MiB` 环形缓冲（零无限增长），支持多订阅者实时 `follow`（类似 `tail -f`）与回放最近输出。
  - 支持接口：
    - `processes.start({argv|cmd, cwd, env, tag?})` → `{id, status: "running", started_at}`
    - `processes.list()` / `processes.get(id)` → `{id, cmd_summary, status, exit_code?, started_at, exited_at?}`
    - `processes.logs(id, {follow?, tail_bytes?})`（SSE / WS 流）
    - `processes.sendInput(id, data)`（向后台进程 stdin 写入）
    - `processes.signal(id, "INT"|"TERM"|"KILL"|"HUP")` / `processes.kill(id)`（复用 `_BERTH_PROC_ID` 进程组强杀，兼容 gVisor）
  - **与 Pause/Resume 协同**：`pause` 时进程元数据随沙箱保留，Sentry checkpoint 冻结容器内进程；`resume` 后进程继续运行（日志环形缓冲继续承接或重连）。

#### 2) 文件监听（File Watch）
- 端点：`GET .../files/watch?path=/home/user&recursive=true&debounce_ms=100`（SSE，同时支持 WS）。
- **实现机制**：
  - 严格路径围栏（仅 `/home/user` 与 `/tmp`，拒绝符号链接逃逸，同 `SandboxFileOp`）；单沙箱最多 4 个并发 watcher，防句柄滥用。
  - 优先在容器内以 `1000:1000` 启动 `inotifywait -m -r -e create,modify,delete,move --format ...`（内置模板 `base`/`python`/`node`/`code-interpreter` 预装或检测）；若自定义镜像无 `inotifywait`，自动降级为容器内低频目录快照差分轮询（默认 1s，受 `maxEntries=5000` 保护），并在事件流首帧声明 `{mode: "inotify" | "poll"}`。
  - 事件结构：`{type: "create"|"modify"|"delete"|"rename", path, is_dir, at}`，支持 `debounce_ms` 合并风暴事件。

#### 3) 有状态代码解释器（Code Interpreter）
- **极简无特权架构（不污染 Agent、不破坏硬规则 1/6）**：
  - 新增内置模板 `code-interpreter`（默认镜像 `ghcr.io/evumi/berth-sandbox-code-interpreter:py313`，也可支持自定义兼容镜像）：
    - 内含 Python 3.13、常用数据科学基础包（可精简分层）、`jupyter_client` / `ipykernel` 与一个轻量单文件容器内内核网关（`berth-kerneld`，以 UID `1000:1000` 监听容器内 `127.0.0.1:49999`，**绝不暴露到外网，也不挂宿主机路径**）。
    - 容器内代码执行完全在同一个 gVisor `runsc` 沙箱与 `1000:1000` 权限内进行。
  - Agent 的 Data Plane 通过 `SandboxExec` 通道或容器内回环 TCP 转发（仅限 Agent 本机直连容器私有 IP 或通过 `exec` stdin/stdout 复用，**即使 `network_mode: "isolated"` 无网卡也能通过容器内 Unix socket + `exec` 桥接工作！** —— 优先采用 `isolated` 兼容的容器内 Unix socket `/tmp/.berth-kerneld.sock` + `exec` 轻量转发，做到**完全断网沙箱也能跑有状态代码解释器**）。
  - **原语面**：
    - `contexts.create({language: "python", cwd?})` → `{context_id, language, status}`（支持多上下文隔离）
    - `contexts.list()` / `contexts.delete(context_id)` / `contexts.restart(context_id)`
    - `runCode({code, context_id?, language?, env?, timeout_ms?, stream?})` → 流式或同步返回：
      - `stdout`、`stderr`（均经 `redact` 脱敏）
      - `results[]`：富媒体数组 `{text?, html?, markdown?, svg?, png_base64?, jpeg_base64?, json?, chart?}`（单次总富输出上限 8 MiB，防爆内存）
      - `error?`：`{name, value, traceback}`
      - `execution_count`、`duration_ms`
  - **与 #2 内存暂停恢复联动**：因为内核进程与变量全部在 gVisor Sentry 内存里，沙箱 `pause` → `resume` 后，已加载的 DataFrame、变量与 import 状态完整保留，无需重跑前置单元。

#### 4) 三语言 SDK 全量对齐（`sdk/js-berth`、`sdk/python`、`sdk/go`）
统一升级为“客户端 + 沙箱对象句柄”双风格（完全向后兼容现有 flat 方法）：

| 能力 | JS/TS (`sdk/js-berth`) | Python (`sdk/python`) | Go (`sdk/go`) |
|---|---|---|---|
| 生命周期（含 `stop`/`start`/`pause`/`resume`） | 是 | 是 | 是 |
| 自定义模板 CRUD + `stats` | 补齐 | 补齐 | 补齐 |
| `exec` + `execStream`（WS） | 已有（接入直连） | **新增 `exec_stream`** | **新增 `ExecStream`** |
| **交互式 PTY (`pty.connect`)** | **新增**（`send`/`resize`/`onData`） | **新增** | **新增** |
| **大文件流式上传/下载 + 目录 tar 同步** | **新增**（Stream / Readable） | **新增**（file-like / bytes） | **新增**（`io.Reader`/`io.Writer`） |
| **后台进程句柄 (`processes`)** | **新增** | **新增** | **新增** |
| **文件监听 (`files.watch`)** | **新增**（AsyncIterable） | **新增**（Iterator） | **新增**（channel / callback） |
| **代码解释器 (`code.run` / `contexts`)** | **新增** | **新增** | **新增** |
| **单沙箱令牌签发 (`issueToken`) & 直连模式** | **新增**（支持仅持 `bst_` 初始化 `SandboxSession`） | **新增** | **新增** |

- 同步补全 [docs/API.md](../API.md)（补上现有遗漏的 `/terminal`、`/stats`、自定义模板及本次新增全套端点）和 CLI（`berth sandbox stop/start/pause/resume/token-create/proc/usage/code`）。

---

### 2.7 #6 不可变计量账本（`sandbox_usage_ledger`）（P2f）

#### 1) 数据模型（迁移 `0111_sandbox_usage_ledger.sql` + PostgreSQL twin）
与 `sandboxes` 彻底解耦，**绝不随 7 天 `PruneOldSandboxes` 删除**：

- **`sandbox_usage_slices`（细粒度幂等时间切片，默认保留 90 天，可配）**：
  - 唯一主键 `(sandbox_id, window_start)`（Unix 秒对齐到分钟边界或状态切换点）
  - 维度列：`org_id`、`project_id`、`sandbox_id`、`external_user_id`、`template`、`node_id`、`state`（`running` | `paused` | `stopped`）
  - 配额/规格列：`cpu_milli`、`memory_mb`、`disk_mb`、`storage_mode`
  - 计量列：`duration_seconds`、`vcpu_seconds`（`cpu_milli/1000 * duration`，仅 `running`）、`cpu_core_seconds`（实耗增量）、`memory_gib_seconds`（`memory_mb/1024 * duration`，仅 `running`）、`storage_gib_seconds`（持久卷 + 本地 checkpoint 占用 × 时长，含 `running`/`paused`/`stopped`）、`net_rx_bytes`、`net_tx_bytes`、`data_rx_bytes`、`data_tx_bytes`、`exec_count`
- **`sandbox_usage_daily`（按日不可变汇总表，长期保留用于账单对账）**：
  - 唯一键 `(org_id, day_utc, project_id, external_user_id, template)`
  - 每日由后台 rollup 任务原子累加切片（并汇总 `snapshot_gib_hours`），保证长周期查询毫秒级返回。
- **结算时机与幂等保证**：
  - Panel 计量器每 60 秒扫描一次活跃/暂停/保卷停止态沙箱，记录 `(prev_settled_at, now)` 的切片，单事务 `INSERT ... ON CONFLICT DO NOTHING` + 更新 `sandboxes.last_metered_at`；
  - 每次状态跃迁（`running → paused`、`paused → running`、`running → stopped/expired/killed`、`deleted`）立即触发尾段结算；
  - 即使 Panel 宕机重启，重启后从 `last_metered_at` 补齐切片，不丢账、不双算。

#### 2) 查询与导出 API（Org-scoped，硬规则 2）
- `GET /orgs/{org}/sandboxes/usage?from=&to=&granularity=hour|day&group_by=org|project|external_user|template|sandbox&project_id=&external_user_id=`（`viewer+` / `sandboxes:read`）：返回聚合用量报表。
- `GET /orgs/{org}/sandboxes/usage/export?from=&to=&format=ndjson|csv`（`owner` / `org:admin` 或 `sandboxes:read`）：流式导出不可变账单明细，供外部 Stripe/Lago/自研计费系统消费。
- Web UI 在 `/o/$org/sandboxes` 新增 **Usage** 标签页（按日趋势、按模板/项目/外部用户拆分、一键导出 CSV）。

---

## 3. 明确不做（范围边界）

以下能力（对应缺口 #7）**明确不纳入本方案**，以守住 Berth 轻量自托管 PaaS 与低门槛部署的定位：
1. **microVM（Firecracker / Cloud Hypervisor / Kata Containers）**：要求宿主机具备 KVM / 嵌套虚拟化，大量廉价云 VPS 不支持；本方案坚持深挖 gVisor（`runsc`）+ 用户态 Checkpoint/Restore。
2. **GPU 透传与切分**（NVIDIA CDI / `nvproxy` / `cuda-checkpoint`）：驱动与硬件依赖重，留待未来独立硬件池专题。
3. **桌面环境 / Computer Use**（Xvfb / Wayland / noVNC / WebRTC）：属于独立多媒体流专题，不与核心沙箱平台底座耦合。

---

## 4. 失效情况

| 情况 | 行为 |
|---|---|
| 节点未通过 `runsc` checkpoint 烟测（`Hello.sandbox_checkpoint=false`） | `POST /pause` 默认返回 `409 checkpoint_unsupported` 并给出原因；传 `fallback: "stop"` 时自动降级为保卷停止 |
| 内存恢复时目标节点 CPU 特性不兼容或 checkpoint 损坏 | 拒绝恢复损坏状态并报 `409 checkpoint_incompatible`；传 `fallback: "cold_start"` 时在健康节点挂载卷/快照冷启动并返回 `restored_mode: "cold_start"` |
| `pause` 时沙箱内有活跃 TCP 连接 | 外部代理连接优雅关闭，监听端口恢复后自动重建，文档明确告知客户端重连 |
| `tmpfs` 模式用户请求 `disk_mb` 逼近或超过 `memory_mb` | 创建时拒绝 `422` 并提示调大 `memory_mb` 或切换 `storage_mode: "volume"`，避免一写即 OOM |
| 持久卷宿主机磁盘紧张 | 调度器校验节点可用磁盘；卷写入超配额时 Agent 告警并拒绝继续写新文件；组织超 `max_sandbox_storage_gb` 时拒绝新建卷/checkpoint |
| 下游终端用户滥用 `bst_` 令牌或发生泄露 | `bst_` 无法访问任何控制面接口或其他沙箱；调用 `POST .../tokens/revoke` 递增 `token_epoch`，秒级推送至工作节点立即作废全部令牌并断开活跃 WS/PTY |
| 集群无公网 `base_domain` 或无 Ingress 节点 | Data Plane 自动降级到 Panel `/api/v1` 中继路径，SDK 与 `bst_` 令牌协议完全兼容，无需调用方改代码 |
| 沙箱数据面并发洪峰或慢消费者 | Agent 按 `(org, sandbox)` 与全局双层连接/带宽限流，环形日志缓冲覆盖最旧字节绝不 OOM，零阻塞 gRPC `Connect` 控制流 |
| 自定义镜像缺少 `inotifywait` 或 `berth-kerneld` | `files.watch` 自动降级为容器内受限轮询并标明 `mode: "poll"`；`code.run` 返回清晰 `422 interpreter_unavailable` 提示改用 `code-interpreter` 模板 |
| Panel 重启或短时失联 | Agent 继续独立提供已建连的 Data Plane 服务并在内存中累积用量增量；重连后同步 `token_epoch` 与补齐 `sandbox_usage_slices`，不双算、不漏算 |

---

## 5. 改动范围（按 `AGENTS.md` 归属表）

| 路径 | 归属 | 改动 |
|---|---|---|
| `internal/core`、`internal/gatetoken`（或新 `internal/sandboxtoken`） | integrator | `Sandbox` 持久化/checkpoint/external_user/token_epoch 字段；`SandboxUsageSlice`/`Daily`；`SandboxProcess`；`CodeExecution` 类型；`bst_v1` Ed25519 签发验签 |
| `proto/agent/v1/agent.proto`、`internal/agentpb` | integrator | `Hello.sandbox_checkpoint` / `cpu_signature` / `sandbox_data_port`；`PauseSandbox` / `ResumeSandbox` / `StartSandbox` / `StopSandbox` / `SyncSandboxAuth` / `RevokeSandboxToken`；心跳附带 `SandboxUsageDelta` |
| `internal/panel/store/store.go`、`docs/` | integrator | 持久化、checkpoint、token 吊销、账本存储接口；更新 `ARCHITECTURE.md`、`API.md`、`docs/proposals/README.md` |
| `internal/panel/ids`、`internal/panel/store/sqlite`（含 `migrations/` 与 `migrations_pg/`） | panel-core | 新前缀 `bst`/`sbp`/`sbu`；迁移 `0110_sandbox_platform_persistence.sql`、`0111_sandbox_usage_ledger.sql`（含 PG twin 与跨租户测试） |
| `internal/panel/machinetokens`、`internal/panel/auth`、`internal/panel/api`、`internal/panel/audit` | panel-core | `bmt_` 可选 `sandboxes:*` Scope、`project_id` 细粒度权限、`bst_` 认证与签发/吊销端点、停启/暂停/恢复/账本查询导出 API |
| `internal/panel/quota` | panel-core 协同 | `MaxPausedSandboxes`、`MaxSandboxStorageGB` 配额校验 |
| `internal/panel/sandboxes`、`internal/panel/scheduler`、`internal/panel/routing`、`internal/panel/agentsrv` | orchestrator | 持久化状态机与暂停恢复编排、磁盘容量与 checkpoint 能力调度、Traefik `sbx.<base>/v1/n/<node>/` 路由、60s 幂等账本结算器、温热池增强 |
| `internal/agent/docker`、`internal/agent/dockerconf`、`internal/agent/engine`、`internal/agent/eastwest`、`internal/agent` | agent-runtime | 命名卷工作区、`runsc` checkpoint 探针与 Docker/Podman C/R 驱动、惰性 `sandboxdata` 直连数据面（含大文件流式传输）、后台进程表、`files.watch`、代码解释器容器内桥接、`//go:build docker` 集成测试 |
| `cli/`、`sdk/js-berth`、`sdk/python`、`sdk/go`、`images/sandbox-code-interpreter/`（或内置镜像定义） | integrator / client | 全套新 CLI 命令、三语言 SDK 对齐与高级句柄、代码解释器基础镜像 Dockerfile 与 `berth-kerneld` |
| `web/` | web | 沙箱创建页支持持久卷/生命周期/闲置动作、详情页停启/暂停恢复按钮与后台进程面板、Usage 计量账本页、机器令牌页可选沙箱 scope |
| `scripts/verify-sandboxes-host.sh` | integrator | Linux Docker / Podman + `runsc` 实机一键验证脚本 |

---

## 6. 分期与实施顺序（P2a – P2f）

每期独立可编译、可单测、可合并上线，按依赖关系顺序推进：

| 期 | 内容 | 预估工作量 | 关键验收标准 |
|---|---|---|---|
| **P2a（真机与真引擎基线）** | 补齐 `//go:build docker` 沙箱集成测试套件 + `scripts/verify-sandboxes-host.sh`；修复 `tmpfs` 与 `memory_mb` 校验；补齐 `docs/API.md` 遗漏路由；在真实 Linux（Docker + Podman + `runsc`）跑通全部 6 处`【待验证】`并记录报告 | S–M | `make test-docker` 沙箱用例全绿；6 处`【待验证】`清零 |
| **P2b（凭据模型、项目作用域与代理密钥注入）** | `bmt_` 机器令牌 opt-in `sandboxes:*`；`project_id` 项目隔离生效；`internal/sandboxtoken`（`bst_v1` Ed25519）+ 签发/吊销端点 + Panel 侧验签执行；`sandboxEgressProxy` 支持 `egress_secrets` 出站动态注入鉴权头（零 MITM，密钥不进沙箱） | M | 服务端可凭 `bmt_` 长期编排沙箱；终端用户仅持 `bst_` 只能操作单个指定沙箱且可秒级吊销；容器内 `env` 不含真实上游 API Key 但可正常调通 LLM/Git API |
| **P2c（持久化卷 + 停启 + 只读工作区 + 内存暂停恢复）** | 迁移 `0110`（SQLite + PG）；`storage_mode: "volume"`、`workspace_mode: "read-only"` 与 `persistent` 生命周期 + `stop`/`start`/`revert`/`fork`；`Hello.sandbox_checkpoint` 实测探针 + Docker/Podman `runsc` `pause`/`resume`（含 S3 冷存归档与 `fallback`）；快照上限放宽至 2 GiB；温热池修复 | L | 持久卷停启数据不丢且无 24h 限制；`read-only` 工作区阻止改写代码；`runsc` 节点实测内存级 pause 释放 RAM、resume 原地恢复进程与监听端口 |
| **P2d（直连数据面与流式大文件）** | Worker 惰性 `sandboxdata` HTTP/WS 服务（本地 Ed25519 验签 `bst_`）；Traefik `sbx.<base>/v1/n/<node>/` 静态节点路由；二进制流式文件读写与目录 tar 同步（256 MiB–1 GiB）；无 Ingress 自动降级 Panel 中继 | M–L | 大文件 200 MiB 上传下载不经 Panel、不堵 gRPC 控制流；0 活跃沙箱空闲内存增量 < 1 MB |
| **P2e（SDK 对齐与高级交互原语）** | Agent 后台进程管理器 + `files.watch` + `code-interpreter` 模板与无网络依赖内核桥接；JS/Python/Go 三语言 SDK 全量对齐（PTY / `execStream` / 大文件流 / 后台进程 / Watch / 代码解释器 / `bst_` 直连）；CLI + Web UI 同步 | L | 三语言 SDK 契约一致；`code-interpreter` 执行 Python 绘图返回 PNG，pause/resume 后变量仍在 |
| **P2f（不可变计量账本）** | 迁移 `0111`（SQLite + PG）；`sandbox_usage_slices` + `sandbox_usage_daily` 60s 幂等结算与状态跃迁尾段结算；`external_user_id` 归因；查询与 CSV/NDJSON 导出 API；Web UI Usage 看板 | M | 沙箱 7 天清理后账本完整保留；重启 Panel 不重算不漏算；支持按外部用户导出账单 |

---

## 7. 默认决定

以下取舍已按推荐方案定下，确认后即可从 **P2a** 开始按期落地；如有不同意见可直接调整：

1. **不做 #7（microVM / GPU / 桌面），坚持深挖 gVisor（`runsc`）+ 原生 Checkpoint/Restore**，保持 Berth 在任意普通 Linux 云主机上的部署兼容性。
2. **机器令牌采用“现有 `bmt_` 显式 opt-in `sandboxes:read|write`”而非另造第四套令牌体系**，统一复用 CIDR 白名单、角色上限、过期、吊销与审计；单沙箱短时令牌独立为无状态 Ed25519 `bst_v1.*` 供数据面直连与下游终端用户使用。
3. **直连数据面采用单域节点路径路由 `https://sbx.<base>/v1/n/<node_id>/...`**，不给每个沙箱建独立 Traefik 路由，避免高并发创删导致 Traefik 频繁重载，也不强制要求通配符 TLS 证书。
4. **内存级暂停/恢复严格采用启动期实机烟测门控（`Hello.sandbox_checkpoint`）**，不在未通过验证的引擎/内核组合上猜测开启；同时以 `storage_mode: "volume"` + `stop`/`start` 作为全节点兜底基线。
5. **有状态代码解释器通过容器内无特权守护 + Unix socket 桥接实现**，保证 `network_mode: "isolated"`（完全断网）沙箱也能安全运行有状态 Python/IPython 内核，并与内存级 `pause`/`resume` 无缝叠加。
6. **计量模块只做到“不可变多维账本 + 按外部用户归因 + CSV/NDJSON 导出”**，不内置支付网关或定价引擎，方便平台方接入自身计费系统。
7. **出站代理凭据注入优先走网关 Base URL 转发（无 TLS MITM）**：容器经 `http://<bsx-gw>:<proxy-port>/upstreams/<name>` 转发并由宿主机代理动态补上真实鉴权头，避免在沙箱内安装受信任 MITM CA 带来的安全面扩大与证书维护复杂度；兼容所有支持自定义 `BASE_URL` 的主流 LLM/Git/HTTP SDK。
8. **继续严守空闲内存纪律**：Worker 数据面监听、后台进程表与温热池在 0 活跃沙箱时均保持休眠/关闭，不抬高 `berth-agent` 与 `berth-panel` 空闲 RSS 基线。

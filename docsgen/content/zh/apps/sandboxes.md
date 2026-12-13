---
nav: 隔离沙箱
summary: 用于不可信代码执行与 agent 工具调用的短生命周期 gVisor 隔离沙箱——涵盖 CLI、MCP、文件读写、交互式终端、预览端口、快照与 SDK
---
# 隔离沙箱

Berth 隔离沙箱是短生命周期、强隔离的容器执行环境，适用于不可信代码执行、自动化 agent 工具调用、临时构建验证和 Web 预览。它直接运行在现有 Berth 工作节点（Docker 或 Podman）上，空闲时不额外占用常驻内存。

## 安全边界与生命周期 {#security}

每个沙箱在创建时默认启用全套安全约束：

| 隔离维度 | 默认策略 | 说明 |
|---|---|---|
| 内核隔离 | **gVisor (`runsc`)** | 默认强制使用用户态内核隔离。除非平台管理员通过 `platform sandbox-settings-set --allow-standard-runtime=true` 显式允许，否则标准运行时（`runc`/`crun`）会被直接拒绝（`403`）。 |
| 权限与用户 | `UID 1000:1000`、`CapDrop: ALL`、`no-new-privileges` | 禁止宿主机 bind mount、禁止挂载容器引擎 socket、禁止 `--privileged`。 |
| 文件系统 | 只读根文件系统 + 限容 `tmpfs`（`/home/user`、`/tmp`） | 防止写满宿主机磁盘（`disk_mb` 范围 `64–4096 MiB`）。可选 `rootfs_mode=writable` 以支持 `apt`/`apk` 安装系统包，但仍保持 `UID 1000:1000`、`CapDrop: ALL` 与限容工作区。 |
| 网络隔离 | **`isolated`（完全断网）** | 无网卡、无 DNS、零外联。可选 `internet`（仅公网出站，iptables 阻断内网/Mesh/元数据 `169.254.169.254`/面板接口；Podman 下每个沙箱独立 L2 网桥防同节点互通）或 `allowlist`（宿主机认证 HTTP/HTTPS 代理白名单 + 阻断直连 TCP/UDP/DNS 绕过）。 |
| 环境变量密钥 | 只写加密存储（仅返回 `last4`） | 私有环境变量的明文、Base64、URL 编码形式以及代理凭据都会在 `exec`、交互终端与 `file-read` 返回前自动脱敏为 `***`。 |
| 存活周期 | 闲置超时 `60–3600` 秒（默认 `300` 秒），**最长 24 小时硬上限** | 每次命令执行、文件操作或终端输入自动刷新闲置计时；已结束的沙箱记录保留 **7 天** 供审计回溯，之后自动清理。 |

## 内置模板与自定义模板 {#templates}

创建沙箱时可用 `--template <key>` 选择内置模板、`--template-id <stpl_...>` 使用组织保存的自定义模板，或用 `--image <ref>` 指定一次性公开/私有仓库镜像：

| 模板键 | 镜像 | 适用场景 |
|---|---|---|
| `claude-code` | `docker/sandbox-templates:claude-code-minimal` | 预装 Anthropic Claude Code CLI 与 Git（默认预设 Anthropic/GitHub/npm 白名单与 `ANTHROPIC_API_KEY`） |
| `codex` | `docker/sandbox-templates:codex` | 预装 OpenAI Codex CLI、Node.js、Python 3 与 Git（默认预设 OpenAI/GitHub/npm 白名单与 `OPENAI_API_KEY`） |
| `alpine` | `alpine:3.21` | 极简 musl/BusyBox Linux（约 3.6 MB），冷启动最快 |
| `void` | `ghcr.io/void-linux/void-musl:latest` | 极简 musl Void Linux（约 19.5 MB，内置 `xbps`） |
| `debian` | `debian:bookworm-slim` | 极简 Debian 12 glibc Linux（约 28 MB） |
| `arch` | `archlinux:base` | 极简滚动 Arch Linux 基础镜像（内置 `pacman`） |
| `base` | `ubuntu:24.04` | 通用 Ubuntu Linux 工具环境 |
| `python` | `python:3.13-slim` | Python 脚本、数据分析、代码执行 |
| `node` | `node:22-slim` | Node.js 22 LTS 应用与脚本 |
| `bun` | `oven/bun:1-slim` | 高速 JS/TS 运行与构建 |
| `go` | `golang:1.25-alpine` | Go 编译与测试 |
| `rust` | `rust:1.86-slim` | Rust 与 Cargo 工具链 |

### 组织自定义模板

每个组织最多可保存 50 个可复用的自定义模板（`stpl_...`），将镜像、私有 Registry 凭据、默认 CPU/内存/磁盘/PIDs 上限、网络模式与域名白名单、文件系统模式、闲置超时以及只写加密默认环境变量（查询仅返回键名和 `last4`）打包成预设：

```bash
# 保存一个带域名白名单与加密环境变量的 Arch Linux 自定义模板
berth sandbox template-create --name arch-tools \
  --description "Minimal Arch Linux with package mirror allowlist" \
  --image archlinux:base \
  --cpu-milli 1500 --memory-mb 1024 \
  --network-mode allowlist --egress-allowlist archlinux.org,github.com \
  --env '{"BUILD_TOKEN":"secret-value"}'

# 同时列出内置模板与组织自定义模板
berth sandbox templates

# 基于自定义模板启动沙箱（启动时仍可按需覆盖配额或追加环境变量）
berth sandbox create --name build-check --template-id stpl_01abc --memory-mb 2048

# 更新或删除自定义模板
berth sandbox template-update --template stpl_01abc --network-mode isolated
berth sandbox template-delete --template stpl_01abc
```

## CLI 使用指南 {#cli}

### 1. 登录并申请沙箱权限范围

`sandboxes:write` 属于高风险权限范围（授权页需要密码二次确认，单次授权最长 24 小时）：

```bash
# 只读查看沙箱列表、模板和快照
berth login --scopes sandboxes:read

# 完整操作（创建、执行命令、交互终端、读写文件、开放预览端口、快照、销毁）
berth login --scopes sandboxes:read,sandboxes:write
```

在 CI/CD 或无人值守 Agent 环境中，组织所有者可签发带 `sandboxes:read,sandboxes:write` 权限的机器令牌（`bmt_...`，需全项目 `eng` 角色）：

```bash
berth org machine-token-create --name ci-sandbox --role eng \
  --scopes sandboxes:read,sandboxes:write --expires-days 30
```

### 2. 创建沙箱、执行命令与连接交互式终端

```bash
# 查看内置模板与平台限制
berth sandbox templates

# 创建完全断网的 Python 沙箱（默认 gVisor、isolated、只读根文件系统）
berth sandbox create --name py-eval --template python --idle-timeout-seconds 600

# 创建域名白名单沙箱（仅允许通过代理访问 PyPI 和 GitHub）
berth sandbox create --name pkg-test --template python \
  --network-mode allowlist --egress-allowlist pypi.org,files.pythonhosted.org,github.com \
  --env '{"API_KEY":"secret-value"}'

# 以 argv 数组方式执行（无 shell 拼接）或运行 shell 片段
berth sandbox exec --sandbox sbx_01abc --argv '["python3","-c","print(6*7)"]'
berth sandbox exec --sandbox sbx_01abc --cmd 'ls -la /home/user' --timeout-ms 15000

# 打开交互式 PTY 终端（与 berth service terminal 相同的 WebSocket PTY 协议）
berth sandbox terminal --sandbox sbx_01abc --shell bash
```

### 3. 读写与管理工作区文件

所有文件操作均在容器内以 `UID 1000:1000` 执行，并严格限制在 `/home/user` 和 `/tmp` 之内（指向目录外的符号链接、FIFO 管道与设备文件均会被拒绝）：

```bash
# 写入文件（自动创建不存在的嵌套目录）
berth sandbox file-write --sandbox sbx_01abc \
  --path /home/user/app/main.py \
  --content 'print("hello from berth sandbox")' \
  --mode 0644

# 递归列出目录（深度 1–4）
berth sandbox file-list --sandbox sbx_01abc --path /home/user --depth 3

# 读取文件（支持 utf8 或 --encoding base64，私有环境变量自动脱敏）
berth sandbox file-read --sandbox sbx_01abc --path /home/user/app/main.py

# 删除文件或目录
berth sandbox file-delete --sandbox sbx_01abc --path /home/user/app
```

### 4. 临时 HTTPS 预览端口

每个运行中的沙箱最多同时暴露 2 个 TCP 端口，自动分配临时 HTTPS 地址（`<short>-<port>.<org>.preview.<base-domain>`）。预览端口**默认开启访问保护**，仅组织成员通过 Berth Gate 登录或携带一次性 `access_token` 方可访问：

```bash
# 在沙箱内启动 Web 服务后开放 8080 端口（默认 protected=true）
berth sandbox port-expose --sandbox sbx_01abc --container-port 8080 --protected=true
# -> 返回预览 url 与仅展示一次的 access_token (bsx_...)

# 脚本访问受保护预览（Edge 会在转发给沙箱前剥离该请求头）
curl -H "X-Berth-Sandbox-Token: bsx_..." https://<short>-8080.<org>.preview.example.com/

# 浏览器访问可使用 ?_berth_sandbox_token=bsx_...，Edge 会 302 换发 __Host-berth_sandbox Cookie 并清理 URL

# 撤销端口（销毁或删除沙箱时也会立即撤销所有预览路由）
berth sandbox port-unexpose --sandbox sbx_01abc --port 8080
```

### 5. 加密工作区快照与生命周期管理

当组织已配置 S3 备份目标时，可将 `/home/user`（上限 256 MiB）打包加密保存为快照，后续快速恢复到新沙箱中：

```bash
# 保存当前工作区快照
berth sandbox snapshot-create --sandbox sbx_01abc --name deps-installed

# 查看快照并从快照创建新沙箱
berth sandbox snapshots
berth sandbox create --name py-warm --template python --from-snapshot-id sbs_01xyz

# 延长闲置超时、立即销毁容器、删除记录
berth sandbox timeout --sandbox sbx_01abc --idle-timeout-seconds 1800
berth sandbox kill --sandbox sbx_01abc --reason "done"
berth sandbox delete --sandbox sbx_01abc
```

### 6. 组织配额与平台策略

```bash
# 调整组织沙箱配额（组织所有者）
berth org update --max-sandboxes 20 --max-sandbox-cpu-milli 16000 --max-sandbox-memory-mb 16384

# 查看或配置平台默认策略（平台管理员）：后台模板预拉与按需温热池
berth platform sandbox-settings
berth platform sandbox-settings-set \
  --allow-standard-runtime=false \
  --prepull-templates python,node,alpine \
  --warm-pool '{}'
```

## MCP 接入指南 {#mcp}

沙箱命令直接复用 Berth 现有的 MCP 工具（`berth_search`、`berth_read`、`berth_write`），无需膨胀工具列表。客户端基础配置请先参考[连接 MCP](/docs/mcp/connect)。

### 1. 开启高风险命令并授予沙箱权限范围

创建沙箱与在容器内执行任意命令需要高风险权限范围 `sandboxes:write`，因此接入 MCP 时需显式开启高风险模式：

:::tabs 选择接入方式
### stdio（本机 `berth mcp`）

```bash
# 建议为 Agent 使用独立配置目录，只授予沙箱相关权限范围
BERTH_CONFIG_DIR=~/.config/berth-sandbox-agent \
  berth login --name sandbox-agent --scopes sandboxes:read,sandboxes:write

# Claude Code 接入
claude mcp add berth-sandbox -- env BERTH_CONFIG_DIR=~/.config/berth-sandbox-agent \
  berth mcp --enable-high-risk
```

### Streamable HTTP（远程 `/mcp`）

在 MCP 客户端配置远程地址 `https://berth.example.com/mcp?high_risk=1`，并在浏览器 OAuth 同意页勾选 `sandboxes:read` 与 `sandboxes:write`（需要输入密码确认，有效期最长 24 小时）。
:::

若未开启 `--enable-high-risk` / `?high_risk=1`，Agent 仍可通过 `berth_read` 调用只读命令（`sandbox templates`、`sandbox list`、`sandbox get`、`sandbox snapshots`），而 `sandbox create`、`sandbox exec`、`sandbox file-*`、`sandbox port-*`、`sandbox kill` 和 `sandbox snapshot-*` 会保持隐藏。

### 2. 典型 AI Agent 执行闭环

1. **检索沙箱命令与参数**（`berth_search`）：
   ```json
   { "tool": "berth_search", "arguments": { "query": "sandbox" } }
   ```
2. **创建断网沙箱**（`berth_write`）：
   ```json
   {
     "tool": "berth_write",
     "arguments": {
       "command": "sandbox create",
       "params": {
         "org": "org_example",
         "name": "agent-eval",
         "template": "python",
         "network_mode": "isolated",
         "idle_timeout_seconds": 300
       }
     }
   }
   ```
3. **写入代码到 `/home/user`**（`berth_write`）：
   ```json
   {
     "tool": "berth_write",
     "arguments": {
       "command": "sandbox file-write",
       "params": {
         "org": "org_example",
         "sandbox": "sbx_01abc",
         "path": "/home/user/solve.py",
         "content": "print(sum(range(101)))\n"
       }
     }
   }
   ```
4. **执行代码并读取结果**（`berth_write`，标记为 `destructive: true` 方便客户端逐次确认）：
   ```json
   {
     "tool": "berth_write",
     "arguments": {
       "command": "sandbox exec",
       "params": {
         "org": "org_example",
         "sandbox": "sbx_01abc",
         "argv": ["python3", "/home/user/solve.py"],
         "timeout_ms": 15000
       }
     }
   }
   ```
5. **任务结束后立即销毁**（`berth_write`）：
   ```json
   {
     "tool": "berth_write",
     "arguments": {
       "command": "sandbox kill",
       "params": { "org": "org_example", "sandbox": "sbx_01abc", "reason": "task complete" }
     }
   }
   ```

### 3. MCP 安全防护机制

- **不暴露交互式 PTY**：`sandbox terminal` 仅限 CLI 与 Web 控制台使用；MCP 侧统一使用结构化的 `sandbox exec`。
- **预览访问令牌自动遮蔽**：通过 MCP 调用 `sandbox port-expose` 会照常开放预览并返回 `url`，但一次性 `access_token` 会被替换为 `<withheld over MCP>`，避免凭据进入模型上下文。
- **输出与文件读取自动脱敏**：创建沙箱时注入的私有环境变量在 `sandbox exec` 输出与 `sandbox file-read` 内容中均会自动脱敏。
- **防提示注入外泄**：默认使用 `network_mode: "isolated"` 完全断网；确需拉取依赖时推荐使用 `network_mode: "allowlist"` 仅放行指定域名。
- **完整审计记录**：所有 MCP 沙箱写入与执行调用都会记录 `mcp.tool_called` 以及对应的沙箱审计事件（`sandbox.create`、`sandbox.exec`、`sandbox.file_read`、`sandbox.kill`），绝不记录命令参数、文件内容或密钥值。

## 官方 SDK {#sdks}

官方提供 Go（`sdks/go`）、JavaScript/TypeScript（`@evumi/berth`）和 Python（`berth-sdk`）类型化客户端，封装了沙箱创建、命令执行、流式输出、文件读写、预览端口、快照和销毁操作：

:::tabs 选择语言
### TypeScript / JavaScript

```ts
import { Berth } from '@evumi/berth'

const berth = new Berth({ baseUrl: 'https://berth.example.com', token: process.env.BERTH_TOKEN! })
const sbx = await berth.sandboxes.create('org_example', { template: 'python', network_mode: 'isolated' })
try {
  await berth.sandboxes.writeFile('org_example', sbx.id, { path: '/home/user/run.py', content: 'print(2 + 2)\n' })
  const res = await berth.sandboxes.exec('org_example', sbx.id, { argv: ['python3', '/home/user/run.py'] })
  console.log(res.stdout) // 4
} finally {
  await berth.sandboxes.kill('org_example', sbx.id)
}
```

### Python

```python
import os
from berth import Berth

client = Berth(base_url="https://berth.example.com", token=os.environ["BERTH_TOKEN"])
sbx = client.sandboxes.create("org_example", template="python", network_mode="isolated")
try:
    client.sandboxes.write_file("org_example", sbx.id, path="/home/user/run.py", content="print(2 + 2)\n")
    res = client.sandboxes.exec("org_example", sbx.id, argv=["python3", "/home/user/run.py"])
    print(res.stdout)  # 4
finally:
    client.sandboxes.kill("org_example", sbx.id)
```

### Go

```go
sbx, err := client.Sandboxes.Create(ctx, orgID, berth.SandboxCreateRequest{
    Template:    "python",
    NetworkMode: "isolated",
})
if err != nil {
    return err
}
defer client.Sandboxes.Kill(ctx, orgID, sbx.ID, "done")

res, err := client.Sandboxes.Exec(ctx, orgID, sbx.ID, berth.SandboxExecRequest{
    Argv: []string{"python3", "-c", "print(2 + 2)"},
})
```
:::

## 相关文档 {#related}

- [沙箱 CLI 命令参考](/docs/commands)（搜索 `sandbox`）
- [从隔离沙箱直接发布静态站点](/docs/apps/static-sites#sandbox)
- [连接 MCP](/docs/mcp/connect)
- [授权与权限范围](/docs/mcp/authorization)
- [密钥与只读模式](/docs/mcp/secrets)

---
nav: 连接 MCP
summary: Streamable HTTP 和 stdio、客户端配置、工具、提示、资源与审计
---
# 连接 MCP

Berth 是一个 MCP 服务器。agent 在连接者本人的权限内查看和操作它。

## 两种接入方式 {#transports}

| 方式 | 地址 | 登录 | 适用场景 |
|---|---|---|---|
| Streamable HTTP | `https://berth.example.com/mcp` | 浏览器里 OAuth 2.1 授权，或 `berth login` 的令牌 | agent 在别处运行，或不想安装 CLI。 |
| stdio | `berth mcp` | 沿用 `berth login` 的凭据 | agent 在本机运行。 |

两种方式提供同样的工具、资源和提示。每次调用都是用调用者自己的令牌发出的普通 `/api/v1` 请求，所以角色、权限范围、组织绑定（其他组织的 ID 是“不存在”）、限流和审计记录都与 CLI 和网页界面一致。

## 连接客户端 {#clients}

:::tabs 选择客户端
### Claude Code

终端：

```bash
claude mcp add --transport http berth https://berth.example.com/mcp

# 本机，已 berth login
claude mcp add berth -- berth mcp

# 只读
claude mcp add berth-ro -- berth mcp --read-only
```

### Claude Desktop

远程：设置，Connectors，添加自定义连接器。名称填 `Berth`，URL 填 `https://berth.example.com/mcp`。Claude Desktop 会打开面板的同意页。

本地，写在 `claude_desktop_config.json`（macOS：`~/Library/Application Support/Claude/`，Windows：`%APPDATA%\Claude\`）：

```json
{
  "mcpServers": {
    "berth": { "command": "berth", "args": ["mcp"] }
  }
}
```

### Cursor

`~/.cursor/mcp.json`（所有项目）或 `.cursor/mcp.json`（单个项目）：

```json
{
  "mcpServers": {
    "berth": { "url": "https://berth.example.com/mcp" }
  }
}
```

本地服务器用 `{"mcpServers": {"berth": {"command": "berth", "args": ["mcp"]}}}`。

### VS Code

工作区里的 `.vscode/mcp.json`（GitHub Copilot 的 agent 模式），或在命令面板运行 MCP: Add Server：

```json
{
  "servers": {
    "berth": { "type": "http", "url": "https://berth.example.com/mcp" }
  }
}
```

本地服务器用 `{"servers": {"berth": {"type": "stdio", "command": "berth", "args": ["mcp"]}}}`。

### Codex

`~/.codex/config.toml`，然后运行 `codex mcp login berth`：

```toml
[mcp_servers.berth]
url = "https://berth.example.com/mcp"
```
:::

任何支持 Streamable HTTP 和 MCP 授权规范的客户端都一样。不支持 OAuth 的客户端可以发送 `Authorization: Bearer <token>`，令牌来自 `berth login`，有效期一小时，`berth mcp` 会自动刷新。

## 授权 {#auth}

1. 未认证的请求得到 `401`，响应头指向受保护资源的元数据。
2. 元数据给出面板的授权服务器 `/oauth`：PKCE `S256`，仅公开客户端。
3. 客户端用元数据文档 URL 标识自己，或动态注册，然后走授权码加 PKCE。
4. 在同意页选择组织和权限范围。高风险权限需要密码，最长一天；`terminal` 和 `platform:admin` 不授予第三方客户端。
5. 得到的令牌只绑定 `/mcp`，`/api/v1` 不接受。

能做的事 = 你的角色 ∩ 授权的权限范围 ∩ 授权的组织。详见[授权与权限范围](/docs/mcp/authorization)。

## 七个工具 {#tools}

服务器不是每条路由一个工具，而是在 CLI 的命令表之上提供七个工具。新的 CLI 命令不需要新工具就能用于 MCP，工具列表也保持很短。

| 工具 | 类型 | 说明 |
|---|---|---|
| `berth_context` | 只读 | 你的用户、已授权的组织和权限范围、默认值、服务器模式 |
| `berth_search` | 只读 | 查找命令及其参数、权限范围、所属工具，以及各自的 `destructive` 和 `idempotent` 提示 |
| `berth_read` | 只读 | 执行一条只读命令，或在 `calls` 里一次最多 10 条 |
| `berth_logs` | 只读 | 最近的运行日志（`tail` 最多 2000）或一次部署的构建日志，不持续跟随 |
| `berth_write` | 会改动 | 执行一条有改动的命令，客户端应逐次确认 |
| `berth_deploy` | 会改动 | 部署，或用 `rollback_of` 回滚，并跟到结束 |
| `berth_publish_static` | 会改动 | 创建、整包替换或增量修补静态站点并跟到上线（详见[静态站点与 Artifact 发布](/docs/apps/static-sites#ai-publish)） |

所有工具的 `openWorldHint` 都是 `false`：它们只访问 Berth 面板。每个[命令页](/docs/commands)都说明由哪个工具执行。

## 密钥 {#secrets}

- `variable list`、`org-variable list` 和其他读取只返回元数据和 `last4`，不返回值。
- 答案本身就是密钥的命令（`variable reveal`、`org-variable reveal`、`database reveal`、`storage presign`）在 MCP 上完全不提供，请在终端用 CLI。
- 会顺带给出一次性凭据的命令照常执行，答案里的凭据被替换为 `<withheld over MCP>`。
- 让 agent 设置的值（`variable set`）会经过对话，但不会回显、写入日志或审计。

见[密钥与只读模式](/docs/mcp/secrets)。

## 只读与高风险 {#modes}

| 选项 | 效果 |
|---|---|
| `berth mcp --read-only` | 不提供 `berth_write`、`berth_deploy` 和 `berth_publish_static`，提示只剩 `diagnose-deployment`。 |
| `berth mcp --enable-high-risk` | 显示高风险命令：`database query`、`database browse`、`kv`、队列消息、存储对象，以及隔离沙箱写入与执行命令（`sandbox create`、`sandbox exec`、`sandbox file-*`、`sandbox port-*`、`sandbox kill`）。授权里仍需包含对应的权限范围（如 `sandboxes:write`）。详见[隔离沙箱 MCP 指南](/docs/apps/sandboxes#mcp)。 |
| `/mcp?high_risk=1` | 远程方式下的同一个开关。 |

## 提示 {#prompts}

| 提示 | 参数 | 说明 |
|---|---|---|
| `deploy-service` | `org`, `service`, `env?` | 部署并跟随，失败时解释原因 |
| `deploy-repo` | `org`, `project`, `repo_url`, `branch?`, `name?` | 从 Git 创建服务（需要时创建数据库），设置变量并部署 |
| `publish-static-site` | `org`, `project?`, `service?`, `name?` | 检查线上快照、发布静态站点或 Artifact、跟随日志并返回上线 URL |
| `remix-artifact` | `org`, `service`, `project?`, `deployment?`, `name?` | 基于已有静态站点创建副本或增量修补并确认上线 URL |
| `diagnose-deployment` | `org`, `deployment` | 读取部署、日志和服务保存的日志，解释原因，不做改动 |

## 资源 {#resources}

| URI | 内容 |
|---|---|
| `berth://context` | 同 `berth_context` |
| `berth://orgs/{org}/projects` | 项目 |
| `berth://orgs/{org}/projects/{project}/services` | 一个项目的服务 |
| `berth://orgs/{org}/services/{service}` | 一个服务 |
| `berth://orgs/{org}/services/{service}/deployments{?env}` | 它的部署，最新的在前 |
| `berth://orgs/{org}/services/{service}/logs{?env}` | 最近 200 行运行日志（文本） |
| `berth://orgs/{org}/services/{service}/metrics{?env}` | 各实例的 CPU 和内存 |
| `berth://orgs/{org}/deployments/{deployment}` | 一次部署及其事件和实例 |
| `berth://orgs/{org}/deployments/{deployment}/log` | 它的构建和运行日志（文本） |
| `berth://nodes/{node}/metrics` | 节点的内存（平台管理员，本地 `berth mcp --enable-high-risk`） |

读取资源等同于用同样的检查执行对应的 `berth_read` 命令。

## 审计 {#audit}

每次 MCP 操作都记录调用的用户和授权（`grant_id`、`client_id`），不记录参数、请求体和值。

- 改动和高风险读取在组织的审计日志里记为 `mcp.tool_called`，和操作本身的审计记录并列。
- 其他读取，包括 `resources/read`，在面板日志里留下一行 `mcp tool called`。

---
nav: 连接 MCP
summary: 让 Claude、Cursor、Codex 这些 AI 工具帮你查看和操作 Berth：怎么连接、连好后能做什么、连不上怎么办
---
# 连接 MCP

MCP 是 AI 工具连接外部系统的通用方式。连上 Berth 后，你可以直接对 AI 说“部署一下 web 服务”或“看看刚才为什么部署失败”，它会替你去做。

AI 用的是你的身份，但权限由你决定：只能访问你勾选的组织，做你允许的事，随时可以撤销。

```diagram:sequence
title: 从连接到干活
actors: 你 | AI 工具 | Berth 面板
你 -> AI 工具: 填入 Berth 的 MCP 地址
AI 工具 -> Berth 面板: 请求连接
Berth 面板 -> 你: 打开授权页
你 -> Berth 面板: 选择组织和权限，点“授权”
Berth 面板 --> AI 工具: 连接成功
你 -> AI 工具: “看看 web 为什么部署失败”
AI 工具 -> Berth 面板: 读取部署和日志
AI 工具 --> 你: 告诉你原因
note: 授权只需要做一次，之后 AI 工具会自动续期
```

## 连接你的 AI 工具 {#clients}

把下面的 `berth.example.com` 换成你的面板域名。也可以打开控制台的**账号设置 → 账号授权 → 连接 AI agent**，那里的配置已经填好了你的地址。

:::tabs 选择你用的工具
### Claude Code

在终端运行：

```bash
claude mcp add --transport http berth https://berth.example.com/mcp
```

然后在 Claude Code 里输入 `/mcp`，选择 `berth` 完成授权。

### Claude Desktop

1. 打开**设置 → Connectors**，添加自定义连接器。
2. 名称填 `Berth`，URL 填 `https://berth.example.com/mcp`。
3. 浏览器会打开授权页，确认即可。

### Cursor

写进 `~/.cursor/mcp.json`（所有项目都能用）或项目里的 `.cursor/mcp.json`（只给这个项目用）：

```json
{
  "mcpServers": {
    "berth": { "url": "https://berth.example.com/mcp" }
  }
}
```

### VS Code

写进项目里的 `.vscode/mcp.json`，或者在命令面板运行 **MCP: Add Server**：

```json
{
  "servers": {
    "berth": { "type": "http", "url": "https://berth.example.com/mcp" }
  }
}
```

### Codex

写进 `~/.codex/config.toml`：

```toml
[mcp_servers.berth]
url = "https://berth.example.com/mcp"
```

再运行下面的命令，在浏览器里授权：

```bash
codex mcp login berth
```
:::

其他支持 MCP 的工具也一样，填这个地址就行。

## 在授权页上选什么 {#auth}

第一次连接时，浏览器会打开 Berth 的授权页：

1. **看清是谁在请求**。只有你自己刚刚在 AI 工具里点了连接，才继续。
2. **选组织**。没勾选的组织，AI 完全看不到。
3. **选权限**。“默认”可以查看、部署、改服务和变量；只想让它看，就选“只读”。
4. 点**授权**，回到 AI 工具。

每项权限是什么意思，见[授权和权限](/docs/mcp/authorization)。

## 连好后试试这些话 {#try}

- “Berth 里有哪些项目和服务？”
- “部署 web 服务，等它上线后告诉我网址。”
- “刚才的部署为什么失败？先别改东西。”
- “看看 api 最近的错误日志。”
- “把这个文件夹发布成网站。”见[发布静态网站](/docs/apps/static-sites#ai-publish)。
- “把 web 回滚到上一个版本。”

AI 工具通常会在改动前问你一次。涉及生产环境时，看清楚再同意。

## 不走网络，用本机的 berth 命令 {#transports}

上面的方式直接连面板，不用安装任何东西，适合大多数人。如果你已经[装好并登录了 Berth CLI](/docs/cli/install)，也可以让 AI 工具在本机启动 `berth mcp`，它直接用你在命令行里的登录，不再单独授权。

| | 远程（推荐） | 本机 |
|---|---|---|
| 怎么连 | `https://berth.example.com/mcp` | 运行 `berth mcp` |
| 要装 CLI 吗 | 不用 | 要，并先运行 `berth login` |
| 权限从哪来 | 在授权页单独选 | 和 `berth login` 的一样 |
| 适合 | Claude Desktop、云端的 AI、大多数情况 | 已经在用命令行，或想用 `berth link` 关联好的服务 |

:::tabs 本机方式的配置
### Claude Code

```bash
claude mcp add berth -- berth mcp
```

### Claude Desktop 和 Cursor

Claude Desktop 写进 `claude_desktop_config.json`，macOS 上在 `~/Library/Application Support/Claude/`，Windows 上在 `%APPDATA%\Claude\`。Cursor 写进 `~/.cursor/mcp.json`。

```json
{
  "mcpServers": {
    "berth": { "command": "berth", "args": ["mcp"] }
  }
}
```

### VS Code

```json
{
  "servers": {
    "berth": { "type": "stdio", "command": "berth", "args": ["mcp"] }
  }
}
```
:::

## 只让它看，或者放开更多 {#modes}

| 你想要 | 本机 | 远程 |
|---|---|---|
| 只能看，不能改 | `berth mcp --read-only` | 授权时选“只读” |
| 能查数据库内容、操作沙箱等 | `berth mcp --enable-high-risk` | 地址改成 `https://berth.example.com/mcp?high_risk=1` |

第二行这类操作风险高，AI 默认看不到。打开之后，授权里还要有对应的权限才能用。见[密钥和只读](/docs/mcp/secrets)。

## 连不上或用不了 {#troubleshooting}

| 现象 | 怎么办 |
|---|---|
| 授权页没有弹出来 | 在 AI 工具的 MCP 列表里点重新连接。Codex 要运行 `codex mcp login berth` |
| 提示缺少某个权限（scope） | 重新连接，在授权页勾上这一项 |
| 说命令被隐藏，或是高风险 | 按上一节打开高风险命令 |
| 说找不到某个组织或服务 | 授权时没有勾选那个组织，或者你在那里没有权限 |
| 说答案是密钥，不能执行 | 这是有意的。请在终端里用 `berth` 命令 |
| 返回 404，提示 MCP 已关闭 | 面板管理员用 `--mcp=false` 关掉了它 |
| 本机方式一直提示没有登录 | 在终端运行 `berth login`，再重启 AI 工具 |

工具不支持自动授权时，可以让它发送请求头 `Authorization: Bearer <令牌>`。令牌来自 `berth login`，只有 1 小时有效，所以只适合临时测试。

## 参考：AI 拿到的九个工具 {#tools}

平时不用关心这些。写提示词或排查问题时可以看。

Berth 的命令有几百条，如果每条都做成一个工具，AI 会被淹没。所以这里只有九个，AI 先搜索，再执行。

| 工具 | 会改东西吗 | 做什么 |
|---|---|---|
| `berth_context` | 不会 | 我是谁，能访问哪些组织，有哪些权限 |
| `berth_search` | 不会 | 查找命令和它的参数 |
| `berth_overview` | 不会 | 一次看完项目、服务和域名 |
| `berth_read` | 不会 | 执行一条查看命令，一次最多 10 条 |
| `berth_logs` | 不会 | 读最近的运行日志，或某次部署的构建日志 |
| `berth_diagnose` | 不会 | 一次收集部署状态、构建日志、健康检查和错误日志 |
| `berth_deploy` | 会 | 部署或回滚，并等到结束 |
| `berth_publish_static` | 会 | 发布或更新静态网站 |
| `berth_write` | 会 | 执行其他会改动的命令，一次一条 |

前六个工具可以放心设成“始终允许”，后三个建议每次确认。每条命令由哪个工具执行，在[命令页](/docs/commands)上都有写。

## 参考：现成的提示 {#prompts}

有些工具可以直接选用这些提示，比如在 Claude Code 里输入 `/` 就能看到。

| 提示 | 做什么 | 要填 |
|---|---|---|
| `deploy-service` | 部署一个服务，失败时解释原因 | `org`、`service`，可选 `env` |
| `deploy-repo` | 从 Git 仓库创建服务并部署 | `org`、`project`、`repo_url`，可选 `branch`、`name` |
| `publish-static-site` | 发布静态网站 | `org`，可选 `project`、`service`、`name` |
| `remix-artifact` | 复制或修改一个已发布的页面 | `org`、`service`，可选 `project`、`deployment`、`name` |
| `diagnose-deployment` | 找出部署失败的原因，不改任何东西 | `org`、`deployment` |

## 参考：可以附加的资料 {#resources}

支持 MCP 资源的工具，可以把下面的内容直接附到对话里。

| 地址 | 内容 |
|---|---|
| `berth://context` | 当前身份和权限 |
| `berth://orgs/{org}/projects` | 项目列表 |
| `berth://orgs/{org}/projects/{project}/services` | 一个项目的服务 |
| `berth://orgs/{org}/services/{service}` | 一个服务 |
| `berth://orgs/{org}/services/{service}/deployments{?env}` | 部署记录，新的在前 |
| `berth://orgs/{org}/services/{service}/logs{?env}` | 最近 200 行日志 |
| `berth://orgs/{org}/services/{service}/metrics{?env}` | CPU 和内存 |
| `berth://orgs/{org}/deployments/{deployment}` | 一次部署的详情 |
| `berth://orgs/{org}/deployments/{deployment}/log` | 这次部署的日志 |
| `berth://nodes/{node}/metrics` | 服务器的内存。只有平台管理员能用，而且要用本机方式加 `--enable-high-risk` |

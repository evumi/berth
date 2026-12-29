---
nav: 授权和权限
summary: 授权页上每项权限是什么意思，怎么让 AI 只拿到刚好够用的权限，怎么查看和撤销已经给出去的授权
---
# 授权和权限

连接 AI 工具或运行 `berth login` 时，浏览器会打开授权页，让你决定给它多大权限。这一页帮你看懂那些选项。

有一条规则始终不变：**它能做的，不会超过你自己能做的。** 你在某个组织里只能查看，给它再多权限，它在那里也只能查看。

## 该给多少权限 {#choose}

| 你想让它 | 这样选 |
|---|---|
| 回答问题、查日志、找原因 | **只读** |
| 日常部署、改服务、改变量 | **默认** |
| 只看日志，别的都不行 | 只勾“日志与指标” |
| 查数据库内容、跑 SQL、操作沙箱 | 默认之外，再勾对应的高危权限 |

拿不准就先选只读。以后不够用，重新连接一次就能加。

## 默认包含什么 {#scopes}

括号里是命令行和报错里用的名字。

| 权限 | 只读 | 默认 |
|---|---|---|
| 查看账号、组织、项目、服务、平台能力 | 有 | 有 |
| 日志与指标（`logs:read`） | 有 | 有 |
| 查看变量名称和末 4 位，看不到完整值（`variables:read`） | 有 | 有 |
| 打开受保护的预览（`previews:access`） | 有 | 有 |
| 部署、回滚（`deploy`） | | 有 |
| 创建和修改项目、服务、域名（`projects:write`、`services:write`） | | 有 |
| 新增和修改变量（`variables:write`） | | 有 |

第一行对应的名字是 `account:read`、`org:read`、`projects:read`、`services:read`、`capabilities:read`。

`services:write` 也包含删除服务和域名，所以默认权限不是完全无害的。让 AI 工具在每次改动前问你一次。

下面这些默认都没有，需要时自己勾：

| 权限 | 能做什么 |
|---|---|
| `org:admin` | 改组织设置、邀请成员 |
| `projects:delete` | 删除整个项目 |
| `deploy:approve` | 批准或拒绝等待审批的上线 |
| `capabilities:write`、`capabilities:reset` | 写入 KV、队列和定时任务；清空预览环境的数据 |
| `api_tokens:write` | 创建和撤销项目 API 令牌 |
| `sandboxes:read` | 查看沙箱 |

## 高危权限 {#high-risk}

这几项能碰到数据和密钥，所以管得更严：

| 权限 | 能做什么 | AI 工具能拿到吗 |
|---|---|---|
| `databases:read` | 浏览数据库里的表和记录 | 能 |
| `databases:query` | 执行任意 SQL，包括修改和删除 | 能 |
| `sandboxes:write` | 创建沙箱并在里面运行命令 | 能 |
| `secrets:reveal` | 查看变量和数据库密码的原文 | 能勾，但 MCP 不会返回密钥原文 |
| `terminal` | 进入正在运行的容器 | 不能，只给 Berth CLI |
| `platform:admin` | 管理服务器、更新和平台设置 | 不能，只给平台管理员的 CLI |

- 授权 AI 工具时要输入密码，**最长 1 天**后自动失效。其他权限不受影响，继续有效。
- 给 Berth CLI 授权时可以选 1 小时、1 天或 7 天。
- 每次使用都会记进审计日志。

远程连接的 AI 工具还要把地址改成 `/mcp?high_risk=1` 才能看到这些命令，见[密钥和只读](/docs/mcp/secrets#high-risk)。

## 让 AI 用一份单独的授权 {#separate}

用本机方式（`berth mcp`）时，AI 用的是你自己的命令行登录，你有什么它就有什么。想给它更小的权限，就用另一个目录单独登录一次：

```bash
BERTH_CONFIG_DIR=~/.config/berth-agent berth login --name agent
BERTH_CONFIG_DIR=~/.config/berth-agent berth mcp
```

第一行会打开授权页。点**自定义权限**，选**只读**，或者取消不想给的项，再授权。第二行用这份登录启动。`--name` 是它在授权列表里显示的名字，方便以后找到并撤销。

注意：`--scopes` 只能在默认权限之外**追加**，不能用来减少。`berth login --scopes logs:read` 得到的仍然包含部署和修改权限，想减少只能在授权页上取消勾选。

远程连接的工具不需要这样做，它们每个本来就是单独授权的。

## 查看和撤销 {#grants}

打开**账号设置 → 账号授权 → 已授权的客户端**，能看到每个连接的名字、权限和最近使用时间。点**撤销**，它立刻失去访问权限。

- 30 天没用过的授权会自动失效。
- 修改密码会撤销所有授权。
- 名字旁边有“未验证”，说明这个名字是工具自己填的，Berth 没法核实。很多正常的工具也会这样，关键是确认这次连接是不是你自己发起的。

## 参考：授权是怎么完成的 {#flow}

写 MCP 客户端，或者排查连接问题时看这里。`/mcp` 遵循 MCP 授权规范：

1. 没带令牌的请求得到 `401`，`WWW-Authenticate` 里的 `resource_metadata` 指向 `https://berth.example.com/.well-known/oauth-protected-resource/mcp`（RFC 9728）。
2. 元数据给出授权服务器 `https://berth.example.com/oauth`（RFC 8414）。只支持公开客户端，PKCE 用 `S256`。
3. 客户端用元数据文档的 URL 标识自己，或者动态注册（RFC 7591），然后带上 `resource=https://berth.example.com/mcp`（RFC 8707）走授权码流程。
4. 得到的访问令牌 1 小时有效，可以续期，而且只能用于 `/mcp`，直接调用 `/api/v1` 会被拒绝。

其他组织的 ID 一律返回“不存在”，不会提示“没有权限”，这样就不会透露它是否存在。

## 参考：面板管理员的设置 {#limits}

这些是启动 `berth-panel` 的参数。

| 参数 | 默认 | 作用 |
|---|---|---|
| `--mcp` | 开 | 提供远程 MCP。用 `--mcp=false` 关闭 |
| `--mcp-dcr` | 开 | 允许客户端自己注册。关掉后，部分 AI 工具会连不上 |
| `--mcp-scope-challenge` | 关 | 缺少权限时返回 `403 insufficient_scope`，支持的客户端会自动请你重新授权 |
| `--mcp-rate-limit` | 120 | 每个用户每分钟最多调用多少次 |
| `--mcp-max-result-bytes` | 24 KiB | 结果超过这个大小就截断，最大 1 MiB |

远程方式下，AI 等待一次部署最多 10 分钟，本机方式最多 30 分钟。等待超时不会取消部署。

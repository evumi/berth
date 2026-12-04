---
nav: 密钥与只读模式
summary: MCP 不运行哪些命令、隐藏哪些命令，以及如何只给 agent 读取权限
---
# 密钥与只读模式

进入模型的密钥可能被提示注入带走。Berth 把密钥挡在模型的上下文之外，并允许你进一步收窄 agent 能做的事。

## 密钥 {#secrets}

- `variable list`、`org-variable list` 这类读取只返回元数据和 `last4`，不返回值。
- 答案本身就是密钥的命令在 MCP 上完全不提供，即使带 `--enable-high-risk` 和 `secrets:reveal` 权限范围也一样：`variable reveal`、`org-variable reveal`、`database reveal` 和 `storage presign`。请在终端用 CLI 运行。
- 会顺带给出一次性凭据的命令照常执行，答案里的凭据被替换为 `<withheld over MCP>`：`api-token create`、`org invite`、`org invite-renew`、`preview share`、`sandbox port-expose`、`node join-token` 和 `platform reset-password`。
- 让 agent 设置的值（`variable set`、`sandbox create --env`）会经过对话，但不会回显、写入日志或审计。

交互式 shell（`service terminal`、`sandbox terminal`）、二进制传输（`storage upload`、`storage download`）、`login`、`logout`、`panel` 和 `self-update` 也只能用 CLI。

## 只读 {#read-only}

```bash
claude mcp add berth-ro -- berth mcp --read-only
```

`--read-only` 不提供 `berth_write` 和 `berth_deploy`。agent 保留 `berth_context`、`berth_search`、`berth_read` 和 `berth_logs`，提示只剩 `diagnose-deployment`。客户端也可以始终允许这四个只读工具，并对每次 `berth_write` 和 `berth_deploy` 调用逐次确认。

## 高风险 {#high-risk}

需要高风险权限范围（`secrets:reveal`、`databases:read`、`databases:query`、`sandboxes:write`、`terminal`、`platform:admin`）的命令默认隐藏，`node`、`platform` 和 `update` 命令组也是：

- 通过 stdio 时，用 `berth mcp --enable-high-risk` 启动服务器；
- 通过 HTTP 时，连接 `https://berth.example.com/mcp?high_risk=1`。

授权里的权限范围仍然适用。只在任务需要时才打开。原始路径会与命令表匹配，到不了被隐藏的命令。每个[命令页](/docs/commands)都说明它是否被隐藏。

## 审计 {#audit}

改动和高风险读取在组织的审计日志里记为 `mcp.tool_called`，记录用户和授权，不记录参数、请求体和值。

---
nav: 授权与权限范围
summary: /mcp 的 OAuth 流程、同意页、权限范围和授权
---
# 授权与权限范围

`/mcp` 遵循 MCP 授权规范。通过 stdio 时，`berth mcp` 使用 `berth login` 的凭据和同样的权限范围。

## 流程 {#flow}

1. 未认证的请求得到 `401` 和 `WWW-Authenticate: Bearer` 响应头，其中的 `resource_metadata` 指向 `https://berth.example.com/.well-known/oauth-protected-resource/mcp`。
2. 受保护资源的元数据（RFC 9728）给出面板的授权服务器 `https://berth.example.com/oauth`（RFC 8414 元数据，PKCE `S256`，仅公开客户端）。
3. 客户端用元数据文档 URL 标识自己，或动态注册（RFC 7591），然后带着 `resource=https://berth.example.com/mcp`（RFC 8707）走授权码加 PKCE。
4. 在同意页选择组织和权限范围。页面显示客户端的名称、来源和回调地址；客户端若是自行注册的，名称未经验证，页面会提示。
5. 得到的令牌只绑定 `/mcp`，`/api/v1` 不接受。

## 权限范围 {#scopes}

能做的事永远是你的角色 ∩ 授权的权限范围 ∩ 授权的组织。其他组织的 ID 是“不存在”，不是“无权限”。

- 默认权限范围覆盖日常工作：项目、服务、部署、日志、变量和预览（只读查看沙箱需要 `sandboxes:read`）。
- 高风险权限范围（包括用于创建和运行隔离沙箱的 `sandboxes:write`、`databases:query`、`secrets:reveal` 等）需要在同意页输入密码，最长一天。通过 `berth login` 时，它们从不默认请求。
- `terminal` 和 `platform:admin` 从不授予第三方客户端，所以 `node`、`platform`、`update` 命令组以及交互式 shell（`service terminal`、`sandbox terminal`）在 MCP 下不可用。AI Agent 使用沙箱请见[隔离沙箱 MCP 指南](/docs/apps/sandboxes#mcp)。

面板开启 `--mcp-scope-challenge` 后，需要授权里没有的权限范围的调用会得到 `403` 和 `error="insufficient_scope"`，客户端可以据此重新申请。否则工具错误会指出缺少的权限范围，并给出能加上它的 `berth login --scopes`。

每个[命令页](/docs/commands)都列出该命令所需的权限范围。

## 授权记录 {#grants}

授权列在“账户”的“已授权的客户端”下，也在那里撤销。要给 agent 单独一份授权，用单独的配置目录登录：

```bash
BERTH_CONFIG_DIR=~/.config/berth-agent berth login --name agent --scopes logs:read
BERTH_CONFIG_DIR=~/.config/berth-agent berth mcp
```

agent 不再需要时，在面板里撤销这份授权。

## 限制 {#limits}

| 参数 | 默认值 | 说明 |
|---|---|---|
| `--mcp` | 开 | 提供 `/mcp` 及其元数据 |
| `--mcp-dcr` | 开 | 动态客户端注册 |
| `--mcp-scope-challenge` | 关 | 用 `403 insufficient_scope` 代替工具错误 |
| `--mcp-rate-limit` | 120 | 每个用户每分钟的工具调用和资源读取次数 |
| `--mcp-max-result-bytes` | 24 KiB | 结果截断（`truncate:false` 时最多 1 MiB） |

`/mcp` 是无状态的 Streamable HTTP。请求体上限 1 MiB，`berth_deploy` 在这里最多跟随 10 分钟。运维人员用 `--mcp=false` 关闭这个端点。

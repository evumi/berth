## 示例 {#examples}

创建一个默认断网且由 gVisor 隔离的 Python 沙箱：

```bash
berth sandbox create --name py-eval --template python --idle-timeout-seconds 600
```

创建一个仅允许通过 HTTPS 代理访问 PyPI 与 GitHub 的白名单沙箱：

```bash
berth sandbox create --name pkg-test --template python \
  --network-mode allowlist \
  --egress-allowlist pypi.org,files.pythonhosted.org,github.com \
  --env '{"API_KEY":"secret-value"}'
```

从已保存的工作区快照恢复并启动新沙箱：

```bash
berth sandbox create --name warm-py --template python --from-snapshot-id sbs_example
```

启动极简 Arch Linux 沙箱，或基于已保存的组织自定义模板启动：

```bash
berth sandbox create --name arch-box --template arch
berth sandbox create --name from-preset --template-id stpl_example --memory-mb 1024
```

## 通过 MCP 调用 {#mcp}

需要授权包含 `sandboxes:write` 权限范围，并在接入 MCP 时启用高风险命令（`berth mcp --enable-high-risk` 或 `/mcp?high_risk=1`）：

```json
{
  "tool": "berth_write",
  "arguments": {
    "command": "sandbox create",
    "params": {
      "org": "org_example",
      "name": "agent-eval",
      "template": "python",
      "network_mode": "isolated"
    }
  }
}
```

## 相关链接 {#related}

- [隔离沙箱指南](/docs/apps/sandboxes)
- [berth sandbox exec](/docs/commands/sandbox-exec)
- [berth sandbox terminal](/docs/commands/sandbox-terminal)
- [berth sandbox file-write](/docs/commands/sandbox-file-write)

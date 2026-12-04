## 示例 {#examples}

推荐直接以 `--argv` 数组传参运行（避免 shell 转义问题）：

```bash
berth sandbox exec --sandbox sbx_example --argv '["python3","-c","print(6*7)"]'
```

在指定工作目录下运行 shell 片段并设置 15 秒超时：

```bash
berth sandbox exec --sandbox sbx_example --cmd 'ls -la && pwd' --cwd /home/user --timeout-ms 15000
```

## 通过 MCP 调用 {#mcp}

在授予 `sandboxes:write` 且启用高风险模式（`berth mcp --enable-high-risk` 或 `/mcp?high_risk=1`）后，可通过 `berth_write` 调用 `sandbox exec`。所有沙箱私有环境变量在输出离开节点 Agent 前都会自动脱敏为 `***`：

```json
{
  "tool": "berth_write",
  "arguments": {
    "command": "sandbox exec",
    "params": {
      "org": "org_example",
      "sandbox": "sbx_example",
      "argv": ["python3", "/home/user/solve.py"],
      "timeout_ms": 15000
    }
  }
}
```

## 相关链接 {#related}

- [隔离沙箱指南](/docs/apps/sandboxes)
- [berth sandbox terminal](/docs/commands/sandbox-terminal) —— 在本机终端打开交互式 PTY
- [berth sandbox file-write](/docs/commands/sandbox-file-write)

## Examples {#examples}

Run a command directly via `--argv` (recommended — avoids shell quoting):

```bash
berth sandbox exec --sandbox sbx_example --argv '["python3","-c","print(6*7)"]'
```

Run a shell snippet in a custom working directory with a 15-second timeout:

```bash
berth sandbox exec --sandbox sbx_example --cmd 'ls -la && pwd' --cwd /home/user --timeout-ms 15000
```

## Over MCP {#mcp}

`sandbox exec` runs via `berth_write` when `sandboxes:write` is granted and high-risk mode is active (`berth mcp --enable-high-risk` or `/mcp?high_risk=1`). All private sandbox environment values are redacted to `***` before output leaves the node agent:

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

## Related {#related}

- [Isolated sandboxes guide](/docs/apps/sandboxes)
- [berth sandbox terminal](/docs/commands/sandbox-terminal) — interactive PTY shell in a terminal
- [berth sandbox file-write](/docs/commands/sandbox-file-write)

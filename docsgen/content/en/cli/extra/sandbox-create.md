## Examples {#examples}

Create a network-isolated Python sandbox with gVisor (the default):

```bash
berth sandbox create --name py-eval --template python --idle-timeout-seconds 600
```

Create an allowlist sandbox that can only reach PyPI and GitHub over HTTPS:

```bash
berth sandbox create --name pkg-test --template python \
  --network-mode allowlist \
  --egress-allowlist pypi.org,files.pythonhosted.org,github.com \
  --env '{"API_KEY":"secret-value"}'
```

Boot a sandbox from a previously saved workspace snapshot:

```bash
berth sandbox create --name warm-py --template python --from-snapshot-id sbs_example
```

Boot a minimal Arch Linux sandbox or launch from a saved custom organization template:

```bash
berth sandbox create --name arch-box --template arch
berth sandbox create --name from-preset --template-id stpl_example --memory-mb 1024
```

## Over MCP {#mcp}

Requires a grant with `sandboxes:write` and high-risk tools enabled (`berth mcp --enable-high-risk` or `/mcp?high_risk=1`):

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

## Related {#related}

- [Isolated sandboxes guide](/docs/apps/sandboxes)
- [berth sandbox exec](/docs/commands/sandbox-exec)
- [berth sandbox terminal](/docs/commands/sandbox-terminal)
- [berth sandbox file-write](/docs/commands/sandbox-file-write)

---
nav: Isolated sandboxes
summary: Ephemeral gVisor-isolated sandboxes for untrusted code execution and agents — CLI, MCP, files, interactive PTY terminal, preview ports, snapshots and SDKs
---
# Isolated sandboxes

Berth isolated sandboxes are short-lived, strongly isolated containers for untrusted code execution, automated agents, build verification, and ephemeral web previews. They run on your existing Berth worker nodes (Docker or Podman) with zero extra idle memory overhead.

## Security model and lifecycle {#security}

Every sandbox is locked down by default:

| Boundary | Default | Notes |
|---|---|---|
| Kernel isolation | **gVisor (`runsc`)** | Enforced by default. Standard runtime (`runc`/`crun`) is refused (`403`) unless a platform admin explicitly opts in via `platform sandbox-settings-set --allow-standard-runtime=true`. |
| Privileges & user | `UID 1000:1000`, `CapDrop: ALL`, `no-new-privileges` | No host bind mounts, no Docker/Podman socket, no `--privileged`. |
| Filesystem | Read-only rootfs + bounded `tmpfs` (`/home/user`, `/tmp`) | Prevents filling host disks (`disk_mb`, `64–4096 MiB`). Optional `rootfs_mode=writable` allows `apt`/`apk` installs while keeping `UID 1000:1000`, `CapDrop: ALL`, and bounded `/home/user` & `/tmp`. |
| Network | **`isolated`** (no NIC, no DNS) | Optional `internet` (public egress only; RFC1918, mesh, metadata `169.254.169.254`, and panel APIs blocked; Podman uses a dedicated per-sandbox L2 bridge) or `allowlist` (authenticated host HTTP/HTTPS egress proxy + iptables drop of all direct TCP/UDP/DNS bypasses). |
| Secrets | Write-only encrypted env (`last4` only) | Private variable values (raw, base64, URL-encoded) and proxy credentials are redacted to `***` across `exec`, interactive terminal, and `file-read` outputs. |
| Lifetime | Idle timeout `60–3600s` (default `300s`), **24 h hard cap** | Every exec, file op, or terminal input refreshes the idle timer. Stopped/expired metadata records are retained for **7 days** for audit lookup and then pruned automatically. |

## Built-in and custom templates {#templates}

Pass `--template <key>` for a built-in image, `--template-id <stpl_...>` for an organization custom template, or `--image <ref>` for a one-off public or private registry image:

| Key | Image | Best for |
|---|---|---|
| `claude-code` | `docker/sandbox-templates:claude-code-minimal` | Pre-installed Anthropic Claude Code CLI + Git (defaults to `allowlist` for Anthropic/GitHub/npm & recommends `ANTHROPIC_API_KEY`) |
| `codex` | `docker/sandbox-templates:codex` | Pre-installed OpenAI Codex CLI + Node.js, Python 3 & Git (defaults to `allowlist` for OpenAI/GitHub/npm & recommends `OPENAI_API_KEY`) |
| `alpine` | `alpine:3.21` | Minimal musl/BusyBox Linux (~3.6 MB), fastest cold start |
| `void` | `ghcr.io/void-linux/void-musl:latest` | Minimal musl Void Linux (~19.5 MB) with `xbps` |
| `debian` | `debian:bookworm-slim` | Minimal Debian 12 glibc Linux (~28 MB) |
| `arch` | `archlinux:base` | Minimal rolling Arch Linux base image with `pacman` |
| `base` | `ubuntu:24.04` | General Ubuntu Linux environment |
| `python` | `python:3.13-slim` | Python scripts, data analysis, agent tool execution |
| `node` | `node:22-slim` | Node.js 22 LTS apps and scripts |
| `bun` | `oven/bun:1-slim` | Fast JS/TS execution and bundling |
| `go` | `golang:1.25-alpine` | Go builds and tests |
| `rust` | `rust:1.86-slim` | Rust compilation and Cargo tooling |

### Custom organization templates

Organizations can save up to 50 reusable custom templates (`stpl_...`) that bundle an image, optional private registry credential, default CPU/memory/disk/PID limits, network mode, egress allowlist, rootfs mode, idle timeout, and write-only encrypted environment variables (returned as key names and `last4` only).

```bash
# Save a reusable Arch Linux template with an allowlist and encrypted default env
berth sandbox template-create --name arch-tools \
  --description "Minimal Arch Linux with package mirror allowlist" \
  --image archlinux:base \
  --cpu-milli 1500 --memory-mb 1024 \
  --network-mode allowlist --egress-allowlist archlinux.org,github.com \
  --env '{"BUILD_TOKEN":"secret-value"}'

# List both built-in and saved custom templates
berth sandbox templates

# Launch a sandbox from the saved template (individual fields and env keys can still be overridden)
berth sandbox create --name build-check --template-id stpl_01abc --memory-mb 2048

# Update or delete a custom template
berth sandbox template-update --template stpl_01abc --network-mode isolated
berth sandbox template-delete --template stpl_01abc
```

## CLI workflow {#cli}

### 1. Sign in with sandbox scopes

`sandboxes:write` is a high-risk scope (password step-up on the consent page, max 24 h grant):

```bash
# Read-only inspection
berth login --scopes sandboxes:read

# Full create / exec / files / terminal / preview ports / snapshots
berth login --scopes sandboxes:read,sandboxes:write
```

For headless CI pipelines or agent runners, an org owner can issue a scoped machine token (`bmt_...`) with `sandboxes:read` / `sandboxes:write` (all-projects `eng` role):

```bash
berth org machine-token-create --name ci-sandbox --role eng \
  --scopes sandboxes:read,sandboxes:write --expires-days 30
```

### 2. Create, run commands, and open an interactive terminal

```bash
# Inspect built-in templates and platform defaults
berth sandbox templates

# Create a network-isolated Python sandbox (defaults: gVisor, isolated, readonly rootfs)
berth sandbox create --name py-eval --template python --idle-timeout-seconds 600

# Create an allowlist sandbox that can only talk to PyPI and GitHub over HTTPS
berth sandbox create --name pkg-test --template python \
  --network-mode allowlist --egress-allowlist pypi.org,files.pythonhosted.org,github.com \
  --env '{"API_KEY":"secret-value"}'

# Run a command with argv (no shell interpolation) or a shell snippet
berth sandbox exec --sandbox sbx_01abc --argv '["python3","-c","print(6*7)"]'
berth sandbox exec --sandbox sbx_01abc --cmd 'ls -la /home/user' --timeout-ms 15000

# Open an interactive PTY shell (same WebSocket PTY protocol as berth service terminal)
berth sandbox terminal --sandbox sbx_01abc --shell bash
```

### 3. Read, write, list, and delete workspace files

All file operations run inside the container as `UID 1000:1000` and are confined to `/home/user` and `/tmp` (symlinks escaping those directories, FIFOs, and device nodes are rejected):

```bash
# Write a file (automatically creates missing nested directories)
berth sandbox file-write --sandbox sbx_01abc \
  --path /home/user/app/main.py \
  --content 'print("hello from berth sandbox")' \
  --mode 0644

# List files recursively (depth 1–4)
berth sandbox file-list --sandbox sbx_01abc --path /home/user --depth 3

# Read a file (UTF-8 or --encoding base64; private env values are redacted)
berth sandbox file-read --sandbox sbx_01abc --path /home/user/app/main.py

# Remove a file or directory
berth sandbox file-delete --sandbox sbx_01abc --path /home/user/app
```

### 4. Temporary HTTPS preview ports

Expose up to 2 TCP ports per running sandbox on ephemeral HTTPS URLs (`<short>-<port>.<org>.preview.<base-domain>`). Preview ports are **protected by default** — callers authenticate either via Berth org session (Gate) or with the one-time `access_token` returned on expose:

```bash
# Start a dev server inside the sandbox, then expose port 8080 (protected=true by default)
berth sandbox port-expose --sandbox sbx_01abc --container-port 8080 --protected=true
# -> returns url + one-time access_token (bsx_...)

# Call the protected preview from scripts (Edge strips the header before forwarding)
curl -H "X-Berth-Sandbox-Token: bsx_..." https://<short>-8080.<org>.preview.example.com/

# Or open in a browser with ?_berth_sandbox_token=bsx_... (exchanges for __Host-berth_sandbox cookie)

# Revoke when done (or kill/delete the sandbox, which revokes all ports immediately)
berth sandbox port-unexpose --sandbox sbx_01abc --port 8080
```

### 5. Encrypted workspace snapshots and lifecycle

When an organization has an S3 backup target configured, `/home/user` (up to 256 MiB) can be captured as an encrypted snapshot and restored into future sandboxes:

```bash
# Save /home/user into an encrypted snapshot
berth sandbox snapshot-create --sandbox sbx_01abc --name deps-installed

# List snapshots and boot a fresh sandbox from one
berth sandbox snapshots
berth sandbox create --name py-warm --template python --from-snapshot-id sbs_01xyz

# Extend idle timeout, kill immediately, or remove the record
berth sandbox timeout --sandbox sbx_01abc --idle-timeout-seconds 1800
berth sandbox kill --sandbox sbx_01abc --reason "done"
berth sandbox delete --sandbox sbx_01abc
```

### 6. Organization quotas and platform settings

```bash
# Adjust per-org sandbox quotas (org owner)
berth org update --max-sandboxes 20 --max-sandbox-cpu-milli 16000 --max-sandbox-memory-mb 16384

# Inspect or configure platform defaults (platform admin): background template pre-pull & optional warm pool
berth platform sandbox-settings
berth platform sandbox-settings-set \
  --allow-standard-runtime=false \
  --prepull-templates python,node,alpine \
  --warm-pool '{}'
```

## MCP workflow {#mcp}

Berth exposes sandbox commands through its existing MCP tools (`berth_search`, `berth_read`, `berth_write`) without adding tool bloat. See [Connect MCP](/docs/mcp/connect) for client setup.

### 1. Enable high-risk tools and grant sandbox scopes

Because creating sandboxes and running arbitrary commands requires the high-risk `sandboxes:write` scope, enable high-risk tools on the MCP connection:

:::tabs Choose a transport
### stdio (`berth mcp`)

```bash
# Dedicated agent grant with only sandbox permissions
BERTH_CONFIG_DIR=~/.config/berth-sandbox-agent \
  berth login --name sandbox-agent --scopes sandboxes:read,sandboxes:write

# Claude Code
claude mcp add berth-sandbox -- env BERTH_CONFIG_DIR=~/.config/berth-sandbox-agent \
  berth mcp --enable-high-risk
```

### Streamable HTTP (`/mcp`)

Point your MCP client at `https://berth.example.com/mcp?high_risk=1` and approve `sandboxes:read` + `sandboxes:write` on the OAuth consent page (password step-up, valid for up to 24 hours).
:::

Without `--enable-high-risk` / `?high_risk=1`, read commands (`sandbox templates`, `sandbox list`, `sandbox get`, `sandbox snapshots`) remain available via `berth_read`, while `sandbox create`, `sandbox exec`, `sandbox file-*`, `sandbox port-*`, `sandbox kill`, and `sandbox snapshot-*` stay hidden.

### 2. Typical AI agent session over MCP

1. **Discover sandbox commands** with `berth_search`:
   ```json
   { "tool": "berth_search", "arguments": { "query": "sandbox" } }
   ```
2. **Spin up a locked-down sandbox** with `berth_write`:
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
3. **Write code into `/home/user`** with `berth_write`:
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
4. **Execute code and inspect output** with `berth_write` (marked `destructive: true` so MCP clients can prompt for confirmation):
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
5. **Clean up immediately** when finished:
   ```json
   {
     "tool": "berth_write",
     "arguments": {
       "command": "sandbox kill",
       "params": { "org": "org_example", "sandbox": "sbx_01abc", "reason": "task complete" }
     }
   }
   ```

### 3. MCP security guardrails

- **No interactive PTY over MCP**: `sandbox terminal` is CLI/web-only; agents run structured commands via `sandbox exec`.
- **Preview token redaction**: calling `sandbox port-expose` over MCP succeeds and returns the preview `url`, while replacing the one-time `access_token` with `<withheld over MCP>` so the credential never enters model context.
- **Secret redaction**: any private environment variable injected at sandbox creation is stripped from `sandbox exec` stdout/stderr and `sandbox file-read` responses.
- **Egress defense against prompt injection**: keep `network_mode: "isolated"` whenever internet access is unnecessary, or restrict to explicit package registries via `network_mode: "allowlist"`.
- **Audit trail**: every MCP sandbox call records `mcp.tool_called` alongside the sandbox audit event (`sandbox.create`, `sandbox.exec`, `sandbox.file_read`, `sandbox.kill`) without logging command arguments, file contents, or secret values.

## Official SDKs {#sdks}

Official clients provide typed helpers (`Create`, `Exec`, `ExecStream`, `Files.Read/Write/List/Delete`, `Ports.Expose/Unexpose`, `Snapshots`, `Kill`, `Delete`) for Go (`sdks/go`), JavaScript/TypeScript (`@evumi/berth`), and Python (`berth-sdk`):

:::tabs Choose a language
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

## Related pages {#related}

- [Sandbox CLI command reference](/docs/commands) (search `sandbox`)
- [Publish directly from a sandbox to a static site](/docs/apps/static-sites#sandbox)
- [Connect MCP](/docs/mcp/connect)
- [Authorization and scopes](/docs/mcp/authorization)
- [Secrets and read-only mode](/docs/mcp/secrets)

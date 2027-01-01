---
nav: Isolated sandboxes
summary: A small throwaway machine for running AI-written or untrusted code. How to create one, run code, allow network access, preview, keep your work and hand it to an AI
---
# Isolated sandboxes

A sandbox is a **small machine you throw away after use**. Whatever the code inside it does, it cannot touch your servers, websites or data.

It is good for:

- running code an AI just wrote that you have not read yet
- giving an AI assistant a place to write files, run commands and debug
- trying a script or package you do not trust
- giving each user of your own product a place to run code

For websites and APIs that keep running, use a [service](/docs/apps/services) rather than a sandbox.

```diagram:sequence
title: The life of a sandbox
actors: You or an AI | Berth panel | Sandbox
You or an AI -> Berth panel: Create a Python sandbox
Berth panel -> Sandbox: Start it, offline by default
You or an AI -> Sandbox: Write files
You or an AI -> Sandbox: Run a command
Sandbox --> You or an AI: Return the output
You or an AI -> Berth panel: Done, destroy it
Berth panel -> Sandbox: Delete everything inside
note: If you forget, it is deleted after 5 idle minutes
```

## Try it in the console {#start}

1. Select **Sandboxes** in the sidebar, then **New sandbox**.
2. Choose a template such as **Python 3.13**, leave the rest as it is and select **Create sandbox**.
3. Type `python3 -c "print(6*7)"` at the bottom and press Enter. You should see `42`.
4. Select **Kill** when you are done.

The same page lets you edit files, open a preview address and save a snapshot.

**Sandboxes** is visible to the organization's owners and to members who can access all projects. Members with access to selected projects do not see it. Members who can only view may look, but not create or run anything.

## Use the command line {#cli}

Sign in and ask for the sandbox permission. It is a high-risk permission, so you enter your password, and sign in again when it expires:

```bash
berth login --scopes sandboxes:read,sandboxes:write
```

Then create one, run something and destroy it:

```bash
berth sandbox create --org org_example --name demo --template python
berth sandbox exec --org org_example --sandbox sbx_01abc --cmd 'python3 -c "print(6*7)"'
berth sandbox kill --org org_example --sandbox sbx_01abc
```

Replace `sbx_01abc` with the `id` the first command returns. The examples below leave out `--org`. Set it once and you do not have to repeat it:

```bash
export BERTH_ORG=org_example
```

To work in it like an ordinary server, open a terminal:

```bash
berth sandbox terminal --sandbox sbx_01abc --shell bash
```

## Choose a template {#templates}

| What you want to do | Template |
|---|---|
| Let an AI analyze data and draw charts. Variables stay for the next run | `code-interpreter` |
| Run Claude Code or Codex in a sandbox | `claude-code`, `codex` |
| A long-running [Bosun](https://github.com/bosun-hq/bosun) machine | `bosun-claude-code`, `bosun-codex` |
| Run code in a particular language | `python`, `node`, `bun`, `go`, `rust` |
| Get an ordinary Linux | `base` (Ubuntu), `debian`, `alpine` (smallest, starts fastest), `arch`, `void` |

Each time a Bosun machine starts, it gets the latest Bosun and the latest Codex or Claude Code from their publishers. If an upgrade fails, the machine keeps the version it has. Claude Code is not in the image, so the first start of `bosun-claude-code` needs internet access. To upgrade without a restart, run `install-codex` or `install-claude-code` in the sandbox.

If none fits, use any image, for example `--image ghcr.io/acme/tool:1.2`. The image must contain `/bin/sh` and `sleep`.

### Save your own template

If you keep entering the same image, memory and domains, save them as a team template under **Sandboxes → Custom templates** in the console, or with:

```bash
berth sandbox template-create --name data-tools \
  --image python:3.13-slim --memory-mb 2048 \
  --network-mode allowlist --egress-allowlist pypi.org,files.pythonhosted.org
berth sandbox create --name report --template-id stpl_01abc
```

An organization can have up to 50.

## Should it reach the network? {#network}

By default it is **completely offline**, which is safest. Open it up only when you need to download something:

| Mode | What it can reach | When to use it |
|---|---|---|
| `isolated` (default) | Nothing | You only run code |
| `allowlist` | Only the domains you list, over HTTP and HTTPS | Installing packages, calling an API. **The first choice when you need the network** |
| `internet` | The public internet, but not your private network | You do not know in advance what it needs |

For example, to allow packages from PyPI only:

```bash
berth sandbox create --name with-pip --template python \
  --network-mode allowlist --egress-allowlist pypi.org,files.pythonhosted.org
```

Wildcards such as `*.github.com` work, with up to 64 domains. The `claude-code` and `codex` templates already use an allowlist with the domains they need.

Why not simply use `internet`? Malicious code could send what is in the sandbox anywhere. An allowlist prevents that.

## Read and write files {#files}

Files go in `/home/user` or `/tmp`. Other places are read-only by default.

```bash
berth sandbox file-write --sandbox sbx_01abc --path /home/user/app/main.py --content 'print("hello")'
berth sandbox file-list --sandbox sbx_01abc --path /home/user --depth 3
berth sandbox file-read --sandbox sbx_01abc --path /home/user/app/main.py
berth sandbox file-delete --sandbox sbx_01abc --path /home/user/app
```

- Missing folders are created for you. Add `--encoding base64` for images and other binary files.
- With these commands, a file can be up to 4 MB.
- To install system packages with `apt` or `apk`, create the sandbox with `--rootfs-mode writable`.

## Pass in a secret {#secrets}

If your program needs an API key, pass it as an environment variable when you create the sandbox:

```bash
berth sandbox create --name agent --template claude-code --env '{"ANTHROPIC_API_KEY":"your key"}'
```

It is stored encrypted, and afterwards only the name and last 4 characters are visible. If it appears in command output or a file you read, it is replaced with `***`.

However, **code inside the sandbox can read this key**. For code you do not trust, do it differently: create the sandbox in the console, choose **Allowlist**, and select **Add secret rule** in the advanced options. The sandbox then holds only a placeholder, and Berth adds the real key outside it, as the request leaves.

## Let others open a page from the sandbox {#ports}

If a website is running in the sandbox, give it a temporary address:

```bash
berth sandbox proc-start --sandbox sbx_01abc --cmd 'python3 -m http.server 8080'
berth sandbox port-expose --sandbox sbx_01abc --container-port 8080
```

The first command keeps the program running in the background. The second returns the address and an access token that is shown once.

By default only team members signed in to Berth, or people with the token, can open it.

- In a script, send the header `X-Berth-Sandbox-Token: <token>`.
- In a browser, add `?_berth_sandbox_token=<token>` to the address.
- To let anyone open it, add `--protected=false`.

A sandbox can open up to 2 ports. The address stops working as soon as the sandbox is destroyed.

To keep a finished page for good, [publish it as a static website](/docs/apps/static-sites#sandbox).

## How long it lives {#lifetime}

| When | What happens |
|---|---|
| Nothing happens for 5 minutes | It is destroyed. Change this to between 1 and 60 minutes with, for example, `--idle-timeout-seconds 1800` |
| It is 24 hours old | It is destroyed even if in use |
| 7 days after it ended | Its entry in the list is removed too |

Running a command or using a file starts the clock again. **Once a sandbox is destroyed, its files are gone.** To keep them, read on.

## Keep your work {#keep}

There are four ways:

| You want to | Use |
|---|---|
| Reuse an environment you have set up | A **snapshot**: saves `/home/user`, and you create new sandboxes from it |
| Stop today and go on tomorrow | A **persistent sandbox**, which can be stopped and started |
| Keep running programs exactly as they are | **Pause and resume** |
| Try something from the current state | **Fork** |

### Snapshots

```bash
berth sandbox snapshot-create --sandbox sbx_01abc --name deps-installed
berth sandbox create --name again --template python --from-snapshot-id sbs_01xyz
```

Your organization needs object storage first, under **Settings → Backup storage**. Snapshots are encrypted. If you break something, you can also take a running sandbox back to a snapshot:

```bash
berth sandbox revert --sandbox sbx_01abc --snapshot-id sbs_01xyz
```

### Persistent sandboxes

```bash
berth sandbox create --name workspace --template node \
  --storage-mode volume --lifecycle-mode persistent --idle-action stop
berth sandbox stop --sandbox sbx_01abc
berth sandbox start --sandbox sbx_01abc
```

The files are on the server's disk, and the 24-hour limit does not apply. `--idle-action stop` makes it stop when idle instead of being deleted. Destroying it with `kill` still deletes the files.

If a stop fails or the server goes offline, the files and secrets are kept and Berth tries again later.

#### Run a program at every start

Give the sandbox a startup process. It runs after the sandbox is created and after every start. When it exits, it is started again, after 1 second at first and up to 60 seconds later on:

```bash
berth sandbox create --name worker --image ghcr.io/acme/worker:1.2 \
  --storage-mode volume --lifecycle-mode persistent --idle-action stop \
  --startup '{"argv":["/usr/local/bin/worker","serve"],"restart":"always"}'
```

- `argv` is an array of arguments; no shell is involved. Put secrets in `env`, not in `argv`.
- `restart` is `never`, `on-failure` or `always`.
- When the sandbox stops, the program gets a TERM signal first and has up to 20 seconds to finish.
- The sandbox's page shows its state, exit code and number of restarts.

A startup process running in the background **is not activity**: an idle sandbox still stops. To keep it on, run `berth sandbox timeout` regularly.

#### Change the image

Stop the sandbox, change the image, then start it. The files and the sandbox ID stay the same:

```bash
berth sandbox stop --sandbox sbx_01abc
berth sandbox update --sandbox sbx_01abc --image ghcr.io/acme/worker:1.3
berth sandbox start --sandbox sbx_01abc
```

If the new image cannot be pulled, no files are lost: change back to the old image and start it.

### Pause and resume

```bash
berth sandbox pause --sandbox sbx_01abc
berth sandbox resume --sandbox sbx_01abc
```

Even what is in memory is kept. The server must support saving memory with gVisor, and sandboxes in allowlist mode cannot be paused.

### Fork

```bash
berth sandbox fork --sandbox sbx_01abc --name experiment
```

The new sandbox is on the same server as the original. From then on they do not affect each other.

## Hand it to an AI {#mcp}

Have Claude Code and similar tools run code in a sandbox instead of on your computer.

:::tabs Choose how to connect
### Remote

1. Use this address in your AI tool: `https://berth.example.com/mcp?high_risk=1`.
2. On the consent page, tick "View sandboxes & usage" and "Operate sandboxes" and enter your password.

### Local

```bash
berth login --scopes sandboxes:read,sandboxes:write
claude mcp add berth-sandbox -- berth mcp --enable-high-risk
```
:::

Then just ask: "Create a Python sandbox in Berth, run this code, tell me the result, and destroy the sandbox afterwards."

- The sandbox permission expires after 1 day at most. Authorize it again then.
- Without high-risk commands, the AI can view sandboxes but not create or run them.
- When it opens a port, the AI gets the address but not the access token.
- Every action is in the audit log, without the code or file contents.

[Connect MCP](/docs/mcp/connect) explains how to connect your AI tool.

### Reference: the calls an AI makes

Follow these if you are building your own assistant. They all go to the `berth_write` tool, and the parameters have the same names as on the command line:

```json
{
  "command": "sandbox create",
  "args": { "org": "org_example", "name": "agent-eval", "template": "python", "idle-timeout-seconds": 300 }
}
```

```json
{
  "command": "sandbox file-write",
  "args": { "org": "org_example", "sandbox": "sbx_01abc", "path": "/home/user/solve.py", "content": "print(sum(range(101)))\n" }
}
```

```json
{
  "command": "sandbox exec",
  "args": { "org": "org_example", "sandbox": "sbx_01abc", "argv": ["python3", "/home/user/solve.py"], "timeout-ms": 15000 }
}
```

```json
{
  "command": "sandbox kill",
  "args": { "org": "org_example", "sandbox": "sbx_01abc", "reason": "task complete" }
}
```

## Use it from your own program {#sdks}

There are official SDKs for JavaScript / TypeScript (`@evumi/berth`), Python (`berth-sdk`) and Go (`sdks/go`). Remember to destroy the sandbox at the end, also when something fails.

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

On a server or in CI, where no browser can sign in, use a **machine token**. An organization owner creates it:

```bash
berth org machine-token-create --name ci-sandbox --role eng \
  --scopes sandboxes:read,sandboxes:write --expires-in-days 30
```

To let your users work with one sandbox directly from their browser, do not give them that token. Issue a short-lived token that works for a single sandbox with [`berth sandbox token-create`](/docs/commands/sandbox-token-create).

## How much you can use {#limits}

| | Default | Can be set to |
|---|---|---|
| CPU | 1 core (`--cpu-milli 1000`) | 0.1 to 16 cores |
| Memory | 512 MB (`--memory-mb`) | 128 MB to 16 GB |
| Workspace | 256 MB (`--disk-mb`) | 4 GB, or 50 GB for a persistent sandbox |
| Processes | 256 (`--pids-limit`) | 32 to 2048 |
| One command | 60 seconds (`--timeout-ms`) | 10 minutes |

An ordinary sandbox keeps its files in memory, so the workspace cannot exceed 75% of its memory. Use a persistent sandbox when you need a lot of space.

By default an organization can have 10 sandboxes at a time, with 8 CPU cores and 8 GB of memory in total. An owner can change this:

```bash
berth org update --max-sandboxes 20 --max-sandbox-cpu-milli 16000 --max-sandbox-memory-mb 16384
```

See who used how much under **Sandboxes → Usage ledger**, where you can also export a CSV file.

## Why it is safe {#security}

- **Separated from the server's kernel.** It runs with gVisor by default, so code does not reach the real kernel.
- **No administrator rights.** Code runs as an ordinary user, cannot gain more rights and does not see the server's files.
- **Offline by default.** Even with network access it cannot reach your private network, the panel or your cloud provider's internal interfaces.
- **It cannot use up the server.** CPU, memory, disk and processes all have limits.

No isolation is absolute. For something really dangerous, use a separate server as well.

## If something goes wrong {#troubleshooting}

| What you see | What to do |
|---|---|
| There is no "Sandboxes" in the menu | You have access to selected projects only. Ask an organization owner to change that |
| `sandboxes:write` is missing | The permission expired. Run `berth login --scopes sandboxes:read,sandboxes:write` again |
| Installing a package cannot reach the network | It is offline by default. Use `allowlist` and add the domains it needs |
| No server is available | Sandboxes need a worker server with gVisor. See [installing gVisor](/docs/platform/podman#gvisor) |
| No space left when writing a file | Raise `--disk-mb` together with `--memory-mb`, or use a persistent sandbox |
| The sandbox disappeared | It was idle too long. Raise `--idle-timeout-seconds` |
| It says the request is above the demo mode limits (`demo_limit`) | This panel runs in demo mode. Ask the platform administrator to exempt your organization |
| It cannot be stopped | Only persistent sandboxes can be stopped. Ordinary ones can only be destroyed |

## For platform administrators {#platform}

- **Faster starts**: download the images of common templates in advance, which uses disk space only. You can also keep a few empty containers ready, at roughly 20 to 50 MB of memory each.
- **Servers that cannot run gVisor**: you can allow the standard runtime, but the isolation is much weaker, so use it for trusted code only.

- **Panels in demo mode**: you can lift the sandbox size limits for one organization. Token permissions and organization quotas still apply. Turn it on in **Settings → Platform → Demo mode**, or run `berth platform demo-sandbox-exemption-set --org org_example --exempt=true`.

```bash
berth platform sandbox-settings-set --prepull-templates python,node,alpine
berth platform sandbox-settings
```

---
nav: Connect MCP
summary: Let Claude, Cursor, Codex and other AI tools view and operate Berth. How to connect, what to ask, and what to do when it does not work
---
# Connect MCP

MCP is the common way to connect AI tools to other systems. Once Berth is connected you can tell your AI "deploy the web service" or "find out why that deployment failed", and it does it for you.

The AI acts as you, but you decide what it may do. It reaches only the organizations you tick, does only what you allow, and you can revoke it at any time.

```diagram:sequence
title: From connecting to getting work done
actors: You | AI tool | Berth panel
You -> AI tool: Enter Berth's MCP address
AI tool -> Berth panel: Ask to connect
Berth panel -> You: Open the consent page
You -> Berth panel: Choose access, then Authorize
Berth panel --> AI tool: Connected
You -> AI tool: "Why did web fail to deploy?"
AI tool -> Berth panel: Read the deployment and logs
AI tool --> You: Explain the cause
note: You authorize once. The AI tool renews its access by itself
```

## Connect your AI tool {#clients}

Replace `berth.example.com` with your panel's domain. You can also open **Account settings → Authorizations → Connect an AI agent** in the console, where the configuration already contains your address.

:::tabs Choose your tool
### Claude Code

Run in a terminal:

```bash
claude mcp add --transport http berth https://berth.example.com/mcp
```

Then type `/mcp` in Claude Code and choose `berth` to authorize it.

### Claude Desktop

1. Open **Settings → Connectors** and add a custom connector.
2. Enter `Berth` as the name and `https://berth.example.com/mcp` as the URL.
3. Your browser opens the consent page. Confirm it.

### Cursor

Add this to `~/.cursor/mcp.json` (every project) or `.cursor/mcp.json` in a project (that project only):

```json
{
  "mcpServers": {
    "berth": { "url": "https://berth.example.com/mcp" }
  }
}
```

### VS Code

Add this to `.vscode/mcp.json` in your project, or run **MCP: Add Server** from the command palette:

```json
{
  "servers": {
    "berth": { "type": "http", "url": "https://berth.example.com/mcp" }
  }
}
```

### Codex

Add this to `~/.codex/config.toml`:

```toml
[mcp_servers.berth]
url = "https://berth.example.com/mcp"
```

Then run this and authorize in your browser:

```bash
codex mcp login berth
```
:::

Other tools that support MCP work the same way. Give them this address.

## What to choose on the consent page {#auth}

The first connection opens Berth's consent page in your browser:

1. **Check who is asking.** Continue only if you just started connecting from your AI tool.
2. **Choose organizations.** The AI cannot see the ones you leave out.
3. **Choose permissions.** "Default" lets it view, deploy, and change services and variables. Choose "Read only" if it should only look.
4. Select **Authorize** and return to your AI tool.

[Authorization and permissions](/docs/mcp/authorization) explains each permission.

## Things to ask once connected {#try}

- "Which projects and services are in Berth?"
- "Deploy the web service and give me the address when it is live."
- "Why did that deployment fail? Do not change anything yet."
- "Show me the recent errors from api."
- "Publish this folder as a website." See [Publish a static website](/docs/apps/static-sites#ai-publish).
- "Roll web back to the previous version."

Most AI tools ask before making a change. Read the request before you agree, especially for production.

## Use the berth command on your machine instead {#transports}

The steps above connect straight to the panel with nothing to install, which suits most people. If you have [installed the Berth CLI and signed in](/docs/cli/install), your AI tool can start `berth mcp` on your machine instead. It uses your command-line sign-in, so there is no separate authorization.

| | Remote (recommended) | Local |
|---|---|---|
| How it connects | `https://berth.example.com/mcp` | Runs `berth mcp` |
| Needs the CLI | No | Yes, after `berth login` |
| Where permissions come from | Chosen on the consent page | The same as `berth login` |
| Good for | Claude Desktop, hosted AI, most cases | People already using the command line, or a service linked with `berth link` |

:::tabs Local configuration
### Claude Code

```bash
claude mcp add berth -- berth mcp
```

### Claude Desktop and Cursor

For Claude Desktop, edit `claude_desktop_config.json`, found in `~/Library/Application Support/Claude/` on macOS and `%APPDATA%\Claude\` on Windows. For Cursor, edit `~/.cursor/mcp.json`.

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

## Allow less, or more {#modes}

| You want it to | Local | Remote |
|---|---|---|
| Look but not change anything | `berth mcp --read-only` | Choose "Read only" when authorizing |
| Query database contents, operate sandboxes and so on | `berth mcp --enable-high-risk` | Use the address `https://berth.example.com/mcp?high_risk=1` |

Actions in the second row are high risk, so the AI does not see them by default. After you turn them on, the authorization must also include the matching permission. See [Secrets and read-only](/docs/mcp/secrets).

## When it does not work {#troubleshooting}

| What you see | What to do |
|---|---|
| The consent page does not open | Reconnect from the MCP list in your AI tool. For Codex, run `codex mcp login berth` |
| A permission (scope) is missing | Reconnect and tick it on the consent page |
| A command is hidden or high risk | Turn on high-risk commands as described above |
| An organization or service is not found | You did not tick that organization, or you have no access there |
| The answer is a secret and cannot be returned | This is deliberate. Use the `berth` command in a terminal |
| 404, the MCP endpoint is turned off | The panel's administrator turned it off with `--mcp=false` |
| Local mode keeps saying you are not signed in | Run `berth login` in a terminal, then restart the AI tool |

If a tool cannot authorize by itself, it can send the header `Authorization: Bearer <token>` with a token from `berth login`. The token lasts 1 hour, so this suits quick tests only.

## Reference: the nine tools the AI gets {#tools}

You do not need this day to day. It helps when you write prompts or track down a problem.

Berth has hundreds of commands, and one tool for each would swamp the AI. There are nine tools instead: the AI searches first, then runs what it found.

| Tool | Changes anything? | What it does |
|---|---|---|
| `berth_context` | No | Who am I, which organizations and permissions do I have |
| `berth_search` | No | Finds commands and their parameters |
| `berth_overview` | No | Projects, services and domains at once |
| `berth_read` | No | Runs a command that only reads, up to 10 at once |
| `berth_logs` | No | Recent runtime logs, or the build log of a deployment |
| `berth_diagnose` | No | Deployment state, build log, health check and error logs at once |
| `berth_deploy` | Yes | Deploys or rolls back, and waits for the end |
| `berth_publish_static` | Yes | Publishes or updates a static website |
| `berth_write` | Yes | Runs any other command that changes something, one at a time |

You can safely set the first six to "always allow". Confirm the last three each time. Every [command page](/docs/commands) says which tool runs it.

## Reference: ready-made prompts {#prompts}

Some tools let you pick these directly. In Claude Code, type `/` to see them.

| Prompt | What it does | You provide |
|---|---|---|
| `deploy-service` | Deploys a service and explains a failure | `org`, `service`, optional `env` |
| `deploy-repo` | Creates a service from a Git repository and deploys it | `org`, `project`, `repo_url`, optional `branch`, `name` |
| `publish-static-site` | Publishes a static website | `org`, optional `project`, `service`, `name` |
| `remix-artifact` | Copies or edits a published page | `org`, `service`, optional `project`, `deployment`, `name` |
| `diagnose-deployment` | Finds out why a deployment failed without changing anything | `org`, `deployment` |

## Reference: what you can attach {#resources}

Tools that support MCP resources can attach these to a conversation.

| Address | Contents |
|---|---|
| `berth://context` | Current identity and permissions |
| `berth://orgs/{org}/projects` | Projects |
| `berth://orgs/{org}/projects/{project}/services` | Services of a project |
| `berth://orgs/{org}/services/{service}` | One service |
| `berth://orgs/{org}/services/{service}/deployments{?env}` | Deployments, newest first |
| `berth://orgs/{org}/services/{service}/logs{?env}` | The last 200 log lines |
| `berth://orgs/{org}/services/{service}/metrics{?env}` | CPU and memory |
| `berth://orgs/{org}/deployments/{deployment}` | Details of a deployment |
| `berth://orgs/{org}/deployments/{deployment}/log` | The log of that deployment |
| `berth://nodes/{node}/metrics` | A server's memory. Platform administrators only, in local mode with `--enable-high-risk` |

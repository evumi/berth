---
nav: Connect MCP
summary: Streamable HTTP and stdio, client configuration, tools, prompts, resources and audit
---
# Connect MCP

Berth is an MCP server. An agent can inspect and operate it within the permissions of the person who connects it.

## Two ways in {#transports}

| Transport | Where | Sign-in | Use it when |
|---|---|---|---|
| Streamable HTTP | `https://berth.example.com/mcp` | OAuth 2.1 in the browser, or a `berth login` token | The agent runs elsewhere, or you do not want the CLI installed. |
| stdio | `berth mcp` | The credentials of `berth login` | The agent runs on your machine. |

Both serve the same tools, resources and prompts. Every call is an ordinary `/api/v1` request made with the caller's own token, so roles, scopes, organization binding (an ID of another organization is "not found"), rate limits and audit records are those of the CLI and the web UI.

## Connect a client {#clients}

:::tabs Choose a client
### Claude Code

Terminal:

```bash
claude mcp add --transport http berth https://berth.example.com/mcp

# On this machine, after berth login
claude mcp add berth -- berth mcp

# Read access only
claude mcp add berth-ro -- berth mcp --read-only
```

### Claude Desktop

Remote: Settings, Connectors, Add custom connector. Name it `Berth` and use the URL `https://berth.example.com/mcp`. Claude Desktop opens the panel's consent page.

Local, in `claude_desktop_config.json` (macOS: `~/Library/Application Support/Claude/`, Windows: `%APPDATA%\Claude\`):

```json
{
  "mcpServers": {
    "berth": { "command": "berth", "args": ["mcp"] }
  }
}
```

### Cursor

`~/.cursor/mcp.json` for all projects, or `.cursor/mcp.json` for one project:

```json
{
  "mcpServers": {
    "berth": { "url": "https://berth.example.com/mcp" }
  }
}
```

For a local server use `{"mcpServers": {"berth": {"command": "berth", "args": ["mcp"]}}}`.

### VS Code

`.vscode/mcp.json` in the workspace (GitHub Copilot agent mode), or MCP: Add Server from the command palette:

```json
{
  "servers": {
    "berth": { "type": "http", "url": "https://berth.example.com/mcp" }
  }
}
```

For a local server use `{"servers": {"berth": {"type": "stdio", "command": "berth", "args": ["mcp"]}}}`.

### Codex

`~/.codex/config.toml`, then run `codex mcp login berth`:

```toml
[mcp_servers.berth]
url = "https://berth.example.com/mcp"
```
:::

Any client that speaks Streamable HTTP and the MCP authorization spec works the same way. A client without OAuth support can send `Authorization: Bearer <token>` with a token from `berth login`; it lasts an hour and `berth mcp` refreshes it on its own.

## Authorization {#auth}

1. An unauthenticated request gets `401`, and the response header points to the protected resource metadata.
2. The metadata names the panel's authorization server, `/oauth`: PKCE `S256`, public clients only.
3. The client identifies itself with a client ID metadata document URL or registers dynamically, then runs authorization code with PKCE.
4. On the consent page you choose the organizations and scopes. High-risk scopes need your password and last at most a day; `terminal` and `platform:admin` are never granted to a third-party client.
5. The resulting tokens are bound to `/mcp`; `/api/v1` refuses them.

What a caller may do is their role ∩ the grant's scopes ∩ the grant's organizations. The details are in [Authorization and scopes](/docs/mcp/authorization).

## Seven tools {#tools}

Instead of one tool per route, the server offers seven tools over the CLI's command table. A new CLI command reaches MCP without a new tool, and the tool list stays small.

| Tool | Kind | What it does |
|---|---|---|
| `berth_context` | Read only | Your user, granted organizations and scopes, defaults, server mode |
| `berth_search` | Read only | Finds commands with their parameters, scope, tool and their own `destructive` and `idempotent` hints |
| `berth_read` | Read only | Runs a read command, or up to 10 at once in `calls` |
| `berth_logs` | Read only | Recent runtime logs (`tail` up to 2000) or a deployment's build log; never follows |
| `berth_write` | Changes state | Runs one changing command; clients should confirm each call |
| `berth_deploy` | Changes state | Deploys, or rolls back with `rollback_of`, and follows to the end |
| `berth_publish_static` | Changes state | Creates, replaces, or patches a static site and follows to live (see [Static sites & artifacts](/docs/apps/static-sites#ai-publish)) |

`openWorldHint` is `false` on every tool: they only touch the Berth panel. Each [command page](/docs/commands) says which tool runs it.

## Secrets {#secrets}

- `variable list`, `org-variable list` and every other read return metadata and `last4`, never values.
- Commands whose answer is a secret (`variable reveal`, `org-variable reveal`, `database reveal`, `storage presign`) are not available over MCP at all. Run them in a terminal with the CLI.
- Commands that also hand out a one-time credential do their work, and the credential in the answer is replaced with `<withheld over MCP>`.
- A value you ask the agent to set (`variable set`) passes through the conversation, but is never echoed back, logged, or written to the audit log.

See [Secrets, read-only and high risk](/docs/mcp/secrets).

## Read-only and high risk {#modes}

| Option | Effect |
|---|---|
| `berth mcp --read-only` | Leaves out `berth_write`, `berth_deploy`, and `berth_publish_static`; only the `diagnose-deployment` prompt remains. |
| `berth mcp --enable-high-risk` | Shows high-risk commands: `database query`, `database browse`, `kv`, queue messages, storage objects, and isolated sandbox writes (`sandbox create`, `sandbox exec`, `sandbox file-*`, `sandbox port-*`, `sandbox kill`). The grant needs the matching scope too (e.g. `sandboxes:write`). See [Isolated sandboxes](/docs/apps/sandboxes#mcp). |
| `/mcp?high_risk=1` | The same switch for the remote endpoint. |

## Prompts {#prompts}

| Prompt | Arguments | What it does |
|---|---|---|
| `deploy-service` | `org`, `service`, `env?` | Deploys and follows, and explains a failure |
| `deploy-repo` | `org`, `project`, `repo_url`, `branch?`, `name?` | Creates a service from Git (and a database if needed), sets variables, deploys |
| `publish-static-site` | `org`, `project?`, `service?`, `name?` | Inspects the live snapshot, publishes a static site or artifact, follows logs, and reports the live URL |
| `remix-artifact` | `org`, `service`, `project?`, `deployment?`, `name?` | Forks or inspects an existing static site, patches the reviewed version, and confirms the live URL |
| `diagnose-deployment` | `org`, `deployment` | Reads the deployment, its logs and the service's stored logs; explains the cause and changes nothing |

## Resources {#resources}

| URI | Content |
|---|---|
| `berth://context` | As `berth_context` |
| `berth://orgs/{org}/projects` | Projects |
| `berth://orgs/{org}/projects/{project}/services` | Services of a project |
| `berth://orgs/{org}/services/{service}` | A service |
| `berth://orgs/{org}/services/{service}/deployments{?env}` | Its deployments, newest first |
| `berth://orgs/{org}/services/{service}/logs{?env}` | The last 200 runtime log lines (text) |
| `berth://orgs/{org}/services/{service}/metrics{?env}` | CPU and memory of its instances |
| `berth://orgs/{org}/deployments/{deployment}` | A deployment with events and instances |
| `berth://orgs/{org}/deployments/{deployment}/log` | Its build and run log (text) |
| `berth://nodes/{node}/metrics` | A node's memory (platform admins on local `berth mcp --enable-high-risk`) |

A resource read is the matching command through the same checks as `berth_read`.

## Audit {#audit}

Every MCP action is recorded with the calling user and grant (`grant_id`, `client_id`), never with arguments, bodies or values.

- Changes and high-risk reads are recorded as `mcp.tool_called` in the organization's audit log, next to the action's own audit record.
- Other reads, including `resources/read`, leave an `mcp tool called` line in the panel log.

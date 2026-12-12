# MCP (Model Context Protocol)

Berth is an MCP server, so AI agents and coding assistants can inspect and operate it within
the permissions of the person who connects them. There are two ways in:

| Transport | Where | Sign-in | Use it when |
|---|---|---|---|
| Streamable HTTP | `https://<panel>/mcp` (served by `berth-panel`) | OAuth 2.1 in the browser, or a `berth login` token | the agent runs elsewhere (Claude Desktop, a hosted agent) or you do not want the CLI installed |
| stdio | `berth mcp` (the CLI) | the credentials of `berth login` | the agent runs on your machine (Claude Code, Cursor, VS Code) |

Both serve the same tools, resources and prompts (`cli/mcpserver`). Every call is an ordinary
`/api/v1` request made with the caller's own token: the panel dispatches `/mcp` calls
in-process into the same handlers, so roles, scopes, organization binding (an ID of another
organization is "not found"), rate limits and audit records are exactly those of the CLI and
the web UI. Nothing in the MCP layer reads the database.

## Connect a client

Replace `berth.example.com` with your panel's address.

### Claude Code

```bash
claude mcp add --transport http berth https://berth.example.com/mcp
```

or, with the CLI installed and signed in (`berth login`):

```bash
claude mcp add berth -- berth mcp
```

`claude mcp add berth-ro -- berth mcp --read-only` gives an agent read access only.

### Claude Desktop

Remote: **Settings → Connectors → Add custom connector**, name `Berth`, URL
`https://berth.example.com/mcp`. Claude Desktop opens the panel's consent page.

Local, in `claude_desktop_config.json`
(macOS: `~/Library/Application Support/Claude/`, Windows: `%APPDATA%\Claude\`):

```json
{
  "mcpServers": {
    "berth": { "command": "berth", "args": ["mcp"] }
  }
}
```

### Cursor

`~/.cursor/mcp.json` (all projects) or `.cursor/mcp.json` (one project):

```json
{
  "mcpServers": {
    "berth": { "url": "https://berth.example.com/mcp" }
  }
}
```

Local: `{"mcpServers": {"berth": {"command": "berth", "args": ["mcp"]}}}`.

### VS Code (GitHub Copilot agent mode)

`.vscode/mcp.json` in the workspace, or **MCP: Add Server** from the command palette:

```json
{
  "servers": {
    "berth": { "type": "http", "url": "https://berth.example.com/mcp" }
  }
}
```

Local: `{"servers": {"berth": {"type": "stdio", "command": "berth", "args": ["mcp"]}}}`.

### Codex and others

```toml
# ~/.codex/config.toml, then: codex mcp login berth
[mcp_servers.berth]
url = "https://berth.example.com/mcp"
```

Any client that speaks Streamable HTTP and the MCP authorization spec works the same way.
A client without OAuth support can send `Authorization: Bearer <token>` with a token from
`berth login` (it lasts an hour; `berth mcp` refreshes on its own).

## Authorization

`/mcp` follows the MCP authorization spec:

1. An unauthenticated request gets `401` with
   `WWW-Authenticate: Bearer resource_metadata="https://<panel>/.well-known/oauth-protected-resource/mcp", scope="…"`.
2. The protected resource metadata (RFC 9728) names the panel's authorization server
   `https://<panel>/oauth` (RFC 8414 metadata, PKCE `S256`, public clients only).
3. The client identifies itself with a client ID metadata document URL or registers
   dynamically (RFC 7591), then sends the user through authorization code + PKCE with
   `resource=https://<panel>/mcp` (RFC 8707).
4. On the consent page you choose the organizations and scopes. High-risk scopes need your
   password and last at most a day; `terminal` and `platform:admin` are never granted to a
   third-party client.
5. The resulting tokens are bound to `/mcp`: `/api/v1` refuses them.

With `--mcp-scope-challenge`, a call that needs a scope the grant lacks is answered `403` with
`error="insufficient_scope"` so the client can ask for it (step-up); otherwise the tool error
names the scope. Grants are listed and revoked under **Account → Authorized clients**.
Scopes are documented in `docs/API.md` ("OAuth clients and MCP").

What a caller may do is always *their role ∩ the grant's scopes ∩ the grant's organizations*.

## Tools

Instead of one tool per route (several hundred), the server offers seven tools over the CLI's
command table, so new API features reach MCP as soon as they get a CLI command and the tool
list stays small:

| Tool | readOnly | destructive | idempotent | What it does |
|---|---|---|---|---|
| `berth_context` | yes | no | yes | Your user, granted organizations and scopes, defaults, server mode |
| `berth_search` | yes | no | yes | Finds commands with their parameters, scope, tool and own `destructive` / `idempotent` hints |
| `berth_read` | yes | no | yes | Runs a read command (`{command, args}`), or up to 10 in `calls` |
| `berth_logs` | yes | no | yes | Recent runtime logs (`tail` ≤ 2000) or a deployment's build log; never follows |
| `berth_write` | no | **yes** | no | Runs one changing command; clients should confirm each call |
| `berth_deploy` | no | **yes** | no | Deploys (or rolls back with `rollback_of`) and follows to the end; destructive because a rollback replaces what is live |
| `berth_publish_static` | no | **yes** | no | Creates, replaces or patches a static site and follows its deployment |

`openWorldHint` is `false` everywhere: the tools only touch the Berth panel. The command table
covers, among others:

| Area | Commands |
|---|---|
| Organizations | `whoami`, `org get/update/members/quota/audit`, invitations |
| Projects | `project list/get/create/update/delete` |
| Services | `service list/get/create/update/scale/delete/check/instances/metrics/http-metrics` |
| Deployments | `deployment create` (`mode: redeploy` reuses the image), `list`, `get`, `rollback`, `cancel`, `log` |
| Static sites | `static list`, `static stats`, `static publish-files`, `static patch`, `static diff`, `static fork`, `static files`, `static file-read`, `service create/update` with static options |
| Logs | `berth_logs`; `service log-search` (`source runtime\|build`, `query`, `regex`, `stream`, `instance`, `node`, `from`, `to`, `limit`, `cursor`), `service log-context`, `service log-retention` |
| Variables | `variable list` (metadata and `last4` only), `set`, `delete`, `copy`, `inherited`; `org-variable list/set/update/delete` |
| Databases | `database catalog` (engines and versions), `service create` with `database-kind`, `service list`, `database shared`, `database connection` (connection metadata; never credentials), backups |
| Domains | `domain list/add/remove`, `domain dns-check` (DNS and certificate state), `domain dns-targets`, `https get` |
| Object storage | `storage get`, `storage standbys` (with `read_nodes`), clusters (`storage cluster-set`, `member-remove`, `member-replace`, `cluster-repair`), `storage migrate`, `migrate-cancel`, `archive-rollback`, `archive-delete`, bucket CDN cache (`storage bucket-cache`, `bucket-cache-set`, `bucket-cache-purge`); the removing and switching ones are marked destructive |
| Queues and KV | `queue list/get/create/update/delete/send/message/deliveries/dlq/dlq-replay/dlq-purge` and `kv list/get/set/delete`; `region` picks the Valkey cell of a regional project, `route_to_consumers` is a queue setting |
| WAF | `waf get/set`, `waf presets`, `waf preset-apply`, `waf rule-add/rule-update/rule-remove`, exclusions, `waf events/stats`; platform admins also `platform waf-events` |
| Sandboxes | `sandbox templates/list/get/create/exec/file-read/file-list/file-write/file-delete/timeout/kill/delete/port-expose/port-unexpose/snapshots/snapshot-create/snapshot-delete`; platform admins also `platform sandbox-settings/sandbox-settings-set` (uses dedicated `sandboxes:read` / `sandboxes:write` scopes, separate from `terminal`) |
| Nodes (platform admin, local `berth mcp --enable-high-risk` only) | `node list`, `node resources`, `node metrics` |

Find the rest with `berth_search` (empty query lists the groups).

### Publishing a static site

`berth_publish_static` supports `mode: "replace"` (default) and `mode: "patch"`. Use `org` and `service` for an existing
site, or `org`, `project` and `name` to create one. Publishing requires `deploy`. Creating a
site or specifying any site-wide setting also requires `services:write`, including when
clearing a TTL or switching a setting off. Following progress requires `logs:read`. The tool and
its prompt are hidden in read-only mode.

An example of tool arguments for a hosted client is

```json
{
  "org": "org_example",
  "project": "prj_example",
  "name": "daily-report",
  "files": [{"path": "index.html", "content": "<h1>Daily report</h1>"}],
  "ttl_seconds": 86400
}
```

For an incremental update, inspect the live snapshot with `static files` and
`static file-read`, then send only the changed paths. Keep the reviewed deployment ID.
Without it the server pins the live version when handling the patch. A conflict can be
reviewed with `static diff` and the `from` and `to` deployment IDs. Use `static fork`
through `berth_write` to work on a separate copy.

```json
{
  "mode": "patch",
  "org": "org_example",
  "service": "svc_example",
  "base_deployment_id": "dep_reviewed",
  "upsert": [{"path": "report.md", "content": "# Weekly totals"}],
  "delete": ["draft.md"]
}
```

- Both transports accept inline `files` in replace mode and `upsert` / `delete` in patch mode. Use `encoding: "base64"` for binary content.
  Remote HTTP limits the entire request to 1 MiB and rejects local paths.
- Local stdio also accepts `dir` in place of `files`, for example
  `{"org":"org_example","service":"svc_example","dir":"./dist"}`. Only pass a directory
  of public assets, an archive or a file intended for publication. Directory packing
  respects `.berthignore`. The bundle limit is 256 MiB.
- Optional arguments include `env`, `message`, `spa_fallback`, `clean_urls`, `auto_viewer`,
  `directory_listing`, `ttl_seconds`, `auto_evumi`, `artifact_kind`, `title`, `description`, `tags` and
  `base_deployment_id`. Settings apply to the
  entire service. See [static API](API.md#zero-container-edge-static-sites) for limits.
- With `auto_evumi` omitted, public sites with more than 24 hours remaining or
  no expiry join tracking if a provider is active. Use `true` for a short-lived
  site or `false` to opt out. Changing this setting requires `services:write`.
  Enabling a missing project analytics capability also needs `capabilities:write`.
  Each site needs its own Evumi authorization for deep analytics. A missing
  grant does not block publishing or Edge reports.
- After publishing, pass the returned `service_id` as `service` to `berth_read`,
  e.g. `{"command":"static stats","args":{"org":"org_example","service":"svc_example","range":"7d"}}`.
  This returns only the Edge summary. `static list` accepts `project` and `range`
  (`24h`, `7d` or `30d`) and includes a seven-day sparkline for each visible site.
  Both commands require `services:read` and default to seven days.
- Before updating, use `berth_read` with `deployment list`, `static files` and optionally
  `static file-read` (`services:read` for snapshot reads). Send the live ID as
  `base_deployment_id`. On `version_conflict`, reconcile the current snapshot before
  retrying. Use `force: true` only for an intentional overwrite. Binary file reads are
  base64-encoded and subject to the result limit.
- By default the tool follows SSE. Use `wait: false` for acceptance only, or set
  `timeout_seconds` (up to 600 remotely, 1800 locally). Results include `url`,
  `service_id`, `deployment_id`, `status`, `file_count`, `size_bytes`, `unchanged`,
  `log_tail` and an optional `note`. Confirm `status: "live"` before announcing success.
  Use `berth_logs` or `service log-search` with `source: "build"` to investigate failures.

### Secrets

Variable values never reach a model:

- `variable list`, `org-variable list` and every other read return metadata and `last4`
  (CLAUDE.md hard rule 3).
- Commands whose answer *is* a secret (`variable reveal`, `org-variable reveal`,
  `database reveal`, `storage presign`) are not available over MCP at all, even with
  `?high_risk=1` or `--enable-high-risk` and the `secrets:reveal` scope. Run them in a
  terminal with the CLI.
- Commands that also hand out a one-time credential (`api-token create`, `org invite`,
  `org invite-renew`, `preview share`, `sandbox port-expose`, `node join-token`, `platform reset-password`) do their
  work; the credential in the answer is replaced with `<withheld over MCP>`.
- A value you ask the agent to set (`variable set`) passes through the conversation, but is
  never echoed back, logged, or written to the audit log.

High-risk *data* commands (`database query`, `database browse`, `kv`, queue messages, storage
objects) are hidden unless the server runs with `--enable-high-risk` (stdio) or the URL is
`/mcp?high_risk=1`, and the grant holds the scope.

## Resources

| URI template | Content |
|---|---|
| `berth://context` | as `berth_context` |
| `berth://orgs/{org}/projects` | projects |
| `berth://orgs/{org}/projects/{project}/services` | services of a project |
| `berth://orgs/{org}/services/{service}` | a service |
| `berth://orgs/{org}/services/{service}/deployments{?env}` | its deployments, newest first |
| `berth://orgs/{org}/services/{service}/logs{?env}` | the last 200 runtime log lines (text) |
| `berth://orgs/{org}/services/{service}/metrics{?env}` | CPU and memory of its instances |
| `berth://orgs/{org}/deployments/{deployment}` | a deployment with events and instances |
| `berth://orgs/{org}/deployments/{deployment}/log` | its build and run log (text) |
| `berth://nodes/{node}/metrics` | a node's memory (platform admins on local `berth mcp --enable-high-risk`) |

A resource read is the matching command through the same checks as `berth_read`.

## Prompts

| Prompt | Arguments | |
|---|---|---|
| `deploy-service` | `org`, `service`, `env?` | deploy and follow, explain a failure |
| `deploy-repo` | `org`, `project`, `repo_url`, `branch?`, `name?` | create a service from Git (and a database if needed), set variables, deploy |
| `remix-artifact` | `org`, `service`, `project?`, `deployment?`, `name?` | fork or inspect an artifact, patch the reviewed version and confirm the live URL |
| `publish-static-site` | `org`, `project?`, `service?`, `name?` | inspect the current snapshot, publish, follow logs and report the live URL |
| `diagnose-deployment` | `org`, `deployment` | read the deployment, its logs and the service's stored logs; explain the cause, change nothing |

`--read-only` offers only `diagnose-deployment`.

## Audit

Every MCP action is recorded with the calling user and grant (`grant_id`, `client_id`), never
with arguments, bodies or values:

- changes and high-risk reads: `mcp.tool_called` in the organization's audit log
  (`tool`, `command`, `method`, `route`), next to the action's own audit record; high-risk scope use also adds `oauth.scope_used`;
- other reads, including `resources/read` (tool `resources/read`): an `mcp tool called` line in
  the panel log.

## Limits and operator flags

| Flag | Default | |
|---|---|---|
| `--mcp` / `BERTH_MCP` | on | serve `/mcp` and its metadata |
| `--mcp-dcr` / `BERTH_MCP_DCR` | on | dynamic client registration |
| `--mcp-scope-challenge` | off | `403 insufficient_scope` instead of a tool error |
| `--mcp-rate-limit` | 120 | tool calls and resource reads per user per minute |
| `--mcp-max-result-bytes` | 24 KiB | result truncation (≤ 1 MiB with `truncate:false`) |

`/mcp` is stateless Streamable HTTP; request bodies are capped at 1 MiB. Both `berth_deploy`
and `berth_publish_static` follow for at most 10 minutes there.

## Keeping MCP in sync with the API

- Each API route a token may call has a scope in `internal/panel/api/scopes.go`.
- Each CLI command (`cli/catalog`) is one of those routes; `TestCatalogMatchesBearerScopes`
  fails when a command's route or scope drifts from the router.
- The MCP tools serve the catalog; `TestEveryToolIsAnnotated` and
  `TestEveryReachableCommandHasScopeAndHints` (`cli/mcpserver`) fail when a tool lacks
  annotations or a reachable command lacks a scope or consistent hints, and
  `TestIssueSurfaceIsReachable` pins the capabilities listed above.

A new feature reaches MCP by adding its CLI command to `cli/catalog` (and, if its answer
carries a credential, to `cli/catalog/safety.go`).

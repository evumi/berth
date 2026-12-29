# Static Sites & Artifact Publishing

**English** | [简体中文](STATIC-SITES.zh-CN.md)

Berth static sites (`kind: "static"`) are served directly from ingress edge nodes with zero running containers (`instances: 0`, `port: 0`), consuming no team CPU, memory, or container-service slots. Beyond standard frontend builds, Berth supports one-click publishing from MCP agents, the CLI, isolated sandboxes, and the built-in Studio workbench to turn generated interactive prototypes, single-file documents, datasets, and diagrams into standalone HTTPS artifact sites with immutable snapshots, access protection, same-origin API proxies, and persistent KV state.

> This guide corresponds to the built-in panel documentation at `/docs/apps/static-sites` (and `/docs/apps/static-sites.md` / `/llms.txt`). See [API.md](API.md#zero-container-edge-static-sites) for HTTP contracts, [MCP.md](MCP.md#publishing-a-static-site) for MCP server details, and [cli/README.md](../cli/README.md#publish-a-static-site) for CLI flags.

## 1. Architecture, storage, and security boundaries

Static sites live inside a project alongside HTTP services, Workers, and databases. Every publishing channel (web dropzone, Studio, CLI, MCP, sandbox export, and Git builds) shares the same immutable `.site` pipeline with live SSE deployment logs and persisted snapshot history:

| Boundary | Behavior and limits |
|---|---|
| Runtime model | `kind: "static"`, `port: 0`, `instances: 0`. Ingress nodes fetch bundles over mTLS gRPC, verify SHA-256 digests, and serve from local cache without depending on the storage backend during requests. |
| Bundle format | Content-addressed immutable `.site` archive with `_berth_manifest.json`, pre-compressed Brotli and Gzip variants, and compiled `_redirects` / `_headers` rules. |
| Archive limits | Up to `20,000` files, `32 MiB` per file, `256 MiB` packed `.site` bundle, and `512 MiB` decompressed tar/zip stream cap. Rejects symlinks, hardlinks, device nodes, `..` traversal, and reserved prefixes (`_berth`, `_berth_manifest.json`, `.git`, `.berth`). |
| Storage backends | Inherits platform or org settings with optional per-service override: `local` (panel disk), `internal_s3` (managed project VaultS3), or `external_s3` (R2 / S3 / OSS / MinIO). Retains the last `5` snapshots per environment by default (`1–50` configurable) for instant rollback. |
| Organization quota | Metered separately under `max_static_sites` (default `100`) and `max_static_mb` (default `1024 MiB`); does not consume `max_services`. |
| Waiting page | Newly created empty static sites immediately receive a generated HTTPS hostname (`<slug>-production.<org>.<base-domain>`) and serve a waiting placeholder that polls `/_berth/static-ready` and reloads automatically once the first deployment goes `live`. |

## 2. One-click artifact publishing via MCP

Berth exposes a dedicated `berth_publish_static` MCP tool so Claude Desktop, Claude Code, Cursor, VS Code, or Codex can publish generated interactive prototypes (comparable to Claude Design / Claude Artifacts) directly onto a self-hosted HTTPS origin. See [MCP.md](MCP.md#connect-a-client) for client connection setup.

### 2.1 Transports and OAuth scopes

| Transport | Endpoint / command | Input payload and cap | Best used when |
|---|---|---|---|
| Streamable HTTP | `https://<panel>/mcp` | Inline JSON `files` / `upsert` (`utf8` or `base64`), **1 MiB** request limit; local paths rejected | Remote clients (Claude Desktop, hosted agents) generating self-contained HTML/CSS/JS, Markdown, SVG, or CSV/JSON artifacts directly in conversation |
| stdio | `berth mcp` | Inline `files` **plus local `dir`** (directory, `.zip`, `.tar.gz`, or single file respecting `.berthignore`), up to **256 MiB** | Local coding agents (Claude Code, Cursor, Codex) building a Vite / React / Tailwind prototype and publishing `./dist` |

Required OAuth scopes:
- `deploy`: replace or patch an existing static site.
- `services:write`: auto-create a new site via `project` + `name`, or change service-wide settings, metadata, TTL, or analytics preferences.
- `logs:read`: follow SSE progress until `status: "live"`.
- `services:read`: inspect live snapshots via `berth_read` (`static files` and `static file-read`).

### 2.2 MCP tool call examples

**1. One-shot creation and inline HTML artifact publish (Streamable HTTP or stdio):**

```json
{
  "tool": "berth_publish_static",
  "arguments": {
    "org": "org_example",
    "project": "prj_example",
    "name": "pricing-calculator",
    "artifact_kind": "site",
    "title": "Pricing Calculator Prototype",
    "description": "Interactive tier estimator generated in design review",
    "tags": ["design", "prototype"],
    "ttl_seconds": 604800,
    "files": [
      {
        "path": "index.html",
        "content": "<!doctype html><html lang=\"en\"><head><meta charset=\"utf-8\"><meta name=\"viewport\" content=\"width=device-width,initial-scale=1\"><title>Pricing Calculator</title><link rel=\"stylesheet\" href=\"./styles.css\"></head><body><main id=\"app\"></main><script type=\"module\" src=\"./app.js\"></script></body></html>"
      },
      {
        "path": "styles.css",
        "content": ":root{color-scheme:light dark}body{font-family:system-ui,sans-serif;margin:2rem auto;max-width:48rem;padding:0 1rem}"
      },
      {
        "path": "app.js",
        "content": "document.getElementById('app').innerHTML = '<h1>Interactive Artifact</h1>'"
      }
    ]
  }
}
```

Include `"encoding": "base64"` for binary assets (PNG, WOFF2, PDF).

**2. Local build output publish (stdio `berth mcp`):**

```json
{
  "tool": "berth_publish_static",
  "arguments": {
    "org": "org_example",
    "project": "prj_example",
    "name": "design-system-preview",
    "dir": "./dist",
    "spa_fallback": true,
    "clean_urls": true,
    "message": "Initial build from local workspace"
  }
}
```

**3. Incremental iteration with optimistic locking (`mode: "patch"`):**

```json
{
  "tool": "berth_publish_static",
  "arguments": {
    "mode": "patch",
    "org": "org_example",
    "service": "svc_example",
    "base_deployment_id": "dep_reviewed",
    "message": "Adjust mobile card spacing",
    "upsert": [
      {
        "path": "styles.css",
        "content": ":root{color-scheme:light dark}body{font-family:system-ui,sans-serif;margin:1.5rem auto;max-width:48rem;padding:0 1rem}"
      }
    ],
    "delete": ["legacy.css"]
  }
}
```

The tool returns `url`, `service_id`, `deployment_id`, `status`, `file_count`, `size_bytes`, `unchanged`, and `log_tail`. Confirm `status === "live"` before announcing the URL. On `409 version_conflict`, inspect live state via `berth_read` (`static files`, `static file-read`, `static diff`), reconcile concurrent changes, and retry with the new `base_deployment_id` (reserve `force: true` for intentional overwrites).

### 2.3 Agent instruction snippet for design-to-publish workflows

In addition to the built-in MCP prompts (`publish-static-site` and `remix-artifact`), add this instruction block to `CLAUDE.md`, `AGENTS.md`, or client project rules:

```markdown
When I ask you to create or update a web prototype, interactive artifact, report, or deck:
1. Build self-contained static assets using relative asset paths (`./styles.css`, `./app.js`). Never embed API tokens or secrets in browser files.
2. Publish directly to Berth via `berth_publish_static`:
   - Target `org: "org_example"`, `project: "prj_design"` (or reuse the existing `service` ID on follow-up edits).
   - Over local stdio MCP, build to `./dist` and pass `dir: "./dist"`. Over remote HTTP MCP, pass inline `files` (< 1 MiB total).
   - On follow-up revisions, inspect live files (`static files` / `static file-read`), then call `berth_publish_static` with `mode: "patch"` and `base_deployment_id`.
3. Wait until `status` is `"live"`. If deployment fails, inspect `log_tail` or `berth_logs` before retrying.
4. Put the live HTTPS URL on its own line at the end of your reply.
```

Opening any static site in the web console and clicking **CLI / MCP** copies pre-filled CLI commands, MCP JSON payloads, and prompts populated with the site's real `org`, `service`, `env`, and `base_deployment_id`.

## 3. Turning a static site into a full artifact site

### 3.1 Single-file promotion and Edge auto-viewer (`artifact_kind` / `auto_viewer`)

- **Single HTML promotion**: uploading a single `.html` file (for example `prototype.html`) automatically promotes it to `/index.html`.
- **Structured artifact rendering**: when a bundle has no `index.html` and holds a single structured source file, ingress edge nodes render it locally under a strict nonce-bound CSP (up to `256 KiB` preview, zero external scripts or remote images):

| File extension | Automatic `artifact_kind` | Edge viewer behavior |
|---|---|---|
| `.md`, `.markdown` | `doc` | Local Goldmark rendering with automatic TOC; raw HTML and non-`http(s)` links are escaped or stripped |
| `.csv`, `.tsv`, `.json` | `data` | Escaped table viewer (up to `200` rows × `32` columns, `4096` bytes per cell) with raw download |
| `.svg` | `diagram` | Isolated SVG viewer page |
| Image / PDF / audio / video | `gallery` (requires `auto_viewer: true`) | Single-asset viewer, or paginated gallery (`100` items/page) for media-only directories |

Set `artifact_kind: "site"` to disable automatic source rendering. `title` and `description` render in the Edge viewer header.

### 3.2 Persistent JSON state without a backend (`/_berth/state/{key}`)

Enable project KV and set `state_enabled: true` on the static service to expose `/_berth/state/{key}` on the same origin. Values persist across publishes under `artifact:<service_id>:<key>`:

- `GET /_berth/state/{key}` returns stored JSON (`200`, `application/json`, `Cache-Control: no-store`, or `404`).
- `PUT /_berth/state/{key}` stores UTF-8 JSON up to `64 KiB` and returns `204` (`413` if oversized, `400` if invalid JSON).
- `DELETE /_berth/state/{key}` removes the key and returns `204`.
- Keys match `[A-Za-z0-9][A-Za-z0-9_.-]{0,127}`. `PUT`/`DELETE` enforce same-origin checks and require a Berth Gate-authenticated member unless `state_public_write: true` is explicitly enabled (share links alone grant no write rights).
- Rate limit: **60 reads/min and 20 writes/min** per client IP and service (`429` + `Retry-After`).

```js
const res = await fetch('/_berth/state/review-notes')
const state = res.ok ? await res.json() : { items: [] }

state.items.push({ id: crypto.randomUUID(), text: 'Update header contrast' })
await fetch('/_berth/state/review-notes', {
  method: 'PUT',
  headers: { 'Content-Type': 'application/json' },
  body: JSON.stringify(state),
})
```

### 3.3 Same-origin service proxies (`proxy_routes`)

Configure up to **10** same-origin proxy routes to forward path prefixes to HTTP services or Workers in the same organization, project, and environment (no public domain required on the target, no CORS preflights, inherits Berth Gate and WAF):

```json
{
  "proxy_routes": [
    { "prefix": "/api/", "service_id": "svc_worker_api", "strip_prefix": true }
  ]
}
```

Prefixes must start and end with `/`, cannot use `/_berth/`, and match longest-prefix first.

### 3.4 Routing rules, headers, WASM isolation, and embedding

- Supports `spa_fallback`, `clean_urls`, `not_found_page`, `directory_listing`, and visual `_redirects` / `_headers` rule editors (service headers override bundle `_headers`; includes a one-click COOP/COEP preset for WebAssembly `SharedArrayBuffer`).
- Copy a sandboxed `<iframe sandbox="allow-scripts" referrerpolicy="no-referrer">` snippet directly from the service's **Files (Studio)** toolbar.

## 4. CLI, Studio workbench, Git builds, and sandbox publishing

### CLI publishing and incremental patches

```bash
# Create a site and publish a directory, archive, or single file (writes .berth/site.json, and
# .berth/site-hashes.json: a cache for incremental publishing that is safe to delete)
berth publish ./dist --org org_example --project prj_example --name docs --spa --clean-urls

# Reuse the saved binding and optimistic lock (progress on stderr, live URL on stdout)
berth publish -m "Refresh hero layout"

# Patch selected files without the full build directory (up to 16 MiB JSON)
berth static patch --file index.html=index.html --file assets/chart.png=chart.png --delete old.css -m "Fix chart"

# Inspect snapshots and diff retained versions
berth static files --org org_example --deployment dep_live
berth static file-read --org org_example --deployment dep_live --path index.html
berth static diff --org org_example --service svc_example --from dep_old --to dep_live
```

### Console Studio workbench

Open any static site from its project's **Services** canvas or grid:
- **Overview**: 7-day Edge traffic summary, full-page drag-and-drop upload, live SSE deployment progress and build logs, access status, and TTL.
- **Files (Studio)**: full-bleed CodeMirror editor paired with a network-isolated draft preview iframe (CSP blocks outbound network requests), responsive viewport toggles, Prettier formatting, and atomic publishing.
- **Deployments / Logs / Domains / Analytics / Settings**: snapshot file manifest, side-by-side / unified version diff, instant rollback, build log search (`source=build`), custom domains, Edge analytics, and all routing/proxy/state rules.

### Publishing directly from an isolated sandbox

Generate build outputs or reports inside a network-isolated gVisor sandbox, then publish `/home/user/dist` directly:

```bash
berth sandbox publish --org org_example --sandbox sbx_01abc \
  --path /home/user/dist --project prj_example --name quarterly-report --wait
```

The panel streams a filtered tar archive over mTLS directly from the node with link filtering and sandbox secret redaction; the sandbox requires no outbound network access or publish tokens.

## 5. Expiry, access control, and traffic analytics

- **Site TTL**: configure `--ttl 24h` / `--ttl 7d`, `ttl_seconds` (up to `365d`, `0` clears), or set an expiry in settings. A 60-second background sweeper pauses expired sites, withdraws edge routes (`service.static_expired`), and preserves snapshot history for recovery.
- **Access protection & share links**: inherits project Berth Gate protection and signed, time-limited share links for private reviews.
- **Edge traffic & Evumi**: ingress nodes automatically count requests, estimated visitors, and bytes without script injection (7-day trend on Overview, full Edge Analytics tab, and `berth static stats`), with optional `auto_evumi` integration when an Evumi provider is active.

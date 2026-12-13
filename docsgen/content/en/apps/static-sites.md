---
nav: Static sites & artifacts
summary: Zero-container edge static hosting and artifact sites — one-click publishing from MCP agents, CLI, isolated sandboxes, and Studio with same-origin proxies and persistent KV state
---
# Static sites & artifacts

Berth static sites (`kind: "static"`) are served directly by ingress edge nodes with zero running containers (`instances: 0`, `port: 0`), consuming no team CPU, memory, or container-service quota. Beyond ordinary frontend builds, you can publish interactive HTML/CSS/JS prototypes, reports, slide decks, datasets, and diagrams from MCP agents, the CLI, isolated sandboxes, or the built-in Studio workbench as standalone HTTPS artifact sites with version snapshots, access protection, same-origin API proxies, and lightweight persistent state.

## Architecture, storage, and security boundaries {#architecture}

Static sites belong to a project alongside HTTP services, Workers, and databases. Every publishing channel (web dropzone, Studio, CLI, MCP, sandbox export, and Git builds) flows through the same immutable bundle pipeline with full SSE progress streaming and persisted deployment logs:

| Boundary | Behavior and limits |
|---|---|
| Runtime model | `kind: "static"`, `port: 0`, `instances: 0`. Ingress nodes pull the bundle over mTLS gRPC, verify its SHA-256 digest, and serve from local cache without depending on the storage backend at request time. |
| Bundle format | Content-addressed immutable `.site` archive with `_berth_manifest.json`, pre-compressed Brotli and Gzip variants, and compiled `_redirects` / `_headers` rules. |
| Archive limits | Up to `20,000` files, `32 MiB` per file, `256 MiB` packed `.site` bundle, and `512 MiB` decompressed tar/zip stream cap. Rejects symlinks, hardlinks, device nodes, `..` traversal, and reserved prefixes (`_berth`, `_berth_manifest.json`, `.git`, `.berth`). |
| Storage backends | Inherits platform or org settings with optional per-service override: `local` (panel disk), `internal_s3` (managed project VaultS3), or `external_s3` (R2 / S3 / OSS / MinIO). Retains the last `5` snapshots per environment by default (`1–50` configurable) for instant rollback. |
| Organization quota | Metered separately under `max_static_sites` (default `100`) and `max_static_mb` (default `1024 MiB`); does not consume `max_services`. |
| Waiting page | Newly created empty static sites immediately receive a generated HTTPS hostname (`<slug>-production.<org>.<base-domain>`) and serve a waiting placeholder that polls `/_berth/static-ready` and reloads automatically once the first deployment goes `live`. |

## One-click artifact publishing via MCP {#ai-publish}

Berth ships a dedicated MCP tool, `berth_publish_static`, allowing Claude Desktop, Claude Code, Cursor, VS Code, or Codex to publish generated interactive prototypes (comparable to Claude Design / Claude Artifacts) directly onto a self-hosted HTTPS origin and stream the deployment to completion. See [Connect MCP](/docs/mcp/connect) for client setup.

### 1. Transports and required scopes

`berth_publish_static` supports two input modes depending on how the MCP client connects:

| Transport | Endpoint / command | Input payload and cap | Best used when |
|---|---|---|---|
| Streamable HTTP | `https://berth.example.com/mcp` | Inline JSON `files` / `upsert` (`utf8` or `base64`), **1 MiB** request limit; local paths rejected | Remote clients (Claude Desktop, hosted agents) generating self-contained HTML/CSS/JS, Markdown, SVG, or CSV/JSON artifacts directly in conversation |
| stdio | `berth mcp` | Inline `files` **plus local `dir`** (directory, `.zip`, `.tar.gz`, or single file respecting `.berthignore`), up to **256 MiB** | Local coding agents (Claude Code, Cursor, Codex) building a Vite / React / Tailwind prototype and publishing `./dist` |

Required OAuth scopes:

- **`deploy`**: publish to an existing static site (`replace` or `patch`).
- **`services:write`**: auto-create a new site via `project` + `name`, or change service-wide settings, metadata, TTL, or analytics flags.
- **`logs:read`**: follow SSE progress until `status: "live"` (without it, the call returns the accepted deployment only).
- **`services:read`**: inspect live snapshots with `berth_read` (`static files` and `static file-read`) before patching.

### 2. Create, publish, and iterate on an artifact

:::tabs Choose a publishing mode
### Inline files

Pass `org`, `project`, `name`, and `files` to create the static service, provision its generated HTTPS domain, pack and stage the bundle, and wait until `live` in one tool call:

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

For binary assets (PNG, WOFF2, PDF), include `"encoding": "base64"` on the file entry.

### Local dir (stdio)

When a local agent builds `./dist` with Vite, Astro, or a static export, pass `dir` directly (up to 256 MiB):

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

### Patch update

For follow-up edits, avoid replacing the full tree. Send only modified paths with `mode: "patch"` and pin the reviewed `base_deployment_id`:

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
:::

By default, `berth_publish_static` follows SSE progress and returns structured JSON (`url`, `service_id`, `deployment_id`, `status`, `file_count`, `size_bytes`, `unchanged`, `log_tail`). Always verify `status === "live"` before announcing the URL. On `409 version_conflict`, inspect the live snapshot via `berth_read` (`static files`, `static file-read`, or `static diff`), reconcile concurrent changes, and retry with the new `base_deployment_id` (reserve `force: true` for intentional overwrites).

### 3. Agent instruction recipe for design-to-publish workflows

The MCP server exposes built-in `publish-static-site` and `remix-artifact` prompts. To make an agent automatically publish generated prototypes, dashboards, or reports without manual copying, add instructions like these to `CLAUDE.md`, `AGENTS.md`, or client project rules:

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

In the web console, opening any static site and clicking **CLI / MCP** copies pre-filled CLI commands, MCP JSON payloads, and agent instructions populated with that site's real `org`, `service`, `env`, and `base_deployment_id`.

## Turning a static site into a full artifact site {#artifact-site}

Beyond serving plain static files, Berth's edge runtime adds four capabilities that turn zero-container static services into self-contained, stateful, full-stack artifact sites.

### 1. Single-file promotion and Edge auto-viewer (`artifact_kind` / `auto_viewer`)

- **Single HTML promotion**: uploading a single `.html` file (for example `prototype.html`) automatically promotes it to `/index.html` at the site root.
- **Structured artifact rendering**: when a bundle has no `index.html` and holds a single structured source file, ingress edge nodes render it locally with a strict nonce-bound CSP (up to `256 KiB` preview, zero external script or remote image fetches):

| File extension | Automatic `artifact_kind` | Edge viewer behavior |
|---|---|---|
| `.md`, `.markdown` | `doc` | Local Goldmark document renderer with automatic heading TOC; raw HTML and non-`http(s)` links are escaped or stripped |
| `.csv`, `.tsv`, `.json` | `data` | Escaped tabular viewer (up to `200` rows × `32` columns, `4096` bytes per cell) with raw file download |
| `.svg` | `diagram` | Isolated SVG viewer page |
| Image / PDF / audio / video | `gallery` (requires `auto_viewer: true`) | Single-asset viewer, or a paginated gallery (`100` items/page) for media-only directories |

Set `artifact_kind: "site"` to disable automatic document/data rendering when serving raw source files. `title` and `description` populate the Edge viewer header.

### 2. Persistent JSON state without a backend (`/_berth/state/{key}`)

Interactive prototypes often need to persist form state, comments, checklists, or design settings across reloads. Enable the project KV capability and toggle **Artifact state** (`state_enabled: true`) on the static service to expose `/_berth/state/{key}` on the same origin:

- **Isolation and durability**: stored in the environment's project KV under `artifact:<service_id>:<key>`, persisting across subsequent publishes.
- **HTTP contract**:
  - `GET /_berth/state/{key}` returns stored JSON (`200`, `application/json`, `Cache-Control: no-store`, or `404` when absent).
  - `PUT /_berth/state/{key}` writes valid UTF-8 JSON up to **64 KiB** and returns `204` (`413` if oversized, `400` if invalid JSON).
  - `DELETE /_berth/state/{key}` deletes the key and returns `204`.
  - Keys must match `[A-Za-z0-9][A-Za-z0-9_.-]{0,127}`.
- **Authorization and rate limits**:
  - `PUT` and `DELETE` enforce same-origin checks (`Origin` / `Sec-Fetch-Site`).
  - Writes require a signed-in org member on a Berth Gate-protected environment (share links alone do not grant write rights), unless `state_public_write: true` is explicitly enabled (never store sensitive data in public-write state).
  - Rate-limited per client IP and service at **60 reads/min and 20 writes/min** (`429` with `Retry-After`).

Browser code inside an artifact reads and writes directly against the same origin:

```js
// Read saved prototype review state
const res = await fetch('/_berth/state/review-notes')
const state = res.ok ? await res.json() : { items: [] }

// Persist updated JSON state (up to 64 KiB UTF-8)
state.items.push({ id: crypto.randomUUID(), text: 'Update header contrast' })
await fetch('/_berth/state/review-notes', {
  method: 'PUT',
  headers: { 'Content-Type': 'application/json' },
  body: JSON.stringify(state),
})
```

### 3. Same-origin service proxies (`proxy_routes`)

When a static artifact needs server-side logic, database access, or secret-bearing upstream API calls, configure up to **10** same-origin proxy routes pointing at HTTP services or Workers in the same organization, project, and environment:

```json
{
  "proxy_routes": [
    { "prefix": "/api/", "service_id": "svc_worker_api", "strip_prefix": true }
  ]
}
```

- Prefixes must begin and end with `/`, cannot use `/_berth/`, and match longest-prefix first.
- Target services need no public hostname, browser calls avoid CORS preflights, and proxied paths inherit the static site's Berth Gate protection and WAF rules.
- Keep private backend endpoints authenticated whenever the static site itself is public.

### 4. Routing rules, headers, WASM isolation, and embedding

- **Routing flags**: `spa_fallback` (serves `/index.html` for unmatched non-asset routes), `clean_urls` (maps `/about` to `/about.html` or `/about/index.html`), `not_found_page` (default `/404.html`), and `directory_listing`.
- **`_redirects` and `_headers`**: accepted in repository/upload root or managed visually under the service's **Rules** settings (service-level rules compile after repo rules, so service headers take precedence). Use the built-in **WASM Cross-Origin Isolation** preset when an artifact needs `SharedArrayBuffer` (`Cross-Origin-Opener-Policy: same-origin` and `Cross-Origin-Embedder-Policy: require-corp`).
- **Iframe embedding**: copy the sandboxed embed snippet from the service's **Files (Studio)** toolbar to embed published prototypes into docs, wikis, or dashboards:

```html
<iframe src="https://pricing-calculator-production.acme.preview.example.com/" title="Berth" width="100%" height="600" sandbox="allow-scripts" loading="lazy" referrerpolicy="no-referrer"></iframe>
```

## CLI, Studio workbench, Git builds, and sandbox publishing {#workflows}

### CLI publishing and incremental patches

```bash
# 1. Create a site and publish a directory, archive, or single file (writes .berth/site.json)
berth publish ./dist --org org_example --project prj_example --name docs --spa --clean-urls

# 2. Reuse the saved binding and optimistic lock on subsequent runs (logs on stderr, URL on stdout)
berth publish -m "Refresh hero layout"

# 3. Patch selected files without needing the full build directory (up to 16 MiB JSON)
berth static patch --file index.html=index.html --file assets/chart.png=chart.png --delete old.css -m "Fix chart"

# 4. Inspect snapshots and diff two retained deployments
berth static files --org org_example --deployment dep_live
berth static file-read --org org_example --deployment dep_live --path index.html
berth static diff --org org_example --service svc_example --from dep_old --to dep_live
```

CLI and browser directory uploads share `.berthignore` semantics (per-segment Go `path.Match` syntax; `.git`, `.berth`, and OS metadata are skipped automatically). On `409 version_conflict`, inspect the live deployment ID reported in the error, reconcile changes, and retry with `--base-deployment-id dep_live` (use `--force` only for intentional overwrites). See [static publish-files](/docs/commands/static-publish-files), [static patch](/docs/commands/static-patch), and [static diff](/docs/commands/static-diff).

### Console Studio workbench

Every static site appears directly in its project's **Services** canvas and grid alongside other services. Opening a static site provides a dedicated workbench matching Berth's Worker layout:

- **Overview**: 7-day Edge traffic summary, full-page drag-and-drop upload (folders, `.zip`, `.tar.gz`, or single files), live SSE deployment progress and logs, access status, and TTL indicator.
- **Files (Studio)**: full-bleed CodeMirror editor paired with a network-isolated draft preview iframe (`sandbox="allow-scripts"`, CSP blocks outbound network calls), desktop/tablet/phone viewport toggles, Prettier formatting, UTF-8 text file creation/deletion (≤ 4 MiB per file), and atomic publishing via `PATCH /static-files`.
- **Deployments**: per-snapshot file manifest explorer, side-by-side / unified **Compare versions** diff viewer, and instant rollback.
- **Logs / Domains / Analytics / Settings**: full build/deployment log search (`source=build`), custom domains and ACME HTTPS, Edge traffic analytics, and visual `_redirects`, `_headers`, proxy routes, KV state, and metadata configuration.

### Git-built static sites

Select **Build from Git repository** during creation (or pass `--kind static --repo-url ...` in the CLI) for GitHub, GitLab, or Gitea repositories:

- Configure `output_dir` (defaults to `dist`) and an optional exec-form `build_command` (`["pnpm", "run", "build"]`, never invoked through a shell).
- Supports push-triggered builds, BuildKit secret mounts, redacted build logs, and PR/MR previews; only `output_dir` is packed into the `.site` bundle served from ingress with zero running containers.

### Publishing directly from an isolated sandbox {#sandbox}

When an agent needs to execute untrusted build or data-generation scripts (Node/Vite bundling, Python charts, static report generators) inside a locked-down [isolated sandbox](/docs/apps/sandboxes), publish `/home/user/dist` directly to a live static site:

```bash
# Export /home/user/dist from a running sandbox into a new static site
berth sandbox publish --org org_example --sandbox sbx_01abc \
  --path /home/user/dist --project prj_example --name quarterly-report --wait

# Replace an existing static site from a running sandbox
berth sandbox publish --org org_example --sandbox sbx_01abc \
  --path /home/user/dist --service svc_example --wait
```

The control plane streams a filtered tar archive over the mTLS agent channel directly from the sandbox workspace, rejecting links and special files and applying sandbox secret redaction before packing — so the sandbox itself can stay completely `isolated` with no outbound network access. See [sandbox publish-static](/docs/commands/sandbox-publish-static).

## Expiry, access protection, and traffic analytics {#operations}

- **Temporary site TTL**: pass `--ttl 24h` / `--ttl 7d`, `ttl_seconds` (up to `365d`, `0` clears), or set an expiry in settings. A background sweeper checks every minute, pauses expired sites, withdraws edge routes, records `service.static_expired`, and preserves bundle history so owners can extend and resume if needed.
- **Private reviews and share links**: static sites inherit project-level Access Protection (Berth Gate) and signed, time-limited share links — ideal for internal design reviews or client demos without client-side password hacks.
- **Zero-script Edge analytics and Evumi**: ingress nodes automatically count requests, estimated visitors, bytes transferred, and status codes with no script injection. View the 7-day trend on the site's **Overview**, full charts under **Analytics**, or via `berth static stats --org org_example --service svc_example --range 30d --table`. When an Evumi provider is configured, `auto_evumi` optionally provisions deeper analytics for public sites (enabled by default for sites with no expiry or more than 24 hours remaining; pass `--auto-evumi=false` to opt out).

## Related pages {#related}

- [Services, Git and operations](/docs/apps/services)
- [Isolated sandboxes](/docs/apps/sandboxes)
- [Connect MCP](/docs/mcp/connect)
- [Authorization and scopes](/docs/mcp/authorization)
- [Command reference](/docs/commands) (search `static`)

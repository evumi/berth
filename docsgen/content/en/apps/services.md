---
nav: Services, Git and operations
summary: Service kinds (http, grpc, background, static), public TCP/UDP ports, GitLab/Gitea, autoscaling, Eng/QA RBAC, release controls, CI tokens & deploy hooks, encrypted backups/restores, and status pages
---
# Services, Git and operations

This guide summarizes the application lifecycle capabilities available in the console, CLI, and MCP alongside [first deployment](/docs/cli/first-deploy), [X-Berth headers](/docs/apps/headers), [OpenTelemetry](/docs/platform/otel), and [Notifications](/docs/platform/notifications).

## Service kinds {#kinds}

Every non-database, non-Worker service has a `kind` (default `http`). Changing `kind` or `health.command` takes effect on the next deployment so live instances are never probed with the wrong protocol during rollout:

| Kind | Traffic and domains | Health check | Notes |
|---|---|---|---|
| `http` | Public or internal HTTP/1.1 via Berth Edge and Traefik | HTTP `health.path` or TCP connect | Supports edge cache, toolbar, WAF, geo routing, and analytics |
| `grpc` | Public HTTP/2 over TLS (Traefik `websecure`) → `h2c://` to container; port required | `grpc.health.v1.Health/Check` (optional `health.grpc_service`) | Skips HTTP Edge proxy; hosts guarded by preview protection, block-mode WAF, or scripts answer `EDGE_UNAVAILABLE` |
| `background` | Private worker/consumer; `port` must be `0`, `public` false, no domains | Optional exec-form `health.command` (`["CMD", ...]`, never via shell) | Image-baked `HEALTHCHECK` is ignored; restarts on failure |
| `static` | Zero-container edge hosting (`instances: 0`, `port: 0`) served directly from immutable `.site` bundles on every ingress node | None (instant activation) | Supports `_redirects`, `_headers` (service header overrides apply after repo `_headers`), `clean_urls`, `spa_fallback`, pre-compressed Brotli/gzip, WAF response-header inspection, direct archive upload, and instant rollback |

Configure with [berth service create](/docs/commands/service-create) or [berth service update](/docs/commands/service-update). Static bundle storage defaults to platform settings (`panel_local`, S3, or Berth Object Storage) and can be overridden per organization. For MCP publishing, Studio editing, same-origin proxies, and `/_berth/state`, see [Static sites & artifacts](/docs/apps/static-sites).

## Public TCP/UDP port exposure {#public-ports}

Ordinary non-static, non-database services can expose raw TCP or UDP ports in two modes (default allocatable range `20000–29999`, plus optional platform-allowlisted custom ports configured via [platform public-ports-set](/docs/commands/platform-public-ports-set)):

- **Direct (`mode: "direct"`)**: binds a host port on the service's worker node and enforces `allow_cidrs` (and optional per-IP UDP packet rate limits) in host firewall chains.
- **Forwarded (`mode: "forwarded"`)**: opens an L4 TCP listener on a chosen ingress or listener node (`listener_node_id`) and forwards traffic over the encrypted node mesh to the worker container, with optional `PROXY` protocol and CIDR filtering.
- **Commands & quotas**: configure per service with [service public-ports](/docs/commands/service-public-ports) and [service public-ports-set](/docs/commands/service-public-ports-set); bounded by each organization's `max_public_ports` quota.

## Git providers: GitHub, GitLab and Gitea {#git}

In addition to GitHub App installations, organizations can connect self-hosted or cloud **GitLab** and **Gitea** instances with an access token:

- **Push deploys and MR/PR previews**: connected repositories register webhooks automatically for push deploys, merge/pull request preview environments, commit statuses, and preview URL comments.
- **Security boundaries**: fork PRs never deploy automatically and require member approval; preview environments never inherit production variables unless explicitly copied. Access tokens stay encrypted (`last4` metadata only).
- **Commands**: [git connect](/docs/commands/git-connect), [git connections](/docs/commands/git-connections), [git repos](/docs/commands/git-repos), [git rotate](/docs/commands/git-rotate), and [git disconnect](/docs/commands/git-disconnect).

## Roles, project isolation, autoscaling and release controls {#releases}

- **Capability RBAC & project isolation**: organization roles are `owner`, `eng` (legacy `member` aliases `eng`), `qa`, and `viewer`, with `access_scope` (`all_projects` or `selected_projects`). Project-scoped members and machine tokens only see granted projects (other projects return `404`; org-wide routes return `403`). Architecture changes (services, domains, public ports, storage, backups) require `owner`/`admin`/`eng`, while `qa` can deploy, approve/reject when policy allows, manage variables, triage errors, and manage alert silences/monitors. Manage per-project grants with [project members](/docs/commands/project-members) and [project member-set](/docs/commands/project-member-set).
- **In-place scaling and autoscaling**: scale stateless services in place without rebuilding, or configure `autoscale` (`min`, `max`, and any combination of `cpu_percent`, `memory_percent`, `qps_per_replica`, `p95_latency_ms`, `in_flight_per_replica`) for production environments. Quotas count an autoscaled service at its `max`; `autoscale_blocked` and `autoscale_at_max` alerts surface quota/capacity limits. Inspect scaling decisions via [service scale-events](/docs/commands/service-scale-events).
- **Production release controls & ChatOps approvals**: organization owners (and project admins for project overrides) can set explicit `deployer_roles` / `approver_roles` sets (`owner`, `eng`, `qa`), `required_approvals` (`0–3`), `forbid_self_approval`, `rollback_needs_approval`, `approval_timeout_hours` (`1–168`), and `once` or `weekly` freeze windows with timezones. Rollbacks bypass freeze windows, and autoscaling is never blocked by freezes or pending approvals. Users who pair a chat identity (Telegram, Slack, Feishu, Discord) can approve or reject held releases directly from chat cards. See [org release-policy](/docs/commands/org-release-policy) and [org approvals](/docs/commands/org-approvals).
- **Pause and resume**: [service pause](/docs/commands/service-pause) cancels queued/running deployments and stops containers in every environment while keeping settings, variables, domains, volumes, and history intact (public domains return `503 SERVICE_PAUSED`; new deployments return `409 service_paused`). [service resume](/docs/commands/service-resume) restarts the live image without rebuilding and catches up pushes or active PR previews missed while paused.

## CI/CD machine tokens, deploy hooks and status pages {#ci-status}

- **CI/CD machine tokens (`bmt_`)**: owners create short- or long-lived (`1–365` days) headless pipeline tokens capped at `viewer`, `qa`, or `eng` (never `owner`), scoped to explicit OAuth scopes, an optional single project, and optional `allow_cidrs`. Tokens are shown once and blocked from account, OAuth, MCP, and variable-reveal endpoints. See [org machine-tokens](/docs/commands/org-machine-tokens) and [org machine-token-create](/docs/commands/org-machine-token-create).
- **Production deploy hooks (`bdh_`)**: trigger `rebuild`, `redeploy`, or `pull_image` production deploys (with optional commit SHA `ref` override for Git rebuilds) from CI or external systems without issuing a full API token (`Authorization: Bearer bdh_...`). See [service deploy-hooks](/docs/commands/service-deploy-hooks) and [service deploy-hook-create](/docs/commands/service-deploy-hook-create).
- **GitHub Actions deploy trusts**: jobs of one GitHub repository exchange their OIDC token for a 15-minute grant (`bdg_`) that can only deploy one service to production, so no secret is stored in GitHub. Bind a trust to a branch, a GitHub environment, or both. See [service deploy-trust-create](/docs/commands/service-deploy-trust-create).
- **Public status pages**: publish sanitized status pages (`/api/v1/public/status/{slug}` and `/feed.atom`) backed by Berth services and uptime monitors with manual incident timelines and component impact tracking.

## Organization variables and portable export {#variables-export}

- **Shared organization variables**: define variables once per org and scope them to production, previews, selected projects, or selected services (excluding databases). Values remain hidden by default (`last4` only; explicit audited reveal via [org-variable reveal](/docs/commands/org-variable-reveal), never over MCP). Check impact before redeploying with [org-variable affected](/docs/commands/org-variable-affected) and [variable inherited](/docs/commands/variable-inherited).
- **Export and import**: [org export](/docs/commands/org-export) exports projects, services (including `otel` config), variable names, and domains to a portable file (`--include-values` seals secret values with a passphrase). [org import](/docs/commands/org-import) supports `--dry-run` planning before applying changes.

## Automatic DNS records and HTTPS providers {#dns}

Berth manages platform-generated domains and organization custom domains separately, with automatic ACME DNS-01 wildcards, renewal, and optional automatic DNS record management for custom domains. Supported DNS providers:

- Cloudflare
- Alibaba Cloud DNS
- Tencent Cloud DNSPod
- Baidu Cloud DNS
- AWS Route 53
- DigitalOcean
- Hetzner

Issued certificates can be moved to another DNS provider without interrupting traffic.

## Backups, encryption, one-click restore and volume backups {#databases}

- **Passphrase envelope encryption (`BERTHBK1`)**: owners can set or rotate an organization backup encryption passphrase (≥ 16 chars) via [org backup-encryption-set](/docs/commands/org-backup-encryption-set). Database dumps, PostgreSQL PITR archives, and volume backups are sealed with Argon2id + framed XChaCha20-Poly1305 while retaining older key versions for reading historical backups.
- **One-click restore & audited download**: restore any succeeded database backup into a new database ([service backup-restore](/docs/commands/service-backup-restore)), inspect restore jobs ([service backup-restores](/docs/commands/service-backup-restores)), or prepare a single-use `raw` / `decrypted` download link ([service backup-download](/docs/commands/service-backup-download), audited, `secrets:reveal`).
- **Application volume backups**: ordinary services with named volumes support `online` or `quiesce` consistency modes, `exclude_globs` ([service backup-settings-set](/docs/commands/service-backup-settings-set)), scheduled/manual backups, and `in_place` (generational swap with rollback safety) or `clone` restores.
- **Dump imports & backup schedules**: import PostgreSQL, MySQL, and MongoDB dumps by upload or `http(s)` URL ([database import-url](/docs/commands/database-import-url), [database import-start](/docs/commands/database-import-start)) with optional `--backup-first`, and configure hourly, daily, weekly, monthly, or custom cron schedules with timezone and retention policies to an organization S3 target ([org backup-target](/docs/commands/org-backup-target)).

---
nav: Services, Git and operations
summary: Service kinds (http, grpc, background), GitLab and Gitea, autoscaling, release controls, pause/resume, org variables, automatic DNS, database imports and portable export
---
# Services, Git and operations

This guide summarizes the application lifecycle capabilities available in the console, CLI, and MCP alongside [first deployment](/docs/cli/first-deploy), [X-Berth headers](/docs/apps/headers), and [OpenTelemetry](/docs/platform/otel).

## Service kinds {#kinds}

Every non-database, non-Worker service has a `kind` (default `http`). Changing `kind` or `health.command` takes effect on the next deployment so live instances are never probed with the wrong protocol during rollout:

| Kind | Traffic and domains | Health check | Notes |
|---|---|---|---|
| `http` | Public or internal HTTP/1.1 via Berth Edge and Traefik | HTTP `health.path` or TCP connect | Supports edge cache, toolbar, WAF, geo routing, and analytics |
| `grpc` | Public HTTP/2 over TLS (Traefik `websecure`) → `h2c://` to container; port required | `grpc.health.v1.Health/Check` (optional `health.grpc_service`) | Skips HTTP Edge proxy; hosts guarded by preview protection, block-mode WAF, or scripts answer `EDGE_UNAVAILABLE` |
| `background` | Private worker/consumer; `port` must be `0`, `public` false, no domains | Optional exec-form `health.command` (`["CMD", ...]`, never via shell) | Image-baked `HEALTHCHECK` is ignored; restarts on failure |

Configure with [berth service create](/docs/commands/service-create) or [berth service update](/docs/commands/service-update).

## Git providers: GitHub, GitLab and Gitea {#git}

In addition to GitHub App installations, organizations can connect self-hosted or cloud **GitLab** and **Gitea** instances with an access token:

- **Push deploys and MR/PR previews**: connected repositories register webhooks automatically for push deploys, merge/pull request preview environments, commit statuses, and preview URL comments.
- **Security boundaries**: fork PRs never deploy automatically and require member approval; preview environments never inherit production variables unless explicitly copied. Access tokens stay encrypted (`last4` metadata only).
- **Commands**: [git connect](/docs/commands/git-connect), [git connections](/docs/commands/git-connections), [git repos](/docs/commands/git-repos), [git rotate](/docs/commands/git-rotate), and [git disconnect](/docs/commands/git-disconnect).

## Autoscaling, release controls and pause {#releases}

- **In-place scaling and autoscaling**: scale stateless services in place without rebuilding, or configure `autoscale` (`min`, `max`, and any combination of `cpu_percent`, `memory_percent`, `qps_per_replica`) for production environments. Quotas count an autoscaled service at its `max`. Inspect scaling decisions via [service scale-events](/docs/commands/service-scale-events).
- **Production release controls**: organization owners can set an org default or per-project release policy defining who may release to production, `required_approvals` (`0–3`), `forbid_self_approval`, `rollback_needs_approval`, `approval_timeout_hours` (`1–168`), and `once` or `weekly` freeze windows with timezones. Rollbacks bypass freeze windows, and autoscaling is never blocked by freezes or pending approvals. See [org release-policy](/docs/commands/org-release-policy) and [org approvals](/docs/commands/org-approvals).
- **Pause and resume**: [service pause](/docs/commands/service-pause) cancels queued/running deployments and stops containers in every environment while keeping settings, variables, domains, volumes, and history intact (public domains return `503 SERVICE_PAUSED`; new deployments return `409 service_paused`). [service resume](/docs/commands/service-resume) restarts the live image without rebuilding and catches up pushes or active PR previews missed while paused.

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

## Database dump imports and backup schedules {#databases}

- **Dump imports**: import PostgreSQL, MySQL, and MongoDB dumps either by uploading in the web UI or staging from an `http(s)` URL ([database import-url](/docs/commands/database-import-url), [database import-start](/docs/commands/database-import-start)), with optional pre-import backup (`--backup-first`) and live progress tracking.
- **Backup schedules**: configure hourly, daily, weekly, monthly, or custom cron schedules with explicit timezone and retention policies to an organization S3 backup target ([org backup-target](/docs/commands/org-backup-target)).

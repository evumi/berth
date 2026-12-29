<p align="center"><img src="docs/assets/logo.svg" alt="Berth logo" width="80" height="80"></p>

# Berth

**English** | [简体中文](README.zh-CN.md)

A lightweight, self-hosted PaaS. Deploy GitHub, GitLab, and Gitea repositories, Docker images, Compose apps, Workers, and gVisor sandboxes to your own Linux servers, with one place to manage releases, domains, HTTPS, PR previews, databases, OpenTelemetry, and multiple nodes.

<p align="center"><img src="docs/assets/social-preview.png" alt="Berth — Self-hosted PaaS for apps & AI agents" width="100%"></p>

**Start with the [deployment guide](docs/DEPLOYMENT.md).** It covers single-server installation, wildcard previews, public node domains, agent connection domains, multi-node networking, CLI operations, verification, and troubleshooting. You can also give it to an AI operator to follow step by step. Features below describe the current source; when installing a published release, check that version's capabilities and `--help` output.

## Architecture

- **`berth-panel`**: a Go control plane with an embedded TanStack Start UI and SQLite. Owns the API, scheduling, certificates, deployment orchestration, and node connections.
- **`berth-agent`**: one per node. Connects over mTLS and manages the local container engine (Docker by default, or opt-in rootful Podman 6.0+ on worker and ingress nodes), health checks, logs, and resource collection, spawning **`berth-builder`** on demand for BuildKit/Railpack/Git builds so idle nodes carry zero build-stack RAM.
- **Traefik**: HTTP ingress. Agents apply routes; the control plane manages HTTPS certificates through lego.
- **Headscale + Tailscale**: an optional private network across nodes. The installer does not provision Headscale. A single server does not need it; multiple nodes can also use a connected private LAN.
- **`berth` CLI**: a standalone client with browser PKCE or device-code authorization and JSON output for terminal workflows and AI automation.
- **Optional plugins (`/o/$org/plugins`)**: `berth-waf` (Coraza/CRS firewall), `berth-moe` (isolated MoeJS JavaScript extensions), `geoplugin` (DB-IP geographic routing), and `berth-otel` (isolated OpenTelemetry collector/aggregator). Executable plugins ship as separately signed release binaries isolated via `CLONE_NEWNET`, `chroot`, and cgroup v2 (`pluginhost`) and are off by default; `berth-waf` is also bundled in the release archive (`plugins/`) and staged from there first, falling back to the signed release download. Application containers do not each need a plugin installation.

Memory usage depends on service count, build concurrency, platform capabilities, and optional components. The control-plane process's memory usage is not a capacity budget for the whole node.

## Capabilities

| Capability | Current behavior |
|---|---|
| Application deployment | GitHub, GitLab, Gitea, Docker images, Compose, and built-in or remote templates; `http`, `grpc`, `background`, and zero-container Edge `static` sites (`.site` bundles, `_redirects`/`_headers`, `clean_urls`, `spa_fallback`, instant rollback). Uses a Dockerfile when available, otherwise Railpack |
| Releases and scaling | Blue-green, rolling, and canary strategies; in-place scaling and CPU/memory/QPS/P95-latency/in-flight autoscaling; production freeze windows, role-set release approvals (`owner`/`eng`/`qa`) with ChatOps approval cards, CI deployments after your tests with the [`berth-deploy`](https://github.com/evumi/berth-deploy) GitHub Action (static files, images by digest or source, no stored token) or `berth ci setup` for GitHub, GitLab and Gitea; CI machine tokens (`bmt_`) & deploy hooks (`bdh_`); service pause/resume. Stateful services stop before restarting by default |
| PR / manual previews | Separate environments and domains, isolated variables, access protection, and share links. Fork PRs require member approval; production variables are not inherited by default |
| Preview reclamation | By default, containers and environment-local data are reclaimed after 24 hours without successful access, while configuration is retained. Shared preview capability data has a separate lifetime; never use a preview as the only copy of important data |
| HTTPS, DNS & public ports | Separate management for platform-generated and organization-owned domains; Cloudflare, Alibaba Cloud DNS, Tencent Cloud DNSPod, Baidu Cloud DNS, AWS Route 53, DigitalOcean, and Hetzner; wildcards, automatic DNS records, automatic renewal, certificate reuse, global records, and provider switching; plus public TCP/UDP port exposure (Phase 1 Direct and Phase 2 cross-node L4 TCP forwarder) |
| Databases & backups | Postgres, MySQL, Redis, MongoDB, and libSQL; service linking, secret injection, workbench, dump imports, scheduled backups, passphrase envelope encryption (`BERTHBK1`) for DB/PITR/volume backups, one-click restore/download, and replication. External access and TLS depend on the engine. Replicated databases take a preferred primary region, read URLs (`POSTGRES_READ_URL`, `MYSQL_READ_URL`, `REDIS_READ_URL`) that read from a nearby replica, and optional multi-ingress external access. Node offline and region moves work for every engine, single-copy databases by replication. Redis, libSQL and MongoDB fail over by themselves; PostgreSQL and MySQL need an owner's forced promotion, and a returning old primary is fenced. See [Recovery](docs/RECOVERY.md) |
| Workers | Edit TypeScript and full-stack projects in the browser; npm dependencies, file-based routing, debugging, previews, and promotion of the same image. Optional SQLite/libSQL document database |
| Platform capabilities | Config, KV, Cron, Queues (with delayed messages), Alarms, S3 object storage, D2, Analytics, and OpenTelemetry (`otel`), enabled per project with separate production and shared preview scopes. KV and queues can run as one cell per region. Object storage runs on VaultS3 as one node, with standby and read-standby nodes, or as a 3 or 5 member cluster (migrated in from single-node storage, with a 7-day archive and rollback); public buckets can serve through the ingress edge cache on their own domains. JS / Go SDKs and a Cloudflare Queues-compatible REST API. See [Platform services](docs/PLATFORM-SERVICES.md) |
| Monitoring, OTel & Errors | Runtime and build logs, CPU/memory/network metrics; public HTTP ingress QPS, request counts, 5xx ratios, and status-code distributions (7 days of history); alerts, alert silences, uptime monitors, and public status pages; plus optional `berth-otel` (built-in per-org RED/traces/service map/lightweight error tracking with exception fingerprinting, triage, and `error_new`/`error_spike` alerts in 90d/100 MB FIFO storage, browser RUM, optional OTLP export, and one-click `otel-lgtm`, `jaeger`, and `victoriatraces` templates) |
| Multiple nodes | Docker (default) or opt-in rootful Podman 6.0+ on worker/ingress nodes; ingress, runtime, and build roles; scheduling, resource views, deployment regions, draining, volume migration, and migration during node retirement. An optional private registry distributes build images across nodes |
| Cloud compute & GitHub Runners | Pluggable multi-cloud VM lifecycle (GCP, Vultr, AWS EC2, Hetzner Cloud, Oracle Cloud OCI) with zero-secret HTTPS bootstrap, warm pools (`min_instances`), auto-scaling elastic builders (with BuildKit registry cache) and stateless workers, billing-aware idle & orphan reclamation, and emergency kill switch; plus cost-first GitHub Actions self-hosted runners (free static gVisor sandboxes, dedicated CI hosts, hourly warm VM reuse `same_org_hourly`, isolated Docker VMs, persistent LRU Actions Cache Proxy, and `berth cloud` / `berth runner` CLI). See [Cloud Compute Setup](docs/CLOUD-COMPUTE-SETUP.md) |
| Security, RBAC & plugins | Organization & per-project isolation (`owner`/`eng`/`qa`/`viewer` capability RBAC), variables hidden by default (org- and env-scoped), log redaction, gVisor (`runsc`), auditing, two-factor sign-in (TOTP with recovery codes, admin reset), optional WAF (`berth-waf`) with custom rules, presets, rate limits and a platform log tab, MoeJS JavaScript extensions (`berth-moe`) for request rules, deployment policies, notification templates, and inbound webhooks, GeoIP routing (`geoplugin`), and `berth-otel` |
| Operations and recovery | Notifications (10 channels: Webhook, Slack, Telegram, Honk, Discord, Feishu, DingTalk, WeCom, PagerDuty, Email via Resend/SMTP UI), quotas, node storage breakdown and safe cleanup, portable org export/import, signed R2 updates, encrypted control-plane backups, recovery verification, and planned migrations |

[Optional geographic routing](docs/GEO-ROUTING.md), with optional city-level client location headers (off by default; the country header never depends on them)

HTTP metrics count completed requests observed at ingress; they are not distributed traces or complete access logs. A database does not receive HTTP QPS or status-code metrics merely because its external TCP port is open. Initial samples, restarts, and collection gaps do not generate artificial traffic. See [API: Logs and metrics](docs/API.md#logs-and-metrics).

## Installation

Target servers need Linux amd64 / arm64, systemd, and Docker Engine. Plan the panel domain, generated-domain base, and ingress IP before deploying applications.

Read `tag_name` from the public [stable release index](https://releases.evumi.dev/berth/latest.json), then replace `vX.Y.Z` below with that exact version. Release downloads do not require a GitHub token; application repositories are authorized separately.

```sh
curl -fSLo install.sh https://releases.evumi.dev/berth/vX.Y.Z/install.sh
sudo sh install.sh --version vX.Y.Z \
  --domain berth.example.com \
  --base-domain preview.example.com \
  --public-ip 203.0.113.10 \
  --acme-email ops@example.com \
  --http 127.0.0.1:7000
```

Replace the example domains and IP and configure DNS before installation. Use an SSH tunnel to local port 7000 for initial setup. Add `--require-signature` when `minisign` is installed, or `--install-docker` when Docker is missing. See [Install the control node](docs/DEPLOYMENT.md#3-install-the-control-node).

Generated domains look like `web-production.team1.preview.example.com` and `web-pr-42.team1.preview.example.com`. Both need a certificate for `*.team1.preview.example.com`; `*.preview.example.com` alone does not cover them. DNS records and certificates are separate configuration steps. See [Wildcard previews](docs/DEPLOYMENT.md#5-configure-wildcard-previews).

For additional nodes, use the command generated by **Nodes → Add node**. Do not run the control-node installer on every machine. A node's public address, the gRPC panel endpoint, and application domains serve different purposes; see [Node domains and enrollment](docs/DEPLOYMENT.md#7-node-domains-and-enrollment).

To remove Berth, see [Uninstalling](docs/UNINSTALL.md): remove nodes in the panel first, run [scripts/uninstall.sh](scripts/uninstall.sh) on each node (a dry run without `--yes`; `--keep-data` by default, `--purge` deletes data), and uninstall the control node last.

### CLI

```sh
brew install evumi/berth/cli
berth login --panel https://berth.example.com
berth help
```

For a terminal without a browser, use `berth login --panel https://berth.example.com --device`. Linux and Windows binaries are available in the release directory. Upgrade a Homebrew installation with `brew upgrade evumi/berth/cli`. See the [CLI documentation](cli/README.md) for commands, permissions, variable files, and automation.

### AI agents (MCP)

Claude Code, Codex, Cursor and other MCP clients can operate Berth. Remote: point the agent at `https://berth.example.com/mcp` (`claude mcp add --transport http berth https://berth.example.com/mcp`); it signs in through the browser, gets a grant that works only on `/mcp`, and shows up under **Account → Authorized clients**. Local: `claude mcp add berth -- berth mcp` reuses the CLI's sign-in. The **Account** page has copyable setup for each tool. Every call goes through the same permission checks as the CLI, and commands that reveal secrets or database data are hidden unless you turn them on. See [MCP](cli/README.md#mcp).

## Platform variables

Non-secret deployment metadata, including `BERTH_ENV`, `BERTH_DEPLOYMENT_ID`, `BERTH_GIT_COMMIT_SHA`, and `BERTH_PROJECT_PRODUCTION_URL`, is available during builds and at runtime. See [Deployment variables](docs/DEPLOYMENT-VARIABLES.md) for the full list and usage.

Config, KV, Cron, Queues, Alarms, and object-storage binding variables are injected when service containers and one-off jobs start; they are not automatically passed to builds. Never expose `BERTH_CONFIG_TOKEN`, `BERTH_KV_URL`, `BERTH_SIGNING_SECRET`, platform-generated `CRON_SECRET`, or `BERTH_S3_*` credentials to browsers. The ordinary variable-reveal API does not return these platform credentials.

`@evumi/berth-config` and `@evumi/berth` are for server-side code. Browsers access required data through the application's backend. Do not copy credentials into `NEXT_PUBLIC_*`, `VITE_*`, build-time `define` settings, HTML, or client props. BuildKit secrets protect transport; they cannot prevent application code from writing secrets into build artifacts.

## Local development

Docker is required. `go.mod` pins the Go toolchain; use `GOTOOLCHAIN=auto`. The frontend uses pnpm. These commands use POSIX shell syntax; enter `sh` first if your shell is fish.

```sh
make web
make build
make dev-up
./bin/berth-panel --data-dir .berth/panel --http 127.0.0.1:7000 --grpc 127.0.0.1:7001 --no-acme
```

Enroll and run the local agent in another terminal:

```sh
set -a
. .berth/panel/bootstrap-join.env
set +a
./bin/berth-agent enroll --panel 127.0.0.1:7001 --ca-sha256 "$BERTH_CA_SHA256" --data-dir .berth/agent
unset BERTH_JOIN_TOKEN
./bin/berth-agent run --panel 127.0.0.1:7001 --data-dir .berth/agent \
  --traefik-api http://127.0.0.1:18082 --traefik-metrics http://127.0.0.1:18083/metrics
```

Open `http://127.0.0.1:7000` to initialize the panel. Development Traefik uses ports 18080 / 18443. Check an actual service domain:

```sh
curl -k --resolve '<actual-service-domain>:18443:127.0.0.1' 'https://<actual-service-domain>:18443/'
```

Use `-k` only for this local `--no-acme` environment. Run the frontend separately with `cd web && pnpm dev`, or use `pnpm dev:mock` for a UI preview without a backend.

```sh
make test
make test-docker
cd web
pnpm typecheck
pnpm build
pnpm screenshots
pnpm e2e:real
```

## Releases, upgrades, and recovery

- A `v*` tag triggers the release workflow: it builds the frontend, Go binaries, and SDKs, publishes signed artifacts to public R2, and updates the version index only after all artifacts are verified. See [R2 releases and Homebrew](docs/R2-RELEASES.md) and [release.yml](.github/workflows/release.yml).
- The panel's update page checks R2. After upgrading the panel, update agents in batches and verify any enabled optional components. Downloads need no GitHub token; GitHub App and private-registry credentials are not used for upgrades.
- Rerunning the installer preserves data and settings. Persist custom arguments in `BERTH_*_EXTRA_ARGS` in `/etc/berth/panel.env` or `agent.env`, rather than editing only the generated base-argument lines.
- Prepare verified backups before upgrading. Control-plane SQLite, the master key, the CA, and application data volumes are distinct backup targets. A control-plane backup is not a database or application-volume backup. See [Recovery](docs/RECOVERY.md) and [Planned migration](docs/HANDOFF.md).

## Documentation

| Document | Purpose |
|---|---|
| [Deployment guide](docs/DEPLOYMENT.md) / [中文部署指南](docs/DEPLOYMENT.zh-CN.md) | Operations manual for people and AI: domains, DNS, certificates, nodes, verification, and troubleshooting |
| [PROJECT-HTTPS](docs/PROJECT-HTTPS.md) | Platform / organization DNS providers, sharing, wildcards, and automatic renewal |
| [DNS-PROVIDERS-AND-DB-TLS](docs/DNS-PROVIDERS-AND-DB-TLS.md) | Platform certificates and DNS for external database access |
| [ARCHITECTURE](docs/ARCHITECTURE.md), [API](docs/API.md) | Current architecture and API contracts |
| [WORKERS](docs/WORKERS.md), [STATIC-SITES](docs/STATIC-SITES.md), [PLATFORM-SERVICES](docs/PLATFORM-SERVICES.md) | Workers, zero-container static sites & MCP artifact publishing, and project platform capabilities |
| [WAF](docs/WAF.md), [OTEL](docs/OTEL.md), [ACTIONS_BUILDS](docs/ACTIONS_BUILDS.md) | Optional WAF, Service OpenTelemetry (`berth-otel`), and GitHub Actions builds |
| [RECOVERY](docs/RECOVERY.md), [HANDOFF](docs/HANDOFF.md) | Backups, recovery, lost database nodes, and control-plane migration |
| [UNINSTALL](docs/UNINSTALL.md) / [中文](docs/UNINSTALL.zh-CN.md) | Removing nodes and the control node, keep-data vs purge, verification |
| [Performance & QPS benchmark](docs/BENCHMARK.md) / [中文](docs/BENCHMARK.zh-CN.md) | Real-host 2 vCPU / 4 GB QPS numbers across HTTP, Postgres, Redis, built-in KV, Edge Cache, WAF, and OTel |
| [Real-host test report](docs/REAL-HOST-TEST-2026-11.md) / [中文](docs/REAL-HOST-TEST-2026-11.zh-CN.md) | Multi-node Docker + Podman tests on real hosts behind v0.2.0 and v0.2.1: results, defects found, known limits |
| [AGENTS](AGENTS.md), [CONTRIBUTING](CONTRIBUTING.md) | Repository engineering rules and contributor guide |
| [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES.md) | Upstream dependency notices, bundled fonts (SIL OFL 1.1), and runtime image licenses |

## Repository layout

```text
cmd/berth-panel, cmd/berth-agent, cmd/berth-builder  Control-plane, node agent, and on-demand builder entry points
cmd/berth-waf, cmd/berth-moe, cmd/berth-otel  Optional WAF, JavaScript, and OTel plugins
cli/                             Standalone CLI
internal/core                    Shared types
internal/panel                   API, storage, deployment, routing, certificates, scheduling, capabilities
internal/agent                   Containers, builds, networking, logs, runtime
proto/agent/v1                   Panel-to-agent gRPC contract
web/                             Management UI
sdk/                             Application SDKs
scripts/                         Installation and release tooling
docs/                            Architecture, deployment, and operations documentation
```

## Operational boundaries

- Multiple ingress DNS records do not provide health checks. DNS or an external load balancer must remove failed ingress IPs. There is one writable control plane; alternate panel addresses do not replicate SQLite.
- Removing a node does not recover stateful data. Draining, retirement migration, and removal have different effects; check data migration and recovery plans first.
- If gVisor is unavailable, the runtime falls back to runc and the node page indicates this. gVisor does not imply hardware-level isolation for the entire host.
- Under `--buildkit-mode=auto`, if rootless BuildKit cannot start (for example on Ubuntu 24.04 with `apparmor_restrict_unprivileged_userns=1`), the agent logs a warning and falls back to standard BuildKit with elevated build capabilities; pass `--buildkit-mode=rootless` on multi-tenant hosts to fail closed.
- Multi-node VaultS3 Raft object-storage clusters are experimental (upstream VaultS3 5.0.16 marks clustering beta, and VaultS3 itself is AGPL-3.0); see [docs/PLATFORM-SERVICES.md](docs/PLATFORM-SERVICES.md).
- PostgreSQL for control-plane state (`--database-url`) is an optional single-panel backend and does not provide built-in panel self-update or control-plane DR backups; see [docs/POSTGRES.md](docs/POSTGRES.md).
- Preview reclamation is not a backup. Database backups are usable only after the destination, schedule, and an actual restore have been verified.
- Complete production acceptance requires the target servers, real DNS/ACME, a real GitHub App, and cross-node networking. Unit tests and a mock panel do not replace deployment verification.

## Security

Please report security vulnerabilities privately as described in [SECURITY.md](SECURITY.md) rather than opening a public issue.

## License

Berth is licensed under the [Apache License 2.0](LICENSE) (see [NOTICE](NOTICE) and [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md)). Client SDKs under `sdk/` are licensed under the MIT License (see each SDK's `LICENSE` file).

# Proposals

Design proposals for capabilities that are not yet fully implemented live here until their
final contracts are merged into `docs/ARCHITECTURE.md` and `docs/API.md`.

| Proposal | Summary | Status |
|---|---|---|
| [Regional platform services and databases](regional-platform-services.md) | Region-local KV/Queues/Object Storage cells and nearest read-replica selection | Partially implemented (Valkey regional cells shipped; remaining phases open) |
| [Unified cloud compute lifecycle & GitHub Actions runners](cloud-compute-and-gh-runners.md) | Pluggable multi-cloud VM provisioning/reaping (GCP, Vultr, AWS, Hetzner, OCI) with cost-first GitHub Actions runners | Implemented (full M1–M4, Web UI, CLI/MCP & production hardening shipped) |
| [3-year tiered telemetry storage & backup integration](tiered-telemetry-storage.md) | Hot/warm/cold storage separated from `berth.db` (up to 3-year daily SQLite shards + Parquet cold archive) with `.bdr` DR & `panelmove` integration | Implemented |
| [Official GitHub deploy Action](github-deploy-action.md) | GitHub runs CI, Berth is the CD step: static, image-by-digest and source deployments, with GitHub OIDC instead of a stored token | In progress (action and panel contract built, not released) |
| [Managed Headscale](managed-headscale.md) | Version, memory, certificate and API key visibility; adopting existing containers; confirmed upgrades with backup and rollback; enabling the mesh from a single server | Built (phases 0–3), released in v0.5.24 |
| [Egress policy](egress-policy.md) | What containers, Workers, sandboxes and builds can reach today, and a per-project policy for private networks that records first | Evaluated, not built |
| [Security events from applications](waf-app-security-events.md) | Signed, project-bound reports (sign-in failures, captcha abuse, invitation limits) as a signal for attack detection | Built, except passing bans to a Cloudflare IP list |

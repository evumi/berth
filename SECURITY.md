# Security Policy

## Supported Versions

Security fixes are released on the latest minor release line of Berth. Older release lines do not receive backports.

| Version | Supported |
| --- | --- |
| Latest `v0.3.x` | Yes |
| `< v0.3.0` | No |

## Reporting a Vulnerability

**Please do not report security vulnerabilities through public GitHub issues, discussions, or pull requests.**

Report vulnerabilities privately using [GitHub Private Vulnerability Reporting](https://github.com/evumi/berth/security/advisories/new) on this repository.

Please include as much of the following as possible:

- Affected component (`berth-panel`, `berth-agent`, `berth-builder`, `berth-waf`, `berth-moe`, `berth-otel`, `cli`, `web`, or an SDK) and exact version / commit SHA
- Clear reproduction steps or a minimal proof of concept
- Impact assessment (e.g., cross-org tenant isolation bypass, privilege escalation, container/sandbox escape, secret disclosure, SSRF, DoS)
- Any suggested mitigation or patch

### Response Expectations

- **Initial acknowledgment**: within 3 business days
- **Triage & severity assessment**: within 7 business days
- **Fix & coordinated disclosure**: critical and high-severity issues are prioritized for a patch release; reporters are credited in the advisory unless they prefer anonymity

## Security Architecture & Operational Boundaries

Berth enforces several security invariants at the code and protocol layer:

- **No host shell construction**: container engines, BuildKit, Git, and host networking tools are invoked via typed APIs or argv-only calls.
- **Strict organization scoping**: tenant queries go through `OrgStore` (`org_id = ?`), returning `404` for cross-organization IDs.
- **Secret protection**: variables are encrypted at rest with per-org keys and hidden from bulk reads; explicit single-variable reveals require auth, CSRF, rate limits, `Cache-Control: no-store`, and audit logging; build secrets use BuildKit secret mounts; agent logs redact secret values.
- **Workload isolation**: user containers never receive container engine sockets, host bind mounts, or `--privileged`, and use gVisor (`runsc`) when available on the node.
- **mTLS & signed releases**: `berth-agent` authenticates to `berth-panel` over mTLS; release checksums (`SHA256SUMS`) are verified via minisign.

Operators should note the following deployment boundaries:

- **Domain separation**: host the panel (`--domain`) and tenant application base domain (`--base-domain`) on separate registrable domains (eTLD+1) when serving untrusted tenants.
- **Container runtime**: if gVisor (`runsc`) is unavailable on a node, standard services fall back to `runc`/`crun` and the panel surfaces a node warning; gVisor itself does not provide hardware VM isolation.
- **Fork pull requests**: fork PRs never auto-deploy and preview environments do not inherit production variables unless explicitly copied.

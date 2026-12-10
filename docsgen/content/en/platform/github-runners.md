---
nav: GitHub Actions runners
summary: Cost-first self-hosted GitHub Actions runners on Berth using free static gVisor sandboxes, dedicated CI hosts, hourly warm VM reuse, elastic cloud VMs, and a persistent Actions Cache Proxy
---
# GitHub Actions self-hosted runners

Berth turns your existing static servers and elastic cloud pools into a **cost-first GitHub Actions runner platform**. When GitHub dispatches a `workflow_job` webhook, Berth matches it against your organization's Runner Profiles, mints a single-use GitHub JIT runner configuration, and routes the job to the lowest-cost tier that satisfies its isolation and Docker requirements.

## Cost-first scheduling tiers {#tiers}

Berth always attempts free owned capacity before provisioning any paid cloud VM:

```diagram:runner-tiers-flow
GitHub workflow_job Webhook -> Policy Check (block public/fork PRs) -> Mint Single-Use JIT Config
  1. Tier 0a ($0)       : static_free / sandbox       — shared static nodes, gVisor (runsc), non-root, no docker.sock
  2. Tier 0b ($0)       : static_free / dedicated_ci  — dedicated static host (worker=false, ingress=false), full Docker
  3. Tier 1 ($0 delta)  : hourly_reuse / vm           — warm standalone_runner VM within paid hour, wiped between jobs
  4. Tier 2 (on-demand) : elastic_vm / elastic_node   — fresh Spot/On-Demand cloud VM, auto-reclaimed after idle or job
```

| Tier & mode | Marginal cost | Isolation and best-fit workloads |
|---|---|---|
| **Tier 0a** · `static_free` (`sandbox`) | **$0** | Ephemeral gVisor (`runsc`) container on shared static nodes (non-root, `CapDrop: ALL`, zero `docker.sock`). Ideal for Go, Node, Python, Rust, Java, lint, and unit tests. |
| **Tier 0b** · `static_free` (`dedicated_ci`) | **$0** | Dedicated free static host (`worker=false`, `ingress=false`), physically isolated from production apps. Runs full Docker, Compose, and Testcontainers. |
| **Tier 1** · `hourly_reuse` (`vm`) | **$0 within paid hour** | Warm `standalone_runner` VM on hourly clouds (Vultr / Hetzner) with `same_org_hourly`; private non-fork repos only, `_work` and Docker state wiped between jobs. |
| **Tier 2** · `elastic_vm` / `elastic_node` | Pay-per-second or per-hour | Fresh Spot or On-Demand cloud VM (`ephemeral_vm`), destroyed automatically on idle or completion. Handles burst overflow, Docker builds, and `amd64` / `arm64` CI. |

## Prerequisites and GitHub App setup {#github-app}

1. **Public HTTPS panel domain**: Configure your panel's public domain under **Settings → Platform → Access domain** so GitHub can deliver `workflow_job` webhooks and runners can reach the bootstrap and cache proxy endpoints.
2. **GitHub App permissions & events**:
   - **Creating a new GitHub App (one-click)**: Under **Settings → Git**, enable the optional **"Also enable GitHub Actions Self-Hosted Runners"** toggle before clicking create. Berth automatically adds `Repository administration: Read & write` and the `workflow_job` webhook event to the App manifest.
   - **Updating an existing GitHub App**: In your GitHub App settings, grant **Repository administration (Read & write)** (required by GitHub's `generate-jitconfig` API) and **Actions (Read)**, then subscribe to the **`workflow_job`** webhook event.
3. **Connect the repository**: Install the GitHub App on your account or organization and connect it to the target Berth organization under **Settings → Git**.

## Preparing static nodes and cloud pools {#capacity}

### Free static gVisor runner nodes (Tier 0a)

Any online Docker node with gVisor (`runsc`) can run fast `$0` pure-language CI jobs alongside normal workloads with zero host Docker exposure:

1. Open **Nodes** (`/o/<org>/nodes`), open the node's action menu, and select **Configure Runner & Cost Tier**.
2. Enable **Allow GitHub Actions Runners** and keep **Cost Tier = 0** (or run `berth node update --node <node-id> --runner true --cost-tier 0`).

### Dedicated CI static hosts (Tier 0b, optional)

To run full Docker / Compose / Testcontainers on a spare free machine (such as an Oracle Always-Free ARM instance or idle VPS) without spinning up paid cloud VMs:

1. Start `berth-agent` on that host with `--allow-dedicated-ci-runner` (optionally `--dedicated-ci-runtime=sysbox-runc` if Sysbox is installed).
2. In **Nodes → Configure Runner & Cost Tier**, enable **Mark as Dedicated CI Node** (Berth automatically sets `worker=false` and refuses ingress nodes so production traffic and workloads stay physically isolated).

### Fallback elastic cloud pools (Tier 1 & Tier 2, optional)

Configure cloud providers and `standalone_runner` (for full Docker VMs) or `berth_node` (for elastic gVisor burst) pools under **Settings → Cloud Compute** (`/o/<org>/settings/cloud`). See [Cloud Compute & elastic machines](/docs/platform/cloud-compute).

## Runner Profiles and workflow usage {#profiles}

Organization owners create Runner Profiles under **Settings → Git → GitHub Actions Self-Hosted Runners** (`/o/<org>/settings/git`):

```diagram:runner-console-preview
Settings -> Git -> GitHub Actions Self-Hosted Runners
- Runner Profiles: default-ci (sandbox, self-hosted/berth), docker-ci (vm, Docker, pool fallback)
- Recent Runner Jobs: Free Static ($0) 21s · Hourly Warm Reuse ($0 delta) 12s · Elastic Cloud VM 16s
- Nodes: Runner + Tier 0 Free First (gVisor) and Dedicated CI static host configuration
```

- **`match_labels`**: Every label listed here must appear in a job's `runs-on` array to match (for example `["self-hosted", "berth"]` or `["self-hosted", "berth", "docker"]`).
- **`execution_mode`**:
  - `auto` (recommended): uses free gVisor sandboxes when `require_docker` is false, and routes to Dedicated CI static hosts or isolated cloud VMs when `require_docker` is true.
  - `sandbox`: forces gVisor ephemeral containers on shared/elastic Berth nodes (no Docker daemon).
  - `dedicated_ci`: forces static `dedicated_ci` hosts only.
  - `vm`: forces isolated `standalone_runner` cloud VMs (native Docker / Compose / Testcontainers).
- **`pool_ids`**: Ordered list of fallback cloud pools (Berth always evaluates candidates by lowest `cost_tier` first).
- **Resource & policy controls**: Configure `arch` (`amd64` / `arm64` / any), `cpu_milli`, `memory_mb`, `timeout_minutes`, `cache_enabled`, `allow_public_repos`, and `allow_fork_prs`.

Reference your profile labels directly in `.github/workflows/ci.yml`:

```yaml
name: CI
on: [push, pull_request]

jobs:
  unit-tests:
    # Matches a pure-language profile (Tier 0a gVisor sandbox at $0)
    runs-on: [self-hosted, berth]
    steps:
      - uses: actions/checkout@v4
      - uses: actions/cache@v4
        with:
          path: ~/.cache/go-build
          key: go-${{ runner.os }}-${{ hashFiles('**/go.sum') }}
      - run: go test ./...

  integration-docker:
    # Matches a require_docker=true profile (Tier 0b dedicated_ci -> Tier 1 hourly_reuse -> Tier 2 elastic_vm)
    runs-on: [self-hosted, berth, docker]
    steps:
      - uses: actions/checkout@v4
      - run: docker compose up --abort-on-container-exit
```

## Persistent Actions Cache Proxy {#cache-proxy}

When `cache_enabled: true` is set on a Runner Profile, Berth injects a short-lived HMAC-signed `ACTIONS_CACHE_URL` and `ACTIONS_RUNTIME_TOKEN` into every dispatched job pointing at the panel's built-in cache proxy (`/api/v1/runner-cache/...`):

- **Strict tenant & repo isolation**: Cache blobs are partitioned by `(org_id, repo_id)` and cannot be read across organizations or repositories.
- **Read-only PR/public tokens**: Pull request and public-repository jobs receive read-only cache tokens to prevent cache poisoning.
- **Restart-safe bounded storage**: Cache entries persist across panel restarts via an atomic on-disk `index.json`, bounded by a 7-day TTL and a 10 GiB LRU disk budget.

## Security boundaries {#security}

- **Shared-node isolation**: On shared static or elastic Berth nodes, GitHub Actions jobs run strictly inside gVisor (`runsc`) with `CapDrop: ALL`, `Privileged: false`, non-root `uid=1001`, and zero host bind mounts or container engine sockets.
- **Public repos & fork PRs blocked by default**: Every profile defaults to `allow_public_repos: false` and `allow_fork_prs: false`. Even when `allow_public_repos` is enabled, fork pull requests remain fail-closed unless `allow_fork_prs` is explicitly turned on.
- **Single-use JIT registration**: Every job receives a freshly minted, one-shot GitHub JIT configuration (`--jitconfig`) scoped to that single run.
- **Strict `same_org_hourly` hygiene**: Hourly warm reuse only accepts jobs from the bound organization's private non-fork repositories, wipes the runner workspace and all Docker containers/volumes after every job, and destroys the VM 5 minutes before the next paid hourly boundary.

## CLI reference {#cli}

Inspect and manage runner profiles, node compute roles, and live jobs from the CLI:

```bash
# Enable a static node for free gVisor GitHub Actions jobs
berth node update --node nod_example --runner true --cost-tier 0

# Create pure-language and Docker-enabled runner profiles
berth runner profile-create \
  --org org_example \
  --name default-ci \
  --match-labels self-hosted,berth \
  --execution-mode auto \
  --cpu-milli 2000 \
  --memory-mb 4096

berth runner profile-create \
  --org org_example \
  --name docker-ci \
  --match-labels self-hosted,berth,docker \
  --execution-mode vm \
  --require-docker true \
  --pool-ids mpl_example

# List live & historical runner jobs or cancel a stuck job
berth runner job-list --org org_example --status running
berth runner job-cancel --org org_example --job rjb_example
```

See the full command pages for [runner profile-create](/docs/commands/runner-profile-create), [runner profile-list](/docs/commands/runner-profile-list), [runner profile-update](/docs/commands/runner-profile-update), [runner job-list](/docs/commands/runner-job-list), [runner job-cancel](/docs/commands/runner-job-cancel), and [node update](/docs/commands/node-update).

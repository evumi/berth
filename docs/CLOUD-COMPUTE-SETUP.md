# Cloud Compute & Cost-First GitHub Actions Runners Setup Guide

Berth combines a **unified multi-cloud VM lifecycle engine** (`cloud_providers`, `machine_pools`, `machines`) with a **cost-first GitHub Actions Runner platform**. Free/owned static machines are always exhausted before any paid cloud VM is provisioned.

## 1. Cost-First Scheduling Tiers

| Tier | Target | Cost | Isolation | Best For |
|---|---|---|---|---|
| **Tier 0a** (`static_free` / `sandbox`) | Idle static Berth nodes (`runner=true`, `cost_tier=0`) | **$0** | gVisor (`runsc`) + egress rules, no `docker.sock` | Go, Node, Python, Rust, Java, Ruby, PHP, lint/unit tests |
| **Tier 0b** (`static_free` / `dedicated_ci`) | Dedicated free static CI hosts (`dedicated_ci=true`, `worker=false`, `ingress=false`) | **$0** | Dedicated host isolated from production workloads | Full Docker / Compose / Testcontainers on owned free machines |
| **Tier 1** (`hourly_reuse`) | Warm `standalone_runner` VM on hourly-billed clouds (Vultr / Hetzner) with `reuse_policy=same_org_hourly` | **$0 marginal** within the paid hour | Single-org private non-fork repos only (a VM created for a fork, PR or public-repo job is single-use); `_work` + Docker containers/volumes wiped between jobs; destroyed 5 min before next hour | Fast consecutive CI jobs on Vultr / Hetzner without wasting hourly minimum billing |
| **Tier 2** (`elastic_vm` / `elastic_node`) | Fresh Spot / On-Demand cloud VM (GCP / AWS / OCI / Vultr / Hetzner) | Pay-per-second or pay-per-hour | Full VM isolation (`ephemeral_vm`), never joins production mesh (`standalone_runner`) | Burst overflow, Docker builds, ARM64/x86_64 builds, untrusted or isolated CI |

## 2. Built-in Cloud Providers

Add providers in **Settings → Cloud Compute → Cloud Providers** (`/o/<org>/settings/cloud`). Credentials are sealed with the panel key box (`secrets.Box`) and only the last 4 characters are returned afterwards. When creating or editing a Machine Pool, click **Fetch Cloud Catalog** to pull live regions and VM plans directly from the provider API (auto-filling architecture and estimated hourly cost while still allowing custom entries).

### Google Cloud (GCE) — `kind: "gcp"` (Per-second billing, Spot supported)
- **Credentials JSON**: Standard GCP Service Account key JSON (`type`, `project_id`, `client_email`, `private_key`). Grant `roles/compute.instanceAdmin.v1` and `roles/iam.serviceAccountUser` on the target project.
- **Config JSON**:
  ```json
  {
    "project_id": "my-gcp-project",
    "default_zone": "us-central1-a",
    "network": "global/networks/default",
    "subnetwork": "",
    "disk_size_gb": 50,
    "service_account": ""
  }
  ```
- **Example Pool**: `region: "us-central1"`, `instance_type: "e2-standard-4"`, `spot: true`, `billing_unit: "second"`, `reuse_policy: "ephemeral_vm"`.

### Vultr — `kind: "vultr"` (Per-hour billing, Snapshot & `same_org_hourly` supported)
- **Credentials JSON**:
  ```json
  { "api_key": "YOUR_VULTR_API_KEY" }
  ```
- **Config JSON**:
  ```json
  { "sshkey_id": [], "firewall_group_id": "", "enable_ipv6": false, "backups": "disabled" }
  ```
- **Example Pool**: `region: "ewr"`, `instance_type: "vc2-2c-4gb"`, `image_ref: "snapshot:<vultr-snapshot-uuid>"` (or `os:2284`), `billing_unit: "hour"`, `reuse_policy: "same_org_hourly"`.

### AWS EC2 — `kind: "aws"` (Per-second billing, Spot supported)
- **Credentials JSON**:
  ```json
  { "access_key_id": "AKIA...", "secret_access_key": "..." }
  ```
- **Config JSON**:
  ```json
  {
    "region": "us-east-1",
    "default_ami": "ami-xxxxxxxx",
    "subnet_id": "subnet-xxxxxxxx",
    "security_group_ids": ["sg-xxxxxxxx"],
    "key_name": ""
  }
  ```
- **Example Pool**: `region: "us-east-1"`, `instance_type: "c7g.large"`, `arch: "arm64"`, `image_ref: "ami-xxxxxxxx"`, `spot: true`, `billing_unit: "second"`.

### Hetzner Cloud — `kind: "hetzner"` (Per-hour billing, ARM64 `cax*` supported)
- **Credentials JSON**:
  ```json
  { "api_token": "YOUR_HETZNER_CLOUD_API_TOKEN" }
  ```
- **Config JSON**:
  ```json
  { "ssh_keys": [], "firewalls": [], "networks": [], "default_image": "ubuntu-24.04" }
  ```
- **Example Pool**: `region: "fsn1"`, `instance_type: "cax21"`, `arch: "arm64"`, `image_ref: "ubuntu-24.04"`, `billing_unit: "hour"`, `reuse_policy: "same_org_hourly"`.

### Oracle Cloud (OCI) — `kind: "oci"` (Per-second billing, Always-Free Ampere ARM `VM.Standard.A1.Flex` supported)
- **Credentials JSON**:
  ```json
  {
    "tenancy_ocid": "ocid1.tenancy.oc1...",
    "user_ocid": "ocid1.user.oc1...",
    "fingerprint": "aa:bb:cc:...",
    "private_key": "-----BEGIN PRIVATE KEY-----\n..."
  }
  ```
- **Config JSON**:
  ```json
  {
    "region": "us-ashburn-1",
    "compartment_ocid": "ocid1.compartment.oc1...",
    "subnet_ocid": "ocid1.subnet.oc1...",
    "availability_domain": "xxxx:US-ASHBURN-AD-1",
    "default_image_ocid": "ocid1.image.oc1..."
  }
  ```
- **Example Pool**: `region: "us-ashburn-1"`, `instance_type: "VM.Standard.A1.Flex"`, `arch: "arm64"`, `image_ref: "ocid1.image.oc1..."`, `provider_config_json: '{"ocpus":4,"memory_gb":24}'`, `billing_unit: "second"`.

## 3. Building Golden Images (~20–30s Boot Time)

Booting a fresh Ubuntu cloud image and installing Docker + Runner from scratch takes ~90–150s. Capture a Golden Image once per cloud/arch and set its ID in `pool.image_ref`:

- **For Berth elastic nodes (`bootstrap_mode: "berth_node"`)** — builders, stateless workers, gVisor runners, sandboxes:
  ```bash
  sudo bash scripts/golden-image/prepare-berth-node.sh
  ```
- **For standalone GitHub Runner VMs (`bootstrap_mode: "standalone_runner"`)** — full native Docker / Compose / Testcontainers without joining the production mesh:
  ```bash
  sudo bash scripts/golden-image/prepare-standalone-runner.sh
  ```

After the script finishes, power off the template VM and create a GCE Image, Vultr Snapshot, AWS AMI, Hetzner Snapshot, or OCI Custom Image.

## 4. Configuring Free Static `dedicated_ci` Hosts

If you have an idle free machine (e.g., GCP Free Tier, Oracle Always-Free ARM, or spare Vultr VPS) that you want to dedicate to full-Docker CI without paying for elastic VMs:

1. Start `berth-agent` on that machine with `--allow-dedicated-ci-runner` (optionally `--dedicated-ci-runtime=sysbox-runc` if Sysbox is installed).
2. In **Nodes** (`/o/<org>/nodes`), open **Actions → Configure Runner & Cost Tier**, enable **Mark as Dedicated CI Node** (this automatically sets `worker=false` so production workloads are never co-located), and keep **Cost Tier = 0**.

## 5. GitHub App Setup & Workflow Example

1. Ensure your panel has a **public HTTPS domain** (**Platform Settings → Access domain**).
2. Configure your GitHub App permissions:
   - **New GitHub App (one-click)**: In **Organization Settings → Git**, enable the optional **"Also enable GitHub Actions Self-Hosted Runners"** switch (`enable_runners: true`) before creating the app—Berth automatically adds `Repository administration: Read & write` and the `workflow_job` event to the manifest.
   - **Existing GitHub App**: In GitHub App settings, subscribe to the **`workflow_job`** webhook event and grant **`Repository administration: Read & write`** (required for `generate-jitconfig`) and **`Actions: Read`**.
3. In **Organization Settings → Git → GitHub Runners** (`/o/<org>/settings/git?section=runners`), create a **Runner Profile**:
   - **Pure-language fast CI**: `match_labels: ["self-hosted", "berth"]`, `execution_mode: "auto"`, `require_docker: false`.
   - **Full Docker / Compose CI**: `match_labels: ["self-hosted", "berth", "docker"]`, `execution_mode: "auto"`, `require_docker: true`, select your `standalone_runner` fallback pools.
4. Reference the profile labels in `.github/workflows/ci.yml`:
   ```yaml
   name: CI
   on: [push, pull_request]

   jobs:
     test:
       runs-on: [self-hosted, berth]
       steps:
         - uses: actions/checkout@v4
         - run: go test ./...

     integration-docker:
       runs-on: [self-hosted, berth, docker]
       steps:
         - uses: actions/checkout@v4
         - run: docker compose up --abort-on-container-exit
   ```

## 6. Elastic Builders, Stateless Workers, Warm Pools & Caching

- **Auto-scaling builders & stateless workers**: When a build has no online builder—or a stateless, unpinned service deployment has no available worker—Berth automatically provisions a `berth_node` VM from the lowest `cost_tier` eligible pool. Stateful services (volumes, databases, DuckDB) and persistent sandboxes never trigger or land on ephemeral cloud nodes. A machine that holds a service's data all the same (placed there by an earlier release) is kept past its idle time and lifetime, with the reason in its `last_error`, until that service is moved or deleted.
- **Warm pools (`min_instances`) & live-container protection**: Setting `min_instances > 0` on an enabled pool tells the background reconciler to keep that many warm instances running (suppressed automatically when the Kill Switch is paused). Elastic worker nodes serving live application containers (`AllLiveInstances`) are never reclaimed as idle; when `max_lifetime_seconds` is reached, Berth gracefully drains them first.
- **BuildKit remote registry cache (not in effect yet)**: For builds on `ephemeral` cloud builders with a configured Panel Registry the panel names a remote layer cache scoped strictly to `(org_id, service_id, env_id, arch)`. Node agents push images through the Docker daemon, which is what trusts the registry's CA, so BuildKit itself has no registry to read or write it: a new elastic builder starts without cached layers.
- **Persistent Actions Cache Proxy**: Enabled per Runner Profile (`cache_enabled: true`). Blobs are partitioned by `(org_id, repo_id)` with HMAC-signed short-lived tokens (PR/public tokens are read-only), persisted across panel restarts via atomic `index.json`, and bounded by a 7-day TTL, a 10 GiB LRU disk cap and 1000 committed entries per organization (its least recently used go first). Unfinished uploads count against the cap and are limited to half of it (a quarter per organization, never below one 512 MiB artifact) and 32 open reservations per organization.

## 7. CLI & MCP Operations

All cloud compute and runner endpoints are available via the `berth` CLI (and MCP for non-credential operations):

```bash
# Add a cloud provider reading credentials from file (never stored in shell history)
berth cloud provider-create --name gcp-spot --kind gcp --credentials-file ./sa.json
berth cloud provider-validate --provider cpr_xxx

# Create a machine pool, inspect machines, or toggle the emergency kill switch
berth cloud pool-list
berth cloud machine-provision --pool-id mpl_xxx
berth cloud machine-list
berth cloud kill-switch-set --paused true --reason "maintenance"

# Configure static node runner roles and cost tier
berth node update --node nod_xxx --runner true --cost-tier 0

# Manage org GitHub Actions runner profiles and jobs
berth runner profile-create --name docker-ci --match-labels self-hosted,berth,docker --require-docker true
berth runner job-list --status running
berth runner job-cancel --job rjb_xxx
```

## 8. Security & Cost Guardrails

- **Zero-secret cloud-init**: `user_data` never embeds join tokens, cloud keys, or GitHub JIT configs—only a 3-minute single-use `bootstrap_token` redeemed over HTTPS (`Cache-Control: no-store`).
- **Hard Rule 6 on shared nodes**: Shared static/elastic Berth nodes run GitHub jobs strictly inside gVisor (`runsc`) with `CapDrop: ALL`, `Privileged: false`, and zero `docker.sock` or host mounts.
- **Hard Rule 7 on public repos & fork PRs**: Public repos and fork PRs are rejected by default; enabling `allow_public_repos` still fail-closed blocks fork PRs unless `allow_fork_prs` is explicitly enabled.
- **A job may not run on the runner made for it**: GitHub gives a queued job to any online runner of the repository with matching labels. Berth moves each job to the runner GitHub reports, stops the runner a rejected job took, destroys a VM after an untrusted job ran on it and lets that job only read the cache, and holds a job unplaced until GitHub says whether it comes from a fork.
- **Emergency Kill Switch & Operational Alerts**: Toggle **Global Cloud Compute Kill Switch** in **Settings → Cloud Compute → Kill Switch** (`/o/<org>/settings/cloud?section=killSwitch`, or `berth cloud kill-switch-set --paused true --terminate-all true`) to halt provisioning immediately. Consecutive provisioning failures (3x), orphaned cloud VM cleanups, and emergency terminations automatically alert the platform admin organization's notification channels.

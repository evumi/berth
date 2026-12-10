---
nav: Cloud Compute & elastic machines
summary: Unified multi-cloud VM lifecycle across GCP, Vultr, AWS, Hetzner, and OCI with cost-first scheduling, golden images, warm pools, and a global kill switch
---
# Cloud Compute & elastic machines

Berth includes a unified multi-cloud VM lifecycle engine (`cloud_providers`, `machine_pools`, `machines`, and `machine_leases`) that provisions and reclaims cloud VMs on demand for builds, stateless services, sandboxes, and [GitHub Actions self-hosted runners](/docs/platform/github-runners). Free owned static nodes (`cost_tier: 0`) are always scheduled first; Berth bursts to cloud VMs only when static capacity is full or an isolated VM is required.

## Console layout {#console}

Platform administrators manage Cloud Compute from **Settings → Cloud Compute** (`/o/<org>/settings/cloud`), organized into four dedicated tabs:

```diagram:cloud-compute-console
Settings -> Cloud Compute (/o/<org>/settings/cloud)
[ Cloud Providers | Machine Pools | Elastic Machines | Kill Switch ]
- Cloud Providers: GCP / Vultr / AWS / Hetzner / OCI sealed credentials (last4) + rate limits
- Machine Pools: berth_node or standalone_runner, Spot, billing_unit, reuse_policy
- Elastic Machines: live provisioning, warm reuse counts, Drain / Destroy actions
- Kill Switch: pause all cloud provisioning or pause & terminate all active VMs
```

- **Cloud Providers** (`?section=providers`): Store sealed cloud credentials (`secrets.Box`, showing only the last 4 characters after save), validate API connectivity, and configure per-provider concurrency (`max_instances`) and hourly creation (`max_creates_per_hour`) guardrails.
- **Machine Pools** (`?section=pools`): Define reusable VM templates shared across builders, stateless workers, sandboxes, and GitHub Actions runners. Click **Fetch Cloud Catalog** inside the pool editor to pull live regions and VM plans directly from the provider API.
- **Elastic Machines** (`?section=machines`): Monitor live VM provisioning, bootstrap progress, active leases, hourly warm reuse counts, and scheduled reclamation, or manually drain and destroy individual VMs.
- **Kill Switch** (`?section=killSwitch`): Immediately pause all new cloud VM provisioning across every pool, or pause and terminate every active elastic VM in one action. When active, a red banner remains visible across all other Cloud Compute tabs.

## Supported cloud providers {#providers}

Every provider implements the same `cloudprov.Provider` interface (`Validate`, `Create`, `Get`, `Delete`, `ListManaged`, `ListRegions`, `ListInstanceTypes`) and tags created instances with `berth-managed` and `berth-panel:<panel-id>` so orphaned VMs can always be reconciled and cleaned up safely.

:::tabs Provider configuration
### Google Cloud (GCE)

`kind: "gcp"` — per-second billing, Spot/Preemptible VMs supported. Grant `roles/compute.instanceAdmin.v1` and `roles/iam.serviceAccountUser` to the Service Account.

```json
// Credentials JSON (standard Service Account key file)
{
  "type": "service_account",
  "project_id": "my-gcp-project",
  "client_email": "berth-compute@my-gcp-project.iam.gserviceaccount.com",
  "private_key": "-----BEGIN PRIVATE KEY-----\n...\n-----END PRIVATE KEY-----\n"
}
```

```json
// Default config JSON
{
  "project_id": "my-gcp-project",
  "default_zone": "us-central1-a",
  "network": "global/networks/default",
  "subnetwork": "",
  "disk_size_gb": 50,
  "service_account": ""
}
```

Recommended pool defaults: `instance_type: "e2-standard-4"`, `spot: true`, `billing_unit: "second"`, `reuse_policy: "ephemeral_vm"`.

### Vultr

`kind: "vultr"` — per-hour billing, custom snapshots, private VPC attachment, and `same_org_hourly` warm reuse supported.

```json
// Credentials JSON
{
  "api_key": "YOUR_VULTR_API_KEY"
}
```

```json
// Default config JSON
{
  "sshkey_id": [],
  "firewall_group_id": "",
  "attach_vpc": [],
  "vpc_id": "",
  "enable_ipv6": false,
  "backups": "disabled"
}
```

When your Berth control plane accepts gRPC (`:7001`) over a Vultr private VPC, add the VPC UUID to `attach_vpc` (or `vpc_id`). Berth automatically brings up the private NIC from Vultr metadata and passes its private address as `--backend-ip`. Recommended pool defaults: `region: "nrt"` or `"ewr"`, `instance_type: "vc2-2c-4gb"`, `billing_unit: "hour"`, `reuse_policy: "same_org_hourly"` for standalone runners.

### AWS EC2

`kind: "aws"` — per-second billing, Spot instances and Graviton ARM64 (`c7g.*`) supported.

```json
// Credentials JSON
{
  "access_key_id": "AKIA...",
  "secret_access_key": "..."
}
```

```json
// Default config JSON
{
  "region": "us-east-1",
  "default_ami": "ami-xxxxxxxx",
  "subnet_id": "subnet-xxxxxxxx",
  "security_group_ids": ["sg-xxxxxxxx"],
  "key_name": ""
}
```

Recommended pool defaults: `instance_type: "c7g.large"`, `arch: "arm64"`, `spot: true`, `billing_unit: "second"`, `reuse_policy: "ephemeral_vm"`.

### Hetzner Cloud

`kind: "hetzner"` — per-hour billing, low-cost x86_64 and Ampere ARM64 (`cax*`) instances supported.

```json
// Credentials JSON
{
  "api_token": "YOUR_HETZNER_CLOUD_API_TOKEN"
}
```

```json
// Default config JSON
{
  "ssh_keys": [],
  "firewalls": [],
  "networks": [],
  "default_image": "ubuntu-24.04"
}
```

Recommended pool defaults: `region: "fsn1"`, `instance_type: "cax21"`, `arch: "arm64"`, `billing_unit: "hour"`, `reuse_policy: "same_org_hourly"`.

### Oracle Cloud (OCI)

`kind: "oci"` — per-second billing, Always-Free Ampere ARM64 (`VM.Standard.A1.Flex`) supported.

```json
// Credentials JSON
{
  "tenancy_ocid": "ocid1.tenancy.oc1...",
  "user_ocid": "ocid1.user.oc1...",
  "fingerprint": "aa:bb:cc:...",
  "private_key": "-----BEGIN PRIVATE KEY-----\n...\n-----END PRIVATE KEY-----\n"
}
```

```json
// Default config JSON
{
  "region": "us-ashburn-1",
  "compartment_ocid": "ocid1.compartment.oc1...",
  "subnet_ocid": "ocid1.subnet.oc1...",
  "availability_domain": "xxxx:US-ASHBURN-AD-1",
  "default_image_ocid": "ocid1.image.oc1..."
}
```

Override shape sizing per pool with `provider_config_json`, for example `{"ocpus": 4, "memory_gb": 24}`.
:::

## Bootstrap modes and billing-aware lifecycle {#lifecycle}

Each Machine Pool chooses one of two bootstrap modes depending on whether VMs should join the Berth cluster or stay strictly outside the production mesh:

```diagram:cloud-lifecycle-arch
berth-panel (Cloud Providers · Machine Pools · Reconciler · Zero-Secret HTTPS Bootstrap)
  ├── mTLS gRPC :7001 / Private VPC ──▶ berth_node (ephemeral: true, gVisor runsc, Builder / Worker / Runner / Sandbox)
  └── HTTPS bootstrap & poll only   ──▶ standalone_runner (no mesh, native Docker / Compose / Testcontainers, hourly reuse or ephemeral_vm)
```

| Bootstrap mode | Network boundary | Workloads and isolation |
|---|---|---|
| `berth_node` | Joins Berth mesh (`ephemeral: true`); never promoted to ingress | Builders, stateless workers, gVisor runners, and sandboxes under `runsc`; stateful volumes and databases are blocked |
| `standalone_runner` | Outside production mesh; HTTPS bootstrap and poll only | Dedicated GitHub Actions runners with native Docker, Compose, and Testcontainers inside an isolated VM |

Lifecycle reclamation adapts automatically to each cloud's billing unit:

- **Per-second billing (`billing_unit: "second"`, e.g. GCP / AWS / OCI)**: VMs are reclaimed once all leases finish and `idle_ttl_seconds` elapses (or immediately after each job for `ephemeral_vm` standalone runners).
- **Per-hour billing (`billing_unit: "hour"`, e.g. Vultr / Hetzner)**: For `standalone_runner` pools with `reuse_policy: "same_org_hourly"`, Berth binds the warm VM to one organization's private non-fork repositories, wipes `_work` and all Docker containers/volumes between jobs, and automatically destroys the VM 5 minutes before the next paid hourly boundary (or after `idle_ttl_seconds`).
- **Warm pools (`min_instances`) & live-container protection**: Setting `min_instances > 0` keeps that many warm VMs online (automatically suppressed when the Kill Switch is paused). Elastic `berth_node` workers hosting live stateless containers are never reaped as idle; when `max_lifetime_seconds` is reached, Berth gracefully drains them before termination.
- **Remote BuildKit cache**: Builds dispatched onto `ephemeral` cloud builders automatically enable BuildKit remote registry caching (`type=registry,mode=max,ignore-error=true`) scoped strictly to `(org_id, service_id, env_id, arch)` when the panel registry is configured.

## Golden images for fast startup {#golden-images}

Booting stock Ubuntu 24.04 installs Docker, gVisor (`runsc`), and runner binaries on first boot (~80–150 seconds). To bring cold boot times down to ~20–30 seconds, bake a golden image once per cloud and architecture and set its ID in `image_ref`:

```bash
# For berth_node pools (Docker + gVisor runsc + Berth prerequisites)
sudo bash scripts/golden-image/prepare-berth-node.sh

# For standalone_runner pools (Docker + preinstalled GitHub actions/runner)
sudo bash scripts/golden-image/prepare-standalone-runner.sh
```

Power off the template VM after the script finishes and capture a GCE Image, Vultr Snapshot (`snapshot:<uuid>`), AWS AMI (`ami-...`), Hetzner Snapshot, or OCI Custom Image.

## Security and cost guardrails {#guardrails}

- **Zero-secret cloud-init**: Instance `user_data` contains only a short-lived, single-use `bootstrap_token` redeemed over HTTPS (`Cache-Control: no-store`). Join tokens, cloud credentials, and GitHub JIT configs never appear in cloud provider metadata.
- **No stateful or ingress placement on ephemeral VMs**: Ephemeral nodes cannot be promoted to ingress (`HTTP 422`), and stateful services (volumes, managed databases, DuckDB) never scale or land on ephemeral cloud nodes.
- **Hard rate and instance limits**: Every cloud provider enforces `max_instances` and `max_creates_per_hour`, and every machine carries a hard `max_lifetime_seconds` and `boot_timeout_seconds` cap so wedged VMs are automatically reaped and audited against the cloud API.
- **Global Kill Switch & operational alerts**: Engage the Kill Switch in **Settings → Cloud Compute → Kill Switch** or via [cloud kill-switch-set](/docs/commands/cloud-kill-switch-set). Three consecutive provisioning failures, orphaned VM cleanups, and emergency terminations automatically notify the platform admin organization's configured alert channels.

## CLI reference {#cli}

Manage providers, pools, machines, and the kill switch from the terminal (all require `platform:admin`):

```bash
# Register and validate a cloud provider without putting secrets in shell history
berth cloud provider-create --name vultr-nrt --kind vultr --credentials-file ./vultr.json
berth cloud provider-validate --provider cpr_example

# Inspect live regions and plans reported by the cloud API
berth cloud provider-regions --provider cpr_example
berth cloud provider-instance-types --provider cpr_example --region nrt

# Create a pool, manually test-provision one VM, inspect, drain, or delete
berth cloud pool-list
berth cloud machine-provision --pool-id mpl_example
berth cloud machine-list
berth cloud machine-drain --machine mch_example
berth cloud machine-delete --machine mch_example

# Emergency kill switch (pause provisioning, optionally terminate all active VMs)
berth cloud kill-switch-set --paused true --reason "investigating spend"
berth cloud kill-switch-set --paused true --terminate-all true
```

See the full command pages for [cloud provider-create](/docs/commands/cloud-provider-create), [cloud provider-validate](/docs/commands/cloud-provider-validate), [cloud pool-create](/docs/commands/cloud-pool-create), [cloud machine-provision](/docs/commands/cloud-machine-provision), [cloud machine-delete](/docs/commands/cloud-machine-delete), and [cloud kill-switch-set](/docs/commands/cloud-kill-switch-set).

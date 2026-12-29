---
nav: Cloud compute
summary: When your own servers are full, rent a machine from a cloud provider automatically and delete it when it is done. How to connect a provider, control what you spend and start faster
---
# Cloud compute

When your own servers are too busy, Berth can start a machine at a cloud provider and delete it once it is no longer needed. While nothing runs there, it costs nothing.

It fits when you:

- build images now and then and do not want to keep a large machine around
- run [GitHub Actions](/docs/platform/github-runners), especially tests that need Docker
- need a few more copies during a sudden rise in traffic

It is not for databases or any service that has to keep its data. Those are never placed on temporary machines.

```diagram:sequence
title: When a machine starts and when it is deleted
actors: Job | Berth panel | Your servers | Cloud provider
Job -> Berth panel: Build an image
Berth panel -> Your servers: Any room?
Your servers --> Berth panel: All full
Berth panel -> Cloud provider: Start a machine
Cloud provider --> Berth panel: Ready
Berth panel -> Cloud provider: Run the job there
Berth panel -> Cloud provider: Delete it when idle
note: No cloud machine is started while your servers have room
```

Google Cloud, Vultr, AWS, Hetzner and Oracle Cloud are supported.

## Get started {#console}

A platform administrator does this under **Settings → Cloud Compute**.

### 1. Add a provider

Select **Add** under **Cloud Providers**, enter the credentials [in the format below](#providers), save, and check the connection.

Set two limits at the same time to avoid surprise costs:

- **Maximum instances**: how many machines may run at once, 10 if left empty
- **Maximum created per hour**: 30 if left empty

### 2. Create a machine pool

A pool describes what kind of machine to start. Create one under **Machine Pools**. These choices matter most:

| Option | What to choose |
|---|---|
| Bootstrap mode | **Berth Elastic Node** for building images and running services. **Standalone GitHub Runner VM** for GitHub Actions that need Docker |
| Region and type | Select **Fetch Cloud Catalog** and pick from the list |
| Spot | Cheaper, but the provider may take it back at any time. Fine for builds and tests |
| Max instances | How many this pool may run at once, 5 by default |

### 3. Try it

Select **Provision One**, wait under **Elastic Machines** until the state is "Ready", then select **Destroy**. This step costs a little money.

From now on machines start by themselves when needed.

## Control what you spend {#guardrails}

**If the bill looks wrong, stop it at once** with the **Kill Switch**.

- Pausing starts no new machines and lets the running ones finish.
- Pausing and terminating deletes them all. Your own servers are not affected.

```bash
berth cloud kill-switch-set --paused=true --reason "Checking the bill"
```

These protections are always on:

- A machine runs for 6 hours at most, which you can change. It then stops taking jobs and is deleted.
- A machine that is not ready after 10 minutes counts as failed and is deleted.
- Berth regularly compares its list with the provider's and removes machines nobody is using.
- After 3 failed starts in a row, platform administrators get a [notification](/docs/platform/notifications).

## When machines are deleted {#lifecycle}

| How the provider bills | When it is deleted |
|---|---|
| Per second (Google Cloud, AWS, Oracle Cloud) | After 5 idle minutes, which you can change |
| Per hour (Vultr, Hetzner) | The hour is already paid for, so it can be kept for the next job until 5 minutes before the next hour |

Only Standalone GitHub Runner VMs can be kept like this. Set the **reuse policy** to `same_org_hourly`. Only private repositories of the same organization can reuse a machine, and jobs from pull requests cannot. The work directory and all Docker containers are wiped after each job. By default a machine is deleted after use.

To avoid waiting for a start, set the pool's **minimum instances** to 1 and one machine is always kept. It is billed all the time, and only works with Berth Elastic Nodes.

## Start faster {#golden-images}

The first start installs software and takes about 80–150 seconds. With an image that already has it, this drops to 20–30 seconds:

1. Start an Ubuntu 24.04 machine at your provider and download the Berth repository to it.
2. Run the matching script below.
3. Shut it down and create an image or snapshot from it.
4. Enter the image's ID in the pool's **golden image** field, such as `snapshot:<uuid>` for Vultr or `ami-...` for AWS.

```bash
# Berth Elastic Node
sudo bash scripts/golden-image/prepare-berth-node.sh

# Standalone GitHub Runner VM
sudo bash scripts/golden-image/prepare-standalone-runner.sh
```

Make separate images for x86 and ARM.

## What to enter for each provider {#providers}

Credentials are stored encrypted, and afterwards only the last 4 characters are visible.

:::tabs Choose a provider
### Google Cloud

Billed per second. The service account needs the roles `roles/compute.instanceAdmin.v1` and `roles/iam.serviceAccountUser`.

Credentials:

```json
{
  "type": "service_account",
  "project_id": "my-gcp-project",
  "client_email": "berth-compute@my-gcp-project.iam.gserviceaccount.com",
  "private_key": "-----BEGIN PRIVATE KEY-----\n...\n-----END PRIVATE KEY-----\n"
}
```

Configuration:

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

A common type: `e2-standard-4`.

### Vultr

Billed per hour.

Credentials:

```json
{
  "api_key": "YOUR_VULTR_API_KEY"
}
```

Configuration:

```json
{
  "sshkey_id": [],
  "firewall_group_id": "",
  "attach_vpc": [],
  "vpc_id": "",
  "enable_ipv6": false,
  "backups": "disabled"
}
```

If the panel's port 7001 is open only inside your Vultr network, put the VPC's ID in `attach_vpc`.

### AWS

Billed per second.

Credentials:

```json
{
  "access_key_id": "AKIA...",
  "secret_access_key": "..."
}
```

Configuration:

```json
{
  "region": "us-east-1",
  "default_ami": "ami-xxxxxxxx",
  "subnet_id": "subnet-xxxxxxxx",
  "security_group_ids": ["sg-xxxxxxxx"],
  "key_name": ""
}
```

A common type: `c7g.large` (ARM, so choose `arm64`).

### Hetzner

Billed per hour.

Credentials:

```json
{
  "api_token": "YOUR_HETZNER_CLOUD_API_TOKEN"
}
```

Configuration:

```json
{
  "ssh_keys": [],
  "firewalls": [],
  "networks": [],
  "default_image": "ubuntu-24.04"
}
```

A common type: `cax21` (ARM, so choose `arm64`) in region `fsn1`.

### Oracle Cloud

Billed per second.

Credentials:

```json
{
  "tenancy_ocid": "ocid1.tenancy.oc1...",
  "user_ocid": "ocid1.user.oc1...",
  "fingerprint": "aa:bb:cc:...",
  "private_key": "-----BEGIN PRIVATE KEY-----\n...\n-----END PRIVATE KEY-----\n"
}
```

Configuration:

```json
{
  "region": "us-ashburn-1",
  "compartment_ocid": "ocid1.compartment.oc1...",
  "subnet_ocid": "ocid1.subnet.oc1...",
  "availability_domain": "xxxx:US-ASHBURN-AD-1",
  "default_image_ocid": "ocid1.image.oc1..."
}
```

The ARM type in the free tier is `VM.Standard.A1.Flex`. Set CPU and memory in the pool's configuration, such as `{"ocpus": 4, "memory_gb": 24}`.
:::

## Common problems {#troubleshooting}

| What you see | What to do |
|---|---|
| No machine starts | Check whether the kill switch is on or one of the two limits is reached |
| It starts but is never ready | Check that it can reach the panel's HTTPS address. A Berth Elastic Node also needs the panel's port 7001 |
| The type or region does not exist | Fetch the catalog again and pick from it. For ARM types, set the architecture to `arm64` |
| A cloud machine started although your servers had room | The job may need another CPU architecture, or full Docker |

## Command line {#cli}

```bash
berth cloud provider-create --name my-vultr --kind vultr --credentials-file ./vultr.json
berth cloud provider-validate --provider cpr_example
berth cloud provider-instance-types --provider cpr_example --region nrt

berth cloud pool-list
berth cloud machine-provision --pool-id mpl_example
berth cloud machine-list
berth cloud machine-delete --machine mch_example
```

Passing credentials in a file keeps the key out of your shell history. The [command reference](/docs/commands/cloud-provider-create) lists every command.

## Reference: the two kinds of machine {#modes}

```diagram:cloud-lifecycle-arch
berth-panel (Cloud Providers · Machine Pools · Reconciler · Zero-Secret HTTPS Bootstrap)
  ├── mTLS gRPC :7001 / Private VPC ──▶ berth_node (ephemeral: true, gVisor runsc, Builder / Worker / Runner / Sandbox)
  └── HTTPS bootstrap & poll only   ──▶ standalone_runner (no mesh, native Docker / Compose / Testcontainers, hourly reuse or ephemeral_vm)
```

| | Berth Elastic Node | Standalone GitHub Runner VM |
|---|---|---|
| Name on the command line | `berth_node` | `standalone_runner` |
| Used for | Builds, stateless services, sandboxes, Actions without Docker | Actions that need full Docker |
| Connected to your servers | Joins Berth's private network | Does not join, and talks to the panel only over HTTPS |
| Isolation | gVisor around each container | One job has the machine to itself |

Temporary machines never become an ingress and never run services with volumes. The startup script given to the provider contains only a one-time token that expires soon, and no long-lived key.

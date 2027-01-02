# Berth deployment guide

**English** | [简体中文](DEPLOYMENT.zh-CN.md)

This guide covers the Linux + systemd + Docker deployment implemented in this repository. It is intended for administrators and AI operators with access to the target machines, domains, and deployment authorization. It does not deploy anything by itself. Replace every `example.com`, `203.0.113.*`, `vX.Y.Z`, and example ID. Published releases may lag behind the source; record the actual version and check its CLI `help`, installer `--help`, and [API](API.md) before proceeding.

Server commands use POSIX shell syntax and should run on Linux under an account with sudo privileges. Run local SSH / CLI commands on your own computer. If your local shell is fish, enter `sh` before using examples with `export` or `$(...)`. Configuration values are not shell commands: do not execute entire configuration blocks.

## 0. Instructions and required inputs for AI operators

Read this section and the domain table first, collect missing inputs, then choose the single-server or multi-node path. Inspect existing Docker installations, reverse proxies, data directories, and DNS records. Merge changes into the actual configuration rather than treating a server with existing workloads as a blank machine.

| Input | Example | Purpose |
|---|---|---|
| Release version | Read the stable index, then pin `vX.Y.Z` | Use one version throughout the deployment; record its source |
| SSH target | `root@203.0.113.10` | Control node; list each additional node separately |
| Control / first ingress public IP | `203.0.113.10` | Panel and first HTTP ingress |
| Panel domain | `berth.example.com` | Browser, CLI, GitHub callbacks, installer downloads |
| Base domain for generated addresses | `preview.example.com` | Panel `--base-domain`, without `*.`, scheme, or path |
| Organization slug | `team1` | Read the actual organization record; not its display name or `org_…` ID |
| ACME email | `ops@example.com` | Certificate account contact |
| DNS provider / zone | Cloudflare / `example.com` | Permissions for platform certificates and DNS operations |
| Node roles | Control + ingress + runtime; second runtime node | Decide which machines receive public HTTP traffic |
| Node public domains | `node01.nodes.example.com`, `node02.nodes.example.com` | Each machine's public address, mainly for external database connections |
| Optional gRPC domain | `agent.example.com:7001` | Agent-to-panel connection; initially use the panel domain/IP in the enrollment command |
| Cross-node network | Single server / private LAN / Headscale | Nodes must reach container backends; a gRPC connection alone is insufficient |
| Optional Headscale domain | `mesh.example.com` | Mesh control and embedded DERP; separate from application previews |
| Backup destination | S3 endpoint, bucket, separate recovery-key location | Plan control-plane and application backups separately |

Enter credentials through restricted files, panel forms, or an authorized secret-management tool. Never put DNS tokens, join tokens, API keys, database passwords, or backup keys in the repository, reports, or chat. Prefer CLI options such as `--token-file`, `--key-secret-file`, and `--value-file`. Do not print an entire environment file to inspect configuration.

Execution order:

1. Verify machines, version, existing workloads, domains, and DNS permissions.
2. For one server, follow §1–6. For multiple nodes, complete the networking prerequisites in §8 before enrolling nodes through §7.
3. Verify each stage as it completes. A command exiting with status 0 does not prove the deployment is complete.
4. After application health, real TLS, previews, and cross-node traffic pass, deliver the results listed in §10.
5. Do not troubleshoot by clearing databases, deleting volumes or nodes, using `--purge`, disabling TLS verification, or exposing all ports publicly.

## 1. Understand the five kinds of domains

Assume the base domain is `preview.example.com` and the actual organization slug is `team1`:

| Name | DNS target | Where to configure it | Certificate handling |
|---|---|---|---|
| `berth.example.com` | Control-node ingress, or an ingress verified to forward panel traffic | Installer `--domain`; platform access-domain settings | Panel domain flow, usually HTTP-01 |
| `web-production.team1.preview.example.com`, `web-pr-42.team1.preview.example.com` | **Ingress nodes**, not the application's worker | Generated from service/environment after setting `--base-domain preview.example.com` | Platform DNS provider; DNS-01 wildcard |
| `node02.nodes.example.com` | **node02's own** public IP | Nodes → Public address | Setting this field does not request a certificate; database TLS is separate |
| `agent.example.com:7001` | Machine hosting the **control-plane gRPC listener** | Nodes → Panel endpoints; enrollment `--panel` | Berth internal CA / mTLS, not Let's Encrypt |
| Optional `mesh.example.com` | Control node hosting Headscale | Headscale configuration and panel Headscale options | Headscale terminates TLS; Traefik provides SNI passthrough |

A node can have ingress, runtime, and build roles together. Even when an application runs on node02, browsers first reach ingress, which forwards to node02 over the private network. Pointing preview DNS at a worker without ingress does not give that worker HTTP ingress capability.

**Cookie isolation in multi-tenant deployments:** Over HTTPS, Berth scopes panel auth cookies with the `__Host-` prefix and rejects duplicate session/CSRF cookies. For defense in depth when hosting untrusted or multi-tenant workloads, place the panel (`--domain`) and generated application domains (`--base-domain`) under different registrable domains (eTLD+1, e.g., `berth.example.com` and `apps.example.net`) so tenant apps do not share a parent domain with the control plane.

### 1.1 Example DNS records

Create these records in your DNS console. Names below are fully qualified; if the console appends the zone suffix, enter only the relative part, such as `*.team1.preview`.

| Type | Name | Value | Initial purpose |
|---|---|---|---|
| A | `berth.example.com` | `203.0.113.10` | Panel |
| A | `*.team1.preview.example.com` | `203.0.113.10` | This organization's generated production domains, PR / manual previews, and platform HTTP addresses |
| A | `node01.nodes.example.com` | `203.0.113.10` | Node 1's own public address |
| A | `node02.nodes.example.com` | `203.0.113.20` | Add when enrolling node 2 |
| A | `agent.example.com` | `203.0.113.10` | Add if using a separate gRPC domain |
| A | `mesh.example.com` | `203.0.113.10` | Add when enabling Headscale |

Initially use DNS-only records, such as Cloudflare's gray-cloud mode, and verify direct connections. Do not apply an ordinary HTTP CDN proxy configuration to gRPC port 7001, node database TCP ports, or Headscale/DERP. Before later enabling a CDN for the panel or applications, separately verify ports, origin TLS, access protection, client IPs, WebSockets, and caching.

Add AAAA records only after verifying IPv6 connectivity to the intended listener, routes, and firewall. Stale AAAA records pointing at an old server can break some clients and certificate checks. An initial TTL of 300 seconds is reasonable. Preserve unrelated records.

**DNS wildcards and TLS wildcards follow different matching rules.** DNS can sometimes match deeper names when no more-specific record exists, but a TLS certificate for `*.preview.example.com` does not cover `web-pr-42.team1.preview.example.com`. This guide explicitly creates organization-level DNS records and certificates for `*.team1.preview.example.com`. That wildcard certificate does not cover the bare name `team1.preview.example.com` either.

## 2. Server prerequisites and ports

The control node needs Linux amd64 / arm64 and systemd. The installer supports an existing Docker Engine or installs it when explicitly passed `--install-docker`. Check:

```sh
uname -s
uname -m
ps -p 1 -o comm=
systemctl is-active docker
docker version
df -h / /var/lib/docker
free -h
ss -lntup
```

If Docker is missing, failed `systemctl` / `docker` checks indicate a prerequisite still to install. If nginx, Caddy, another PaaS, or a container already uses ports 80/443, plan the ingress migration first; do not stop an unknown workload. Disk must accommodate images, build caches, application volumes, and backups. Budget CPU and memory for application and build peaks.

Check cloud security groups, the host firewall, and Docker-published ports together. UFW rules alone do not prove that Docker ports are restricted.

**Allow the following ports as required by your topology:**

| Port | Where to allow it | Purpose |
|---|---|---|
| TCP 22, or your configured SSH port | Remotely managed servers; management sources only | SSH |
| TCP 80 | Public ingress nodes | HTTP and certificate validation |
| TCP 443 | Public ingress nodes | HTTPS |
| UDP 443, optional | Public ingress nodes | HTTP/3 (QUIC); without it, clients fall back to HTTP/2 over the existing TCP 443, so closing it is never an outage |
| UDP 41641, for multi-node mesh | Tailscale nodes; use the actual listening port | Direct node connections; blocking it may force DERP relay |
| UDP 3478, with embedded DERP | Headscale / DERP node | STUN |

A single-server installation does not need the mesh UDP ports (41641, 3478); UDP 443 is optional in every topology. Ports 7000 and 7001 do not need unrestricted public access. With a Headscale mesh, agents move their control connection to the panel's own mesh address once they have joined (§8.6), so TCP 7001 only has to be reachable from the source IP of a node while it enrolls. Without a mesh, prefer private connectivity for 7001; if no private network exists during initial enrollment, allow only the new node's source IP. For external databases, allow only the chosen ports and authorized client sources. Berth never edits a firewall.

**Host firewalls (ufw, firewalld).**

- *Gateway ports need nothing from you.* Containers reach the agent on their own bridge's gateway address: the project config (7300), KV (7301) and KV read (7302) listeners, the object storage gateway (7305) and its read port (7306), and the preview database gateways (7310 and up). The agent installs the rules for this in its own `BERTH-ISO-IN` chain, and since this release they are `ACCEPT`, not `RETURN`, so a host whose INPUT policy drops (ufw's default on Docker nodes, firewalld's zones) no longer drops them. Do not open these ports to the network: they answer only on the bridge gateways. Before the upgrade, containers on such a node timed out reaching 7300–7306 (see §12).
- *Database multi-ingress.* A node selected as an ingress for a database (`database_ingress`) listens on the database's external port on the host itself, like 80/443. Open that port in the host firewall (`sudo ufw allow <port>/tcp`, or `firewall-cmd --permanent --add-port=<port>/tcp && firewall-cmd --reload`; Podman nodes: §7.5). Berth's allowlist narrows the sources but cannot open what the firewall closes. Multi-ingress DNS needs a platform base domain, a DNS provider with **Database certificates** enabled and the `*.db` wildcard certificate (§9); a host on sslip.io/nip.io cannot use it.

## 3. Install the control node

### 3.1 Pin a version and obtain the installer

On the control node:

```sh
curl -fSLo /tmp/berth-latest.json https://releases.evumi.dev/berth/latest.json
```

Read and record `tag_name` from the JSON, then replace every `vX.Y.Z` below. Do not execute the placeholder unchanged or install from an arbitrary third-party script URL. Public R2 serves release artifacts without a GitHub token; authorize private application repositories later through the GitHub App flow.

```sh
curl -fSLo /tmp/berth-install.sh https://releases.evumi.dev/berth/vX.Y.Z/install.sh
sh /tmp/berth-install.sh --help
```

Inspect the script for that version. The installer verifies release-package SHA256 checksums and verifies signatures when minisign is installed. For production, add `--require-signature`: installation stops if minisign is missing or verification fails. Initial trust in the installer comes from the official HTTPS URL or verified repository source. To independently verify it, follow [Release documentation](R2-RELEASES.md) to obtain the signed manifest and verify it with the repository's pinned release public key before execution.

### 3.2 Single-ingress installation

First verify that `berth.example.com` resolves to the control node. Run:

```sh
sudo sh /tmp/berth-install.sh --version vX.Y.Z \
  --require-signature \
  --domain berth.example.com \
  --base-domain preview.example.com \
  --public-ip 203.0.113.10 \
  --acme-email ops@example.com \
  --http 127.0.0.1:7000
```

Add `--install-docker` if Docker is not installed. Set `--base-domain` to `preview.example.com`, not `*.preview.example.com` or the organization's `team1.preview.example.com`.

By default, this installs the panel, local agent, Traefik, and gVisor. It **does not install Headscale, Tailscale, a private registry, or DNS A records**. Configuring gVisor may require restarting Docker; assess existing containers before using `--yes` on a server with workloads. If gVisor fails and the runtime falls back to runc, record the actual runtime in the handover report.

Installation results:

| Path / service | Contents |
|---|---|
| `/opt/berth/berth-panel` | Panel binary; `/usr/local/bin/berth-panel` links to it |
| `/usr/local/bin/berth-agent` | Node agent |
| `/usr/local/bin/berth-builder` | On-demand build helper (spawned by `berth-agent` during builds, exits when idle) |
| `/var/lib/berth/panel` | SQLite, master key, CA, certificates, and control-plane state |
| `/var/lib/berth/agent` | Local node identity, routes, and runtime state |
| `/etc/berth/install.env` | Non-secret installation options retained across reruns |
| `/etc/berth/panel.env`, `agent.env` | systemd environment files; permissions should be 0600 |
| `berth-panel.service`, `berth-agent.service`, `berth-dataplane.service` | System services (the dataplane holds the agent forwarder's connections; see §11) |
| `berth-traefik` | Local ingress container |

### 3.3 Initialization and health checks

Create a tunnel from the administrator's own computer:

```sh
ssh -N -L 17000:127.0.0.1:7000 root@203.0.113.10
```

Open `http://127.0.0.1:17000` to initialize the first account and organization. Record the actual organization ID and slug. The first organization's owner is the platform administrator. The slug determines generated domains; the display name is not interchangeable with it. Restrict external access to the panel domain until initialization is complete so nobody else can initialize it first.

Verify the control node:

```sh
systemctl is-active berth-panel berth-agent berth-dataplane
curl -fsS http://127.0.0.1:7000/api/v1/healthz
sudo docker ps --filter name=berth-traefik
sudo journalctl -u berth-panel -u berth-agent -u berth-dataplane --since '10 minutes ago' --no-pager
```

Expected: the three services are active, healthz succeeds, Traefik is running, and the local node appears online with ingress and runtime roles. Redact logs before sharing; do not export environment or key files.

## 4. Panel domain and CLI authorization

1. In Platform settings → **Access domain**, confirm `berth.example.com`. Enter it here if installation omitted `--domain`.
2. Run the DNS check. It should resolve to online ingress addresses. Do not skip it by default; first fix DNS, AAAA records, CDN proxy state, or the node's public address.
3. Save and wait for certificate issuance. HTTP-01 requires public TCP 80 to reach ingress; port 443 alone is insufficient.
4. After issuance, choose **Switch to https://berth.example.com**. Saving the domain and switching the panel URL are separate actions. Read the actual state rather than assuming installation performed the switch.
5. Sign in at the new domain. Confirm that installers, preview login callbacks, CLI, and GitHub links use it before enabling domain-only access.

Verify from another machine, without `-k`:

```sh
dig +short A berth.example.com
dig +short AAAA berth.example.com
curl -fsS https://berth.example.com/api/v1/healthz
curl -fsS https://berth.example.com/install.sh -o /tmp/berth-node-install.sh
```

The `/install.sh` download must succeed before adding nodes. It is the **node installer**, not the control-node installer hosted on R2.

### CLI sign-in

On a local Mac, use `brew install evumi/berth/cli`; on other platforms, obtain and verify the matching CLI from the same release directory. Complete initial setup in the panel first, then:

```sh
berth login --panel https://berth.example.com --scopes platform:admin
berth platform panel-domain
berth node list --table
berth platform orgs
```

This authorization covers platform configuration. Organization/application operations need authorization for the target organization and scopes such as `projects:read`, `services:read`, and `deploy`; the browser consent page is authoritative. Use `--device` without a browser. Do not extract browser cookies or copy account passwords for automation.

Equivalent platform operations follow. Execute them according to the current state; do not repeat the switch after it has completed:

```sh
berth platform panel-domain-dns-check --domain berth.example.com
berth platform panel-domain-set --domain berth.example.com
berth platform panel-domain
# After the returned certificate status is issued:
berth platform panel-domain-switch
berth platform panel-domain-set --domain berth.example.com --https-only
```

If a GitHub App is already configured, check its Webhook, Setup URL, and Callback URL in Git settings after switching the panel URL. Updating DNS while leaving old callbacks is insufficient.

### Verify ingress with one HTTP service first

Start with a verified HTTP container image to isolate ingress testing from GitHub and build issues. Creating a project does not deploy a service automatically. Record the real IDs from each response before proceeding. When rerunning, list/get existing resources and reuse the test project rather than creating duplicates.

```sh
# Select the target organization and grant these scopes; retain platform admin access if needed:
berth login --panel https://berth.example.com \
  --scopes platform:admin,projects:read,projects:write,services:read,services:write,deploy
berth project create --org org_actual --name deployment-check
berth environment list --org org_actual --project prj_actual
berth service create --org org_actual --project prj_actual --name web \
  --image '<verified-HTTP-image@sha256:actual-digest>' \
  --port 80 --public --health-path / --replicas 1
berth deploy --org org_actual --service svc_actual --env env_actual --wait
berth service instances --org org_actual --service svc_actual --env env_actual
berth domain list --org org_actual --service svc_actual --env env_actual
```

Select the returned production environment ID for `env_actual`. Match the image, port, health path, and CPU/memory budget to the actual test image; do not run a placeholder digest or assume the example port applies. Configure DNS/certificates in §5 and visit the real hostname returned by the last command. Separately verify builds using a real Git repository.

## 5. Configure wildcard previews

### 5.1 Confirm the actual domain hierarchy

Current generated-domain format:

```text
<service slug>-<environment name>.<organization slug>.<base-domain>

Production: web-production.team1.preview.example.com
PR:         web-pr-42.team1.preview.example.com
Certificate: *.team1.preview.example.com
```

The preview base domain also serves **platform-generated production domains**, not only PRs. Service and environment names may be truncated or receive collision-avoidance suffixes. **Always copy the actual hostname from the service domain page/API**, rather than constructing an address from these examples.

On the platform DNS provider page, confirm that the returned `base_domain` is `preview.example.com`. There is no separate `--preview-domain` option; this is the panel's `--base-domain`. If missing, rerun the same-version control-node installer with `--base-domain preview.example.com`; other saved options are retained. Existing generated domains are not all rewritten automatically. Changing an established platform's base domain requires a separate migration plan.

### 5.2 Configure DNS, then certificates

1. In authoritative DNS, add `*.team1.preview.example.com` → ingress IP for the actual organization.
2. In Platform settings → **DNS Provider**, add Cloudflare, Alibaba Cloud DNS, Tencent Cloud DNSPod, or Baidu Cloud DNS.
3. Save restricted credentials and test connectivity. Confirm the displayed zone covers `example.com`. This test checks reading, not permission to create/delete TXT records.
4. Select this provider as the **automatic issuance provider**. Once generated domains exist, the system creates wildcard requests for their parent domains; later organizations also receive corresponding requests.
5. To prepare in advance, explicitly request `*.team1.preview.example.com` in platform certificate requests. Do not request only `*.preview.example.com`.
6. Wait for issuance and delivery to ingress. Check the platform certificate list and service domain TLS status, then perform a real handshake.

| Provider | Berth kind | Credentials and required permissions |
|---|---|---|
| Cloudflare | `cloudflare` | API token scoped to the target zone; Zone Read and DNS Edit |
| Alibaba Cloud DNS | `alidns` | AccessKey ID / Secret; list zones and add, read, delete target-zone records |
| Tencent Cloud DNSPod | `tencentcloud` | Cloud API SecretId / SecretKey; DescribeDomainList, CreateRecord, DescribeRecordList, DeleteRecord |
| Baidu Cloud DNS | `baiducloud` | IAM sub-user Access Key ID / Secret Access Key; ListZone, ListRecord, CreateRecord, DeleteRecord (UpdateRecord for platform A records) |

Tencent Cloud uses the cloud API credentials, not legacy DNSPod ID/Token. With `_acme-challenge` CNAME delegation, permissions must also cover the delegated target zone. See the [HTTPS guide](PROJECT-HTTPS.md) for permissions, renewal, and sharing.

Saving a platform provider **does not automatically create preview A/AAAA records**. It primarily manages ACME challenge TXT records and certificates. Add ingress DNS records for each new organization. Database-specific DNS reconciliation does not imply that all domain records are configured automatically.

CLI example, with the token already stored in the operator's own 0600 file:

```sh
berth platform https-provider-set --name preview-dns --kind cloudflare \
  --token-file /secure/cloudflare-token
# Read the actual provider ID from the returned JSON and replace prov_actual:
berth platform https-provider-test --provider prov_actual
berth platform https-default-provider --provider prov_actual
berth platform https-request --provider prov_actual --names '*.team1.preview.example.com'
berth platform https
```

For Alibaba Cloud, DNSPod and Baidu Cloud, use `--key-id` and `--key-secret-file` with the kinds above. Replace `prov_actual` with the real ID. Avoid duplicate providers for the same zone; edit an existing provider using its `--id`. Read existing certificate-request state and retry a failed request when appropriate instead of repeatedly submitting new ones.

### 5.3 Verify DNS and TLS separately

Use an actual hostname **already present in the Berth service domain list**:

```sh
dig +short A web-production.team1.preview.example.com
dig +short AAAA web-production.team1.preview.example.com
curl -I https://web-production.team1.preview.example.com/
openssl s_client -connect web-production.team1.preview.example.com:443 \
  -servername web-production.team1.preview.example.com -verify_return_error </dev/null
```

Expected: DNS reaches ingress, TLS verification succeeds, certificate SANs cover the hostname, and HTTP returns the application's expected response or an explicit access-protection response. A protected preview redirecting to sign-in is expected, but does not prove the application returns 200; sign in as a member and continue testing.

For multiple ingress nodes, check each IP's SNI and certificate individually:

```sh
curl -I --resolve web-production.team1.preview.example.com:443:203.0.113.10 \
  https://web-production.team1.preview.example.com/
curl -I --resolve web-production.team1.preview.example.com:443:203.0.113.20 \
  https://web-production.team1.preview.example.com/
```

Run the second command only when node02 is configured as ingress. `--resolve` preserves the correct Host and SNI. **Do not replace it with an IP URL and `-k`.** A random subdomain without a real route may return a default certificate or 404; it cannot establish that a deployed service's certificate is broken.

### 5.4 Trigger a real PR preview

1. Create/configure the GitHub App in Git settings, install it for the intended account and repository, and connect the organization.
2. Create a Git service with the correct port, health check, and builder. Complete a production deployment first.
3. In Project settings → Preview, check enablement, limits, reclamation policy, and access protection.
4. Configure preview variables separately. Do not assume production passwords are inherited. Verify data isolation for the service's actual database mode, whether shared preview or a separate instance.
5. Open a test PR. Have a member approve fork PRs when prompted. Verify webhook receipt, successful build, healthy instances, an actual environment, and the returned preview URL.
6. Test DNS, TLS, member sign-in/share access, and application behavior at the real URL. Check that GitHub comment links point to the current panel/preview.
7. After closing the test PR, confirm the environment state matches configuration. Do not test reclamation with the only copy of business data.

## 6. Custom application domains

For a domain such as `www.example.net`, select the environment under **Service → Domains**, add the domain, then point A/AAAA or CNAME records at ingress and check DNS/TLS.

- Platform-generated domains are platform-managed. Providers for custom application domains are managed under **Organization settings → HTTPS certificates**.
- Project settings → HTTPS certificates requests/displays project certificates; it does not store a separate provider.
- Use an existing organization provider or one shared with the organization by a platform administrator. Before issuing with a shared provider, add the custom domain to a service in that organization.
- Ordinary non-wildcard domains without a DNS provider can follow the panel's HTTP-01 flow, but the domain and TCP 80 must still reach ingress correctly.
- Custom domains cannot occupy reserved panel, mesh, or platform-generated namespaces.

Verify as in §5.3. DNS reaching ingress, certificate issuance, and healthy application instances are three separate requirements.

## 7. Node domains and enrollment

### 7.1 Set a node's public address

Create a DNS-only A record `node02.nodes.example.com` → `203.0.113.20`. After verifying DNS, open **Public address** in the node's action menu and enter `node02.nodes.example.com`, without `https://`, a port, or a path.

Equivalent CLI commands:

```sh
berth node list --table
berth node update --node node_actual --public-address node02.nodes.example.com
berth node list
```

This field mainly overrides the host displayed for external database connections. It **does not** rename the machine, create DNS, deploy Traefik, migrate databases, change the agent's `--panel`, or create an HTTPS website. A runtime node without an HTTP service listening on 443 is not expected to serve `https://node02.nodes.example.com`.

Clear the field to use the public IP detected by the agent:

```sh
berth node update --node node_actual --public-address ''
```

If external database access is already enabled, verify that database TLS hostnames include the new domain and that the change is active. Editing a connection string alone does not update a certificate. Platform-certificate mode uses a stable service domain instead; see §9.

### 7.2 Set the agent connection domain

Enrollment `--panel host:7001` points to the **control plane**. The control-node installer's `--domain berth.example.com` writes that domain into the advertised gRPC address for new nodes; it must directly reach port 7001. Later changing only the panel's browser URL in the UI does not replace every installed agent's connection settings.

To use a separate `agent.example.com`:

1. Create DNS-only A/AAAA records pointing at the current control plane and verify node connectivity to TCP 7001.
2. Add `agent.example.com:7001` to **Panel endpoints** on the nodes page, **keeping existing working addresses**.
3. Saving updates listener-certificate SANs and distributes the list to online agents. Verify receipt and continued connectivity on each node; handle offline or older agents separately.
4. Keep old addresses/listeners until every node has passed verification.

```sh
berth node panel-endpoints
# This replaces the entire list; retain working addresses returned above:
berth node panel-endpoints-set --endpoints 'agent.example.com:7001,203.0.113.10:7001'
berth node panel-endpoints
```

Agents try the list, then their installation-time `--panel` fallback. Do not put each worker's public domain in this list unless that machine actually hosts a usable control plane. This setting is also separate from a fallback panel HTTP origin and does not replicate panel data.

### 7.3 Enroll a runtime or ingress node

Prerequisites: complete private networking in §8, install Docker on the new node, and, for mesh mode, install/start Tailscale and verify `/dev/net/tun`. **Do not sign into tailscale.com manually**; Berth arranges enrollment into its own Headscale instance.

1. In Panel → Nodes → Add node, select an ordinary node for applications only, or ingress if it will actually receive public HTTP traffic.
2. Create a join token, which is shown once and expires. Run the returned full command as root on the target machine. Confirm that `--panel` and the CA fingerprint belong to the current panel.
3. Supply the node's actual `--public-ip`. `--hostname` sets the node display name; it does not create DNS. For private LAN mode, add `--backend-ip <this-node-reachable-private-IP>`. In mesh mode, Berth normally sets the backend IP automatically.
4. An ingress node requires both ingress authorization in the token and `--ingress` in the command; the latter starts Traefik. Appending `--ingress` to an ordinary-node command alone does not grant permission.

Command shape, with placeholders rather than a real token:

```sh
curl -fsSLo /tmp/berth-node-install.sh https://berth.example.com/install.sh
sudo sh /tmp/berth-node-install.sh \
  --panel berth.example.com:7001 \
  --token '<one-time-token-just-returned-by-panel>' \
  --ca-sha256 '<CA-fingerprint-returned-by-panel>' \
  --hostname node02 \
  --public-ip 203.0.113.20
```

The node installer currently accepts the one-time token through `--token`, then uses an environment variable for internal agent enrollment. Avoid shared terminal histories or reports when copying this command. Advanced manual `berth-agent enroll` supports `BERTH_JOIN_TOKEN`; do not assume the node installer supports `--token-file`. Use only the short-lived token returned by the panel and do not retain it afterward.

Generate commands with `berth node join-token` for ordinary nodes or `berth node join-token --ingress` for ingress. Do not copy the output unchanged into public logs.

Check the node:

```sh
systemctl is-active docker berth-agent berth-dataplane
sudo journalctl -u berth-agent -u berth-dataplane --since '10 minutes ago' --no-pager
# Ingress nodes only:
sudo docker ps --filter name=berth-traefik
```

In the panel, verify online state, reported resources/version, and actual roles. For mesh, wait for private-network readiness and no scheduling-exclusion warnings. Set the public domain from §7.1, then deploy a test service that actually lands on this node and verify ingress can reach it.

Only after these checks pass should you add the ingress IP to preview DNS or an external load balancer. Multiple A records distribute traffic but do not automatically remove failed ingress nodes.

### 7.4 Promote an existing Worker to ingress

Do not re-enroll the node or rerun the node installer. Upgrade the panel and node Agent to a
release supporting **Promote to ingress**. Enabled WAF/JavaScript plugins require the matching
published panel/Agent release. The node needs a detected public IPv4/IPv6 address or an explicit IP override. An existing
node-domain override can stay in place when the Agent reports its public IP. Ensure ports 80/443
(and, for HTTP/3, UDP 443 — optional; clients fall back to HTTP/2 without it)
are free, private networking works, and the current panel is reachable from the new node over
its configured private HTTP listener (§8). Keep existing DNS records unchanged.

1. Open **Nodes → node menu → Promote to ingress → Prepare ingress**.
2. Wait while Berth installs loopback-only Traefik, restarts only the Agent to start Edge and
   relay, prepares enabled plugins, and confirms certificates/routes. Worker/build roles and
   deployed containers stay in place. The node is not yet in the active ingress set.
3. Berth opens the prepared listener, reconfirms routes, then probes the node IP directly over
   HTTPS using the effective panel hostname/SNI. Public port 443 must be reachable from the
   panel. An allowlist limited to Cloudflare IPs must also permit this probe source. Do not
   disable certificate verification to bypass an error. Right after the probe, still in the
   same step, the new node's Agent dials every routed instance behind every public hostname
   over the mesh. This does not change the outcome of the promotion. It decides which
   hostnames the DNS list offers.
4. **Ingress ready** means the node's public HTTPS and panel relay passed. It does not mean
   every application is reachable from it. The dialog says how many hostnames can be
   switched and how many cannot yet. A hostname can be switched when the node reached its
   backends (all of them, or some with a warning). Hostnames it could not reach are listed
   separately with the reason per instance and a hint. The most common reason is an
   instance created before its node joined the mesh. Such a container is published on
   127.0.0.1 of that node, and no other node can reach it. Use **Migrate** `<service>`
   there (or `POST /orgs/{org}/services/{service}/migrate-backend`): it recreates only
   those instances on their own node with the mesh address, one at a time, while the other
   instances keep serving. A stateful single-copy service (volumes, a database) stops once
   for it and asks for confirmation first. **Re-check backends** repeats the verification.
   It also runs on its own after each deployment that changes instances.
5. Only then copy the DNS records from **Ingress and DNS**. The list includes panel domains,
   preview wildcard parents, deployed public service custom/main domains, and public storage
   domains. A wildcard is suggested only when every hostname it covers can be switched.
   Database TCP domains keep their own node addresses. Several replicas of a service do not
   mean it runs on more than one node. They may all be on one node, so a hostname does not
   get cross-node high availability from replicas alone.
6. Add the selected A/AAAA records at your DNS provider, retaining old working entrances until
   application checks pass. Explicit records override wildcards: inspect both. **Check DNS**
   verifies this new node's IP, not merely any Berth ingress. Check stale AAAA records too.
7. For Cloudflare, the copyable command is a template for a **new DNS-only record**; set
   `CF_ZONE_ID` and `CF_API_TOKEN` locally. For an existing record, edit its content in Cloudflare
   instead of blindly running the create command. Orange cloud is optional; use Full (strict).
   A `Cloudflare proxy` result does not prove the origin points here—verify its record content.
8. Verify an actual panel login, deployed service, preview, TLS and cross-node request through
   this entrance. The automated checks dial each backend's health endpoint. They are not a
   test of every application path.

Example checks (replace with an actual hostname/IP; use brackets around an IPv6 resolve target):

```sh
dig +short app.example.com A
dig +short app.example.com AAAA
curl --fail --resolve 'app.example.com:443:203.0.113.20' https://app.example.com/
curl --fail --resolve 'berth.example.com:443:203.0.113.20' https://berth.example.com/api/v1/healthz
```

If the platform's visitor-IP policy (Plugins → Firewall) uses a custom header of
X-Forwarded-For or X-Real-IP, every ingress node — including one you just promoted — recreates
its Traefik once to start trusting the configured CIDRs, a few seconds of downtime on that
node. CF-Connecting-IP, True-Client-IP and Fastly-Client-IP need no restart (WAF.md "Visitor IP
and Cloudflare"). The Agent persists the trusted set to its data dir, and re-running
`install.sh` on that node keeps it.

Preparation failure retains the Worker and reports the failed step. Fix port collisions,
plugin downloads, private connectivity or TLS, then choose **Retry preparation**. A public
verification failure rolls the listener back: the Agent removes its owned Traefik container and
its durable "ingress-enabled" marker, so the node starts as a plain Worker again next time the
Agent restarts. If the Agent disconnects, the temporary public container stops itself within two
minutes plus a five-second termination grace; rollback retries after reconnect. A commit retried
past a lost acknowledgement is never undone by a rollback: that check happens on the Agent, not
only the panel.

Edge, relay and the WAF/JavaScript/GeoIP plugin managers this Agent process already started for
the attempt are not stopped by a rollback; they keep running, bound to loopback only, until the
Agent process restarts. If you want them gone immediately rather than at the next routine
restart, restart the Agent (e.g. `systemctl restart berth-agent` or the equivalent for your
deployment) after a failed promotion. This is a resource/exposure cleanup step only: the node
stays a plain, unexposed Worker in the meantime.

Do not change DNS until verification and final activation pass. Closing the dialog does not
cancel work; panel restarts resume pending work. There is no automatic DNS rollback in this
operation.

A new ingress can forward panel traffic, which prepares a future control-plane move. It does
**not** move the database or make the panel highly available. Plan a separate backup/restore and
single-writer handoff for SQLite and keys, Headscale/registry state, panel HTTP backends and
Agent gRPC endpoints. Keep the original control node until that migration has been verified.
See [HANDOFF.md](HANDOFF.md).

### 7.5 Podman nodes (opt-in)

A runtime or ingress node can run on rootful Podman instead of Docker. Docker stays the default;
Podman is opt-in and new, so try it on a non-production node first.

Prerequisites, checked by the node installer. If one is missing the installer stops with the
reason; it never installs Podman and never falls back to Docker:

- Podman 6.0 or newer, installed from your distribution's packages before running the installer.
  Podman 5 is refused: it does not keep Berth's networks apart from the node's other container
  networks the way Docker and Podman 6 do.
- The rootful system service: `podman.socket`, serving `/run/podman/podman.sock`. Rootless Podman
  is refused.
- cgroup v2.
- The `iptables` command (the `iptables-nft` package is enough, also when netavark uses nftables).
- The `nft` command and a kernel with the nftables `fib` expression for the `inet` family
  (`nft_fib_inet`). netavark needs both to publish container ports; stock distribution kernels have it, some minimal or custom
  kernels do not.
- The usual node prerequisites from §7.3 (private networking, Tailscale for mesh mode). Docker is
  not needed on the node.

Install: use the join command from §7.3 and add `--engine podman` (or set `BERTH_ENGINE=podman`):

```sh
curl -fsSLo /tmp/berth-node-install.sh https://berth.example.com/install.sh
sudo sh /tmp/berth-node-install.sh \
  --panel berth.example.com:7001 \
  --token '<one-time-token-just-returned-by-panel>' \
  --ca-sha256 '<CA-fingerprint-returned-by-panel>' \
  --hostname node03 \
  --public-ip 203.0.113.30 \
  --engine podman
```

Check the node:

```sh
systemctl is-active podman.socket berth-agent berth-dataplane
systemctl is-enabled podman-restart.service
sudo journalctl -u berth-agent --since '10 minutes ago' --no-pager
# Ingress nodes only:
sudo podman ps --filter name=berth-traefik
```

What differs from a Docker node:

- **Units.** `berth-agent.service` runs with `--container-engine podman` and is ordered after
  `podman.socket`, which the installer enables. It also enables `podman-restart.service`: without
  it, containers with a restart policy stay down after a reboot.
- **Registry CA.** The panel registry's CA is trusted in `/etc/containers/certs.d`, not
  `/etc/docker/certs.d`.
- **gVisor.** There is no `daemon.json`. The installer registers `runsc` with a drop-in,
  `/etc/containers/containers.conf.d/50-berth-runtime-runsc.conf`, and restarts `podman.service`
  to load it; that restart does not stop running containers. The agent uses `runsc` only while
  that drop-in exists, also when Podman finds a `runsc` binary on its own search path: the
  installer writes it after its gVisor check passed and removes it when the check fails. Bridge DNS is answered by
  aardvark-dns on the bridge gateway (there is no `127.0.0.11`), and the installer's gVisor check
  resolves through it. `--no-gvisor` and `--gvisor-only` work as on Docker.
- **gVisor through a second API service.** Podman 6.2's Docker-compatible create call ignores
  `HostConfig.Runtime` (fixed upstream after 6.2), so the drop-in alone would start tenants under
  `crun` while the node claimed `runsc`. After the gVisor check passes, the installer therefore
  also runs `berth-podman-runsc.service`: a second rootful Podman API service with `runsc` as its
  default runtime, listening on `unix:///run/berth/podman-runsc.sock` (override with
  `BERTH_RUNSC_SOCKET` in `/etc/berth/agent.env`). The agent creates gVisor containers through
  that socket and manages them through the main one; both share Podman's storage and networks.
  The agent counts `runsc` as available only while that service answers with `runsc` (it reads
  Podman's native inspect, because the compat inspect always says `oci`). Otherwise the node
  reports no `runsc`, and a container created with another runtime than requested is removed
  instead of started. Check it with `systemctl is-active berth-podman-runsc.service`.
  gVisor containers are created with SELinux labelling off (`label=disable`), because `runsc`
  rejects a labelled spec; `--no-gvisor` containers keep their labels.
- **Operator stops.** `podman stop` of a Berth container is treated like a stop from Berth: the
  agent reads `StoppedByUser` from Podman's native inspect (the compat event stream has no stop
  event), the container stays stopped, and its traffic is withdrawn. Starting it again restores
  the traffic.
- **Builds under SELinux.** `buildkitd` runs as `container_engine_t` so its nested `runc` can
  mount `/proc` on an enforcing host. The installer's `runsc` probe reads stdin from `/dev/null`;
  an inherited SSH pipe made SELinux deny `setattr`.
- **Backend range.** Pass `--backend-cidr <vpc-cidr>` (for example `10.0.0.0/16`, or `off`) when
  the nodes sit in a cloud VPC wider than the node's own subnet; see §8.1. Without it a LAN node
  reports partial isolation and receives no new work.
- **firewalld (Fedora, RHEL).** With NetworkManager, the zone of a VPC interface can revert to
  the default after a reboot, and nodes then lose each other's published host ports. Trust the
  private subnet by source instead of by interface:

  ```sh
  sudo firewall-cmd --permanent --zone=trusted --add-source=<private-cidr>
  sudo firewall-cmd --reload
  ```
  A node that serves database multi-ingress listeners (`database_ingress`) accepts the database's
  external port on the host itself, so firewalld's zone must allow that port too, as for 80/443:
  `sudo firewall-cmd --permanent --add-port=<port>/tcp && sudo firewall-cmd --reload`. Berth's
  allowlist chain in `iptables` INPUT narrows the sources, but cannot open what firewalld closes.
- **Firewall.** Berth's isolation chains for forwarded traffic live in the `mangle` table.
- **SELinux.** Traefik's configuration directory is mounted with `z`, so Podman relabels it for
  the container. See also the buildkitd and gVisor items above for enforcing hosts.
- **Agent forwarder and its DNS.** The forwarder runs on Podman nodes as on Docker (replicated
  Redis without HAProxy, the read-route lag threshold, nearest-backend ordering, the external TLS
  port in the dataplane). aardvark-dns keeps port 53 on every bridge gateway and stays the
  containers' resolver; the agent's DNS listens on one extra address per environment network,
  taken from `--vip-range` on the `berth-vip` interface, and containers are created with it as
  their DNS server, so aardvark-dns forwards service names and public names there from the host.
  Containers cannot query those addresses themselves (the range is dropped from Berth's bridges).
  A host firewall needs nothing for it: aardvark-dns's queries are local traffic on the host,
  and the container's queries to its gateway are accepted by Berth's own INPUT rules (`ACCEPT`,
  so ufw's and firewalld's default policies do not drop them). Containers created before the agent
  was updated keep the engine's DNS and count as legacy until they are redeployed; see
  "Forwarder on Podman nodes" in §12.
- **Uninstall.** `scripts/uninstall.sh` reads the engine from `berth-agent.service` and then works
  through `podman`, leaving Docker alone. Pass `--engine podman` if that unit is already gone.

Current limitations:

- When the agent forwarder cannot run on a Podman node (not root, a `--vip-range` that overlaps a
  host network, a dataplane that cannot serve), the agent logs the reason, reports it as
  `db_forwarder_off_reason`, and east-west traffic uses the HAProxy env proxies as before.
- The control node still requires Docker (the panel registry and Headscale run on it).
  `scripts/install.sh` has no Podman option.
- There is no in-place migration. The installer refuses to switch the engine of an installed node
  in either direction: drain the node, remove it, uninstall, then install it again.
- Podman older than 6.0, rootless Podman and cgroup v1 hosts are refused.

## 8. Multi-node networking and image distribution

Skip this section for a single server. Before adding a second machine, choose one networking mode. A public address, online agent, and working private network are separate conditions.

### 8.1 Existing trusted private LAN

All nodes must reach one another's backend addresses privately. Add `--backend-ip <node-private-IP>` to new-node installation commands. The node keeps user containers off the backend range: by default the prefix of the interface that carries `--backend-ip`; in a cloud VPC wider than that prefix, add `--backend-cidr <vpc-cidr>` (stored as the agent's `--backend-cidr`), or the node reports partial isolation and gets no new work. The control node's local agent also needs its private address in `BERTH_AGENT_EXTRA_ARGS`; the default loopback is suitable only for one server.

Preserve existing extra arguments and merge this into `/etc/berth/agent.env`, for example:

```ini
BERTH_AGENT_EXTRA_ARGS=--backend-ip 10.10.0.10
```

Restart the agent when no deployment is active. Containers that were running before the change keep the address they were created with (127.0.0.1). Only new containers publish on the private address. A new Hello message does not change that. An ingress node on another machine leaves such containers out of its routes, and the node's **Ingress and DNS** dialog lists their hostnames as blocked. Use **Migrate** `<service>` there, or `POST /orgs/{org}/services/{service}/migrate-backend`, to recreate only those containers on their own node. A service that may run several copies is migrated one instance at a time without downtime. A single-copy stateful service (volumes, a database) restarts once and asks for confirmation. Nothing is migrated on its own, and no bulk restart happens.

Additional ingress nodes also need control-plane HTTP access. Bind the panel to the control node's private IP, such as `10.10.0.10:7000`, and persist it with the same-version control-node installer's `--http`. Allow ingress private addresses and deny public access. Update local healthz checks and SSH tunnel targets to that private IP after rebinding.

### 8.2 Headscale responsibilities and prerequisites

**On a platform with one node, set the mesh up from the page**: Nodes → Mesh → "Set up the mesh". Berth installs Headscale on the control node, issues and renews its certificate, and creates and rotates the API key; you provide the DNS record, the firewall rules (UDP 3478 and 41641) and the Tailscale client. The panel then needs no `BERTH_HEADSCALE_*` settings; settings in `panel.env` always win over the ones made from the page. Skip §8.3 and the API key and environment part of §8.4. A step-by-step guide is in the panel's docs (`/docs/platform/mesh`).

The rest of this section is for installing Headscale yourself. It can be handed over to Berth afterwards (§8.4).

Berth handles node registration, Headscale preauthorization, and ACL management. **The operator provisions Headscale, TLS, Tailscale clients, and host firewalls.** Use a dedicated Headscale instance; do not let Berth overwrite ACLs on an instance serving unrelated teams.

Repository Docker integration tests pin Headscale `0.29.9`; see the image digest in [mesh_docker_test.go](../internal/panel/mesh/mesh_docker_test.go). The configuration below follows that version. Recheck configuration and APIs when upgrading Headscale rather than pulling `latest` blindly.

You may reuse an existing, correctly configured dedicated Headscale instance. Before proceeding, obtain its REST URL, public login URL, API key, `policy.mode: database`, and a full TLS chain trusted by clients.

### 8.3 Dedicated Headscale on the control node: optional example

This topology uses `mesh.example.com` for both control traffic and embedded DERP. DNS points at the control node; Traefik passes its port 443 traffic through to `127.0.0.1:8085`. If you choose a separate `derp.example.com`, also configure its advertised DERP address, certificate SAN, and passthrough; creating DNS alone is insufficient.

**Prepare the certificate first.** The mesh domain is not part of platform preview certificate requests. This example uses a separate DNS-01 client, leaving ports 80/443 available to Traefik. For Cloudflare / Certbot, install Certbot and its dns-cloudflare plugin, then store `dns_cloudflare_api_token = <restricted-token>` in a 0600 file at `/etc/berth/mesh-cloudflare.ini`:

```sh
sudo certbot certonly --dns-cloudflare \
  --dns-cloudflare-credentials /etc/berth/mesh-cloudflare.ini \
  --cert-name berth-mesh -d mesh.example.com \
  --email ops@example.com --agree-tos --non-interactive
```

For another provider, use the matching ACME-client plugin; do not reuse Cloudflare flags for Alibaba Cloud. See [Certbot dns-cloudflare](https://certbot-dns-cloudflare.readthedocs.io/en/stable/) for client behavior.

Create root-writable-only directories and copy certificates. This example is for first-time setup; back up existing files and identify their owning services first:

```sh
sudo install -d -m 0700 /etc/berth/headscale /var/lib/berth/headscale
sudo install -m 0644 /etc/letsencrypt/live/berth-mesh/fullchain.pem /etc/berth/headscale/tls.crt
sudo install -m 0600 /etc/letsencrypt/live/berth-mesh/privkey.pem /etc/berth/headscale/tls.key
```

Write `/etc/berth/headscale/config.yaml`:

```yaml
server_url: https://mesh.example.com
listen_addr: 0.0.0.0:8085
metrics_listen_addr: 127.0.0.1:9090
grpc_listen_addr: 127.0.0.1:50443
noise:
  private_key_path: /var/lib/headscale/noise_private.key
prefixes:
  v4: 100.64.0.0/10
  v6: fd7a:115c:a1e0::/48
  allocation: sequential
derp:
  server:
    enabled: true
    region_id: 999
    region_code: berth
    region_name: Berth
    stun_listen_addr: 0.0.0.0:3478
    private_key_path: /var/lib/headscale/derp_server_private.key
    automatically_add_embedded_derp_region: true
  urls: []
  paths: []
  auto_update_enabled: false
disable_check_updates: true
database:
  type: sqlite
  sqlite:
    path: /var/lib/headscale/db.sqlite
tls_cert_path: /etc/headscale/tls.crt
tls_key_path: /etc/headscale/tls.key
policy:
  mode: database
dns:
  magic_dns: false
  override_local_dns: false
  nameservers:
    global: []
unix_socket: /var/run/headscale/headscale.sock
unix_socket_permission: "0770"
log:
  level: info
logtail:
  enabled: false
```

Check for conflicts between `100.64.0.0/10` and existing VPNs/routes. This is an administrator-managed infrastructure container, not a Berth tenant service; its directory mounts are limited to its own configuration and state:

```sh
sudo docker run -d --name berth-headscale --restart unless-stopped \
  --read-only --tmpfs /var/run/headscale \
  -v /etc/berth/headscale:/etc/headscale:ro \
  -v /var/lib/berth/headscale:/var/lib/headscale \
  -p 127.0.0.1:8085:8085 -p 3478:3478/udp \
  headscale/headscale:0.29.9@sha256:283bc78297214ae91da36c90ac0ee71c81a98afc2d47e0f4bd1eecde049ae1c8 serve
sudo docker logs --tail 100 berth-headscale
curl -fsS --resolve mesh.example.com:8085:127.0.0.1 https://mesh.example.com:8085/health
```

If the container or data already exists, inspect and reuse it rather than deleting it first. Stop this stage on configuration errors. See the official [container guide](https://headscale.net/stable/setup/install/container/) and [TLS guide](https://headscale.net/stable/ref/tls/). The example follows the repository's pinned version; external documentation does not establish verification on your target node.

The container name and the two host directories mounted this way are also what lets "Move the panel to another node" take Headscale along (see "Headscale 随面板迁移" in [RECOVERY.md](RECOVERY.md)): a Headscale that keeps its data in a Docker volume, sits on a network of its own or runs as a systemd service cannot move automatically. Set `BERTH_HEADSCALE_CONTAINER` on the panel if the container has another name. The certificate renewal task and firewall rules do not move; set them up again on the new machine.

Configure a separate certificate-renewal task. After renewal succeeds, copy `/etc/letsencrypt/live/berth-mesh/fullchain.pem` and `privkey.pem` to the restricted paths above, restart `berth-headscale` to load them, and recheck `/health` during a maintenance window. Retain Certbot's credentials file and verify its renewal timer with `certbot renew --dry-run`. A one-time certificate copy is insufficient. Berth does not renew this certificate unless you hand it over (§8.4); it warns 14 days before the end.

### 8.4 Connect the panel to Headscale

Install the official Tailscale Linux client on every node, including the control node. Start `tailscaled` and check `/dev/net/tun`. Do not run a tailscale.com sign-in command. See [Tailscale Linux](https://tailscale.com/download/linux) for installation.

Install the version Berth is tested with, then hold it so that a routine `apt upgrade` does not change it:

```sh
curl -fsSL https://tailscale.com/install.sh | sudo TAILSCALE_VERSION=1.104.7 sh
sudo apt-mark hold tailscale
```

**Upgrade Headscale to 0.29.8 or later before any node runs Tailscale 1.106 or later.** An older Headscale gives clients the wrong version of their peers ([juanfont/headscale#3724](https://github.com/juanfont/headscale/pull/3724)): a node on 1.106 then uses a handshake that nodes on older versions never answer, and all traffic between them stops. The usual signs are `ECONNRESET` between services on different nodes and peers in `tailscale status` that send but receive nothing. To recover, upgrade Headscale, or put the node back on 1.104.7:

```sh
sudo apt-get install --allow-downgrades --allow-change-held-packages tailscale=1.104.7
```

With Headscale 0.29.8 or later on the control node, release the hold (`sudo apt-mark unhold tailscale`) and upgrade one node at a time, checking that it still reaches the others before the next one. Elastic nodes and golden images install and hold the same version. A node whose image already contains Tailscale keeps that version: rebuild golden images made with an earlier script.

The node installer checks this before it changes anything. When the panel knows its Headscale is older than 0.29.8, the installer refuses a machine with Tailscale 1.106 or later and prints the downgrade command above. With 0.29.8 or later it says nothing, and when the panel does not know the version it only warns.

**Hand Headscale over to Berth** on the Nodes page ("Let Berth manage it") to upgrade, restart and roll it back from the page. This changes nothing on the machine: no restart, no node joins again, and "Hand back" undoes it. An upgrade backs the data up, tries the new version on a copy, switches in about 10 seconds and returns to the old version by itself if the nodes do not come back. "Certificate settings" and "Let Berth keep the API key" hand those two over as well; turn your own renewal job off then. A container that was started another way than in §8.3 may be refused, and the page says why.

To upgrade a Headscale you keep managing yourself from an earlier 0.29 release, back up `/etc/berth/headscale` and `/var/lib/berth/headscale`, then recreate the container with the image above and the same mounts. Do not restart nodes while it is down. Berth does not support Headscale 0.30: it changes the database irreversibly.

On the control node, create a Headscale API key and redirect stdout into a root-only file rather than displaying it:

```sh
sudo sh -c 'umask 077; docker exec berth-headscale headscale apikeys create --expiration 2160h > /etc/berth/headscale-api-key'
```

Use a secure editor to store the value as `BERTH_HEADSCALE_API_KEY` in `/etc/berth/panel.env`, and rotate it before expiry (or let Berth keep it, above). Preserve existing configuration and add:

```ini
BERTH_HEADSCALE_URL=https://mesh.example.com:8085
BERTH_HEADSCALE_LOGIN_SERVER=https://mesh.example.com
BERTH_HEADSCALE_PUBLIC_HOST=mesh.example.com
BERTH_HEADSCALE_TLS_BACKEND=127.0.0.1:8085
BERTH_HEADSCALE_API_KEY=<API-key-created-above>
```

`BERTH_HEADSCALE_URL` is the REST address used by the panel itself and must be reachable with valid TLS. The example uses the certificate's hostname instead of a mismatched `https://127.0.0.1`. Add `127.0.0.1 mesh.example.com` to the control node's `/etc/hosts`, preserving other entries, so local REST traffic reaches loopback port 8085. Other nodes still use public DNS and port 443 for login. Confirm this local override fits your network plan.

Verify local `https://mesh.example.com:8085/health`, then restart the panel/local agent to apply configuration. Berth creates the mesh user, maintains ACLs, and sends enrollment commands over node connections; you do not need to run `tailscale up` manually on each node.

```sh
sudo systemctl restart berth-panel
sudo systemctl restart berth-agent
sudo journalctl -u berth-panel -u berth-agent --since '5 minutes ago' --no-pager
tailscale ip -4
tailscale status
```

From another machine, check public `https://mesh.example.com/health`. Do not add workload nodes while certificate errors, protocol-upgrade/proxy errors, or port 443 connectivity issues remain.

**HTTP reachability for multiple ingress nodes:** after mesh is ready, bind the panel to the control node's actual mesh IP on port 7000, or to `0.0.0.0:7000` with host and cloud rules allowing only trusted ingress sources. Remote ingress cannot use the single-server `127.0.0.1:7000` listener. Persist `--http` through the same-version installer and update local health checks/emergency tunnel targets. If binding only the mesh IP, ensure that address is ready before the panel starts at boot.

After adding node 2 through §7, inspect `tailscale status` on both nodes and run `tailscale ping <mesh-IP>` against the actual peer. Then deploy a cross-node application and verify HTTP. DERP indicates that a direct connection was not established; inspect UDP, NAT, and security groups. Relays can work, but measure throughput and latency for your workload.

### 8.5 Private registry and dedicated builders

Without a registry, locally built images remain on the build machine, so builds must run on a node capable of hosting the service. Merely marking a machine as a builder does not distribute images.

Enable panel `--registry` to reuse built images across nodes. It needs local Docker access, which the installer's default `berth` user does not have:

```sh
sudo usermod -aG docker berth
```

**Merge** `--registry` into `BERTH_PANEL_EXTRA_ARGS` in `/etc/berth/panel.env`, retaining existing options. For LAN mode without mesh, also set `--registry-addr 10.10.0.10:5000`; mesh mode defaults to port 5000 on the control node's mesh IP. After restarting the panel, verify private-only binding, agent trust in the internal CA, and a real push/pull before enabling dedicated builders.

Cross-architecture builds need matching targets and binfmt/QEMU support. An online node does not guarantee every architecture combination can build. See [Architecture §10](ARCHITECTURE.md#10-multi-node-p1) for networking, image, and scheduling contracts.

### 8.6 Control connections over the mesh

Agent → panel gRPC (TCP 7001, mTLS) rides the mesh once a node has joined it: the panel announces its own tailnet address (`100.64.x.y:7001` style; read it from the nodes page, never assume it) to every agent that understands it, the agent verifies the path (the control node is an online tailscale peer, a TCP connection and a strict TLS handshake succeed, the certificate covers the mesh address, gRPC answers) and moves its stream there while the public stream keeps serving. The private address is dialed first on every later reconnect, so agent and panel restarts come back private; a failing mesh falls back to the public address and the mesh is retried with backoff. Details: [CONTROL-PLANE-OVER-MESH.md](CONTROL-PLANE-OVER-MESH.md).

Preconditions:

- **The panel host must itself be a mesh member.** A machine that only runs Headscale has no tailnet address; the nodes page then says "the control plane has no mesh address" under Panel endpoints and every agent keeps its public connection. Join the control node to the mesh (the control-node agent does this, or `tailscale up` against your Headscale) and wait for the next mesh sync.
- The gRPC listener must serve the mesh address: keep the installer's default `--grpc 0.0.0.0:7001`, or bind it to the mesh IP as well.
- Agents and panel on versions that ship this feature. Older agents stay on the public address and work as before; the nodes page shows them as `public`.

Rollout order:

1. Upgrade the panel, then the agents. On the nodes page each connected node shows its control path (`mesh` or `public`), the address the panel saw and, when a switch failed, why (`Last attempt to use the mesh address failed: ...`).
2. For each node, confirm `mesh` **and** confirm a reconnect comes back private: restart its agent (or wait for a natural reconnect) and check the path again.
3. Only then close public 7001 for that node's source, or for everyone once every node is verified. Keep it reachable from the source IP of any node you are about to enroll: first enrollment has no mesh yet.
4. A node whose switch keeps failing stays reachable over the public address; fix the reason shown (an ACL that lacks the control rule after a manual edit, a panel host that left the mesh, a certificate that predates the mesh SAN is reissued by the panel automatically) before closing anything for it.

Closing 7001 to a node that still shows `public`, or before its reconnect was confirmed, takes that node offline; reopen the port to recover it.

## 9. External database access: node domains and platform certificates

Internal service-network access does not imply public database access. Enable external access on the service's connection page, configure allowed client CIDRs, save, and read the **actual host, port, TLS mode, and effective status**. Allow the corresponding port on the database node.

### Default self-signed mode

The host can use the node public address configured in §7.1. Obtain the CA from the connection page and verify both CA and hostname on clients. Do not use `sslmode=disable` or disable certificate checks to claim success. After changing a node domain, recheck the certificate's TLS hosts and effective status.

### Platform public-certificate mode

1. Configure platform `--base-domain` and a default DNS provider.
2. Enable **Database certificates** on the platform DNS provider page, or run `berth platform https-db-certificate --enabled`.
3. Wait for `*.db.preview.example.com` to be issued. This differs from `*.team1.preview.example.com`.
4. Select **Platform wildcard certificate** for external database access, then save. `certificate_pending` means prerequisites are incomplete, not successful activation.
5. Read the actual dedicated service domain from the page/response, shaped like `<org-slug>-<service-dns-label>.db.preview.example.com`. Do not concatenate IDs yourself.
6. For this mode, the system reconciles A records to the **node hosting the database**. Run the page's DNS check. Do not point every database domain at HTTP ingress.
7. From an allowed external client, connect and perform a read-only query with the real database client. Verify certificates, port, and CIDR enforcement.

This mode uses a stable service domain as the connection host, rather than the node's public domain, and retains it when the service moves. MongoDB and libSQL currently do not provide this external TLS listener; do not copy the Postgres/Redis procedure for them. See [Database TLS](DNS-PROVIDERS-AND-DB-TLS.md) and [API](API.md) for engine support and interfaces.

External database ports are TCP and **do not enable HTTP QPS/status metrics**.

## 10. Acceptance and handover

| Area | How to check | Passing condition |
|---|---|---|
| Processes | systemd, containers, versions | Panel/agents healthy, expected nodes online, versions recorded |
| Panel | External HTTPS healthz and sign-in | TLS verification enabled; domain switched; CLI / installer URLs correct |
| Resources | Node resources, disk, actual runtime | Sufficient capacity; runsc status known; build headroom not assumed unlimited |
| Generated domains | DNS, TLS, and application request to an actual production hostname | Reaches ingress, correct SANs, healthy app |
| Preview | Test PR or manual preview | Real environment/URL, expected variable isolation and access protection |
| Multiple ingress nodes | `curl --resolve` for every IP | Certificates/routes on each ingress; remote workers reachable |
| Node domains | Individual dig checks and node API readback | Each points to its own machine; workers are not mistaken for panel endpoints |
| Mesh / registry, if enabled | Peer connectivity, cross-node deployment, real push/pull | Actual traffic and image distribution work, beyond agent connectivity |
| External database access, if enabled | Read-only client operation from an allowed source | Correct host/port/TLS/CIDR without bypassing verification |
| HTTP monitoring | Request a test HTTP service and wait for persisted samples | QPS/status in the monitoring tab; databases/internal services retain resource metrics only |
| Backups | Follow recovery verification | Control plane recoverable with its separate key; databases/application volumes have their own plan |

HTTP monitoring reuses Traefik Prometheus scraping; it needs no additional Traefik plugin or per-request MoeJS execution. Ingress must enable `--metrics.prometheus=true` and `--metrics.prometheus.addrouterslabels=true`; agents use `--traefik-metrics http://127.0.0.1:8083/metrics`, already configured by the standard installer. Both panel and ingress agents need the supported protocol. The first sample establishes a baseline; normally wait at least one full minute plus the persistence grace period. Briefly missing data does not mean zero traffic. Retention is 7 days, enforced by the existing hourly cleanup; API queries are also limited to 7 days.

An AI handover must include the actual version/source, node IDs/roles/IPs/domains, panel URL, base domain and organization slug, DNS change table, certificate status/expiry, network mode, real deployment/preview results, backup/recovery locations, and checks that have not passed. Report only secret locations/references, never values. Explicitly mark anything not tested as unverified.

## 11. Maintenance, upgrades, and emergency access

### Persisting arguments

Installer reruns read `/etc/berth/install.env` and rewrite `BERTH_PANEL_ARGS` / `BERTH_AGENT_ARGS`. Put custom flags in the corresponding `BERTH_*_EXTRA_ARGS`, and independent secrets on their own environment lines. Back up files, preserve permissions, and merge rather than overwrite. A systemd EnvironmentFile is not an arbitrary shell script to `source`.

Restart the corresponding service after editing its environment. After unit/drop-in changes, run `systemctl daemon-reload` first. Wait for active builds before restarting an agent; observe reconnection after panel restarts or Headscale/registry changes. Installer-based upgrades and repairs affect service processes, so do not run them concurrently without checking current state.

### The dataplane (`berth-dataplane.service`)

The agent forwarder's listeners, forwarded connections (east-west traffic, replicated Redis)
and the external TLS ports of replicated Redis live in `berth-agent dataplane`, a unit of its
own. Restarting, upgrading or stopping `berth-agent` does not touch it, so those connections
survive agent restarts and self-updates; the agent upgrades the dataplane in place when the
binary changed (connections are handed over; external TLS sessions reconnect once).
`systemctl restart berth-dataplane` (or a crash) closes every forwarded connection; clients
reconnect within a few seconds. Do not restart it for maintenance. The installer starts it and
never restarts it. `--forwarder off` on the agent empties it (the rollback to HAProxy
envproxies); to go back by hand to an agent binary older than the dataplane, first run
`systemctl disable --now berth-dataplane`, `rm /etc/systemd/system/berth-dataplane.service` and
`systemctl daemon-reload` (`berth-agent.service` has `Wants=berth-dataplane.service`, which would
start a disabled unit again at boot, with a binary that has no dataplane). A node whose dataplane
does not answer shows a warning on the Nodes page.

### Rolling back to a version without the dataplane (v0.1.12)

An older panel never restarts the Redis proxies this version retired. Roll back in this order:

1. Add `--forwarder off` to `BERTH_AGENT_EXTRA_ARGS` on every node and restart `berth-agent`.
2. Wait until every replicated Redis runs its HAProxy proxies again. The panel queues a
   redeploy of each one within a few minutes; check its deployments.
3. On each node, run `systemctl disable --now berth-dataplane`,
   `rm /etc/systemd/system/berth-dataplane.service` and `systemctl daemon-reload`.
4. Downgrade the panel, then the agents.

Rolling the panel back first leaves each replicated Redis without a route or name until it is
redeployed by hand. The rollback runs HAProxy again (envproxies and Redis proxies), so each node
needs the pinned HAProxy image: node cleanup never removes it (under any name), but a node that never had it and
cannot reach Docker Hub needs it loaded first ("Deployment still uses HAProxy after an upgrade").

### Restarting Docker, and stopping a container by hand

After Docker restarts, is upgraded or crashes, Berth brings back what ran before: the agent starts
the node's Traefik, and the panel starts the service instances and says so on each deployment's
timeline. This takes a few seconds after Docker answers again (longer for a database that first has to
recover its data) and needs no action. Paused and sleeping services stay down.

A backup that was running fails with "interrupted". A scheduled one is tried again, up to three times in
all, ten minutes apart; start a manual one again yourself.

A container you stop yourself (`docker stop` or `podman stop`) stays down, also after a restart of
Docker, the agent or the panel:

- `berth-traefik`: every site on this node is unreachable until you run `docker start berth-traefik`.
- A service instance: the console shows "Stopped outside Berth". Start the container again or
  redeploy the service. To take a service down for longer, pause it in the console instead.

**Exception with Docker:** Berth can only notice your stop while `berth-agent` is running and
connected to Docker. If you stop the container while the agent is stopped (or just before you stop
Docker itself), the agent cannot tell who did it and starts the container again. Stop it
once more while the agent runs. To keep Traefik down in any case, change its restart policy:

```bash
sudo docker update --restart=no berth-traefik
```

Undo that with `--restart=unless-stopped` and start the container. Podman records your stop itself
and has no such exception.

### Upgrades and offline installation

- Release with memory reservations: team memory quotas count each service's reservation. It defaults to the whole limit, so nothing changes until you lower it. The order in which a node that is out of memory stops containers needs an upgraded agent and is set when a container is created. A container created before the upgrade is stopped **last**, after redeployed databases, so once the agents are upgraded **redeploy every service, databases included** (ARCHITECTURE "Memory reservations and OOM priority").
- Release with read URLs (`POSTGRES_READ_URL`, `MYSQL_READ_URL`, `REDIS_READ_URL`): the PostgreSQL and MySQL proxy scripts changed, so the **first deployment of every PostgreSQL and MySQL database after the upgrade replaces its proxies once**. Clients of those databases reconnect once when the old proxies drain, and an external port owned by a proxy refuses connections until the new one is healthy; schedule that deployment (see ARCHITECTURE §16b "Read entries"). Upgrade the panel first, then the agents; `--db-read-max-lag` (default 30s) sets when a lagging replica leaves the read entries. The Redis read port is served by the agent forwarder, or by the HAProxy proxies of a database that keeps them (without a lag threshold).
- Release with regional services, object storage clusters, database moves and the Podman forwarder (v0.2.1). Upgrade the panel first, then every agent; most features need a new agent and an older one keeps the old behaviour (no gateway, no regional cell, no read standby), which the console says per node.
  - **Podman nodes:** the agent forwarder starts after the agent upgrade (§7.5). Containers created before the upgrade keep the engine's DNS and count as legacy: **redeploy applications once** (and databases at their next deployment) to move them onto the forwarder. Until then a replicated Redis there keeps HAProxy.
  - **Applications that use object storage** get `BERTH_S3_INTERNAL_ENDPOINT`, and `BERTH_S3_READ_*` once a standby serves reads, only at a deployment: redeploy them once on nodes with the new agent. Until then they use the public endpoint and keep working.
  - **Regional KV and queues:** upgrade every agent before switching a project to `regional`. An older agent still receives the home cell and acts as in `single` mode.
  - **WAF:** the release archive now carries the `berth-waf` plugin, which `install.sh` (and the panel's self-update) verifies against `SHA256SUMS` and installs under `<data-dir>/plugins/bundled/<version>/`. A node without any plugin shows `rules_only` and still enforces custom rules and rate limits.
  - **Docker nodes with ufw:** the upgraded agent installs the `ACCEPT` rules itself; no change to ufw is needed.
- Release with a Redis memory limit (v0.5.29): new Redis and Valkey databases keep their data under about a third to a half of the container's memory (`REDIS_MAXMEMORY=auto`; less with gVisor) and refuse writes at the limit instead of being killed. Existing databases are not changed. On a node with gVisor, give an existing one a memory limit of at least twice its `used_memory` (`redis-cli INFO memory`) plus 76 MB, then add the variable `REDIS_MAXMEMORY=auto` and redeploy. Redis and MongoDB backups made by earlier versions can be restored with this one; upgrade the agents too, the Redis part is theirs.
- Release with managed Headscale: nothing to do. An existing Headscale keeps running as it is and stays yours until you hand it over (§8.4); the panel starts to show its state and to alert on it. Upgrade the control node's agent before handing it over.
- Panel updates use public R2, checked every 6 hours by default or manually. Upgrade the panel, then agents; verify completion and track offline nodes separately.
- Release with Traefik v3.8.3: an upgraded agent replaces its node's `berth-traefik` by itself, so there is no manual step. It downloads the image first, so allow each ingress node to reach Docker Hub. The node's ports 80/443 are closed for a few seconds during the swap; with one ingress node, upgrade in a quiet window. If the new container does not come up, the agent goes back to the previous image and logs `traefik upgrade: could not replace container`. If the download fails, the old Traefik keeps serving and the agent retries. Check with `sudo docker ps --filter name=berth-traefik` (`podman` on Podman nodes). A Traefik you run yourself (`--no-traefik`) is left alone.
- Optional WAF/MoeJS components use matching, separately signed artifacts. Ordinary applications do not need plugin dependencies.
- Rerun the same-version installer to repair installation; use the new version's script and `--version` to upgrade. Avoid accidental downgrades.
- For offline installation, prepare the matching tar.gz, `SHA256SUMS`, signature, and installer, then run `sudo sh install.sh --from-dir <directory> --require-signature`.
- Upgrade backups are not off-site disaster recovery. Follow [RECOVERY](RECOVERY.md) to retain a separate recovery key, verify archives, and test restores. Read [HANDOFF](HANDOFF.md) for planned control-plane migration.

### Recover panel access after a domain mistake

Retain SSH access. If a domain change prevents sign-in, first tunnel to the actual HTTP listener. To clear the panel domain, stop the panel on the control node and run:

```sh
sudo systemctl stop berth-panel
sudo -u berth /opt/berth/berth-panel --data-dir /var/lib/berth/panel --reset-panel-domain
sudo systemctl start berth-panel
```

Adjust paths for the actual installation. This clears the database's domain setting; also inspect the `--panel-url` fallback in installation arguments. If needed, use the same-version installer's `--domain ''` to clear its saved value. This does not change a loopback listener into a public one. Sign in through the SSH tunnel and repair configuration; do not delete SQLite, the master key, or the CA.

### Uninstall

Follow [UNINSTALL](UNINSTALL.md): remove each node from the panel first (drain, take offline, delete), uninstall worker and ingress nodes with [scripts/uninstall.sh](../scripts/uninstall.sh), and uninstall the control node last. The script is a dry run unless given `--yes`; `--keep-data` (the default) keeps data directories, configuration and volumes for a reinstall, `--purge` removes them. On the control node `--purge` also removes the Headscale container, the old version kept after an upgrade (`berth-headscale-prev`), its data, configuration and backups (`/var/lib/berth/headscale-backups`): nodes still in the mesh lose its control plane for good, and the script warns about it in the dry run too. A Headscale container it does not recognise is left alone together with its data. Back up first ([RECOVERY](RECOVERY.md)). DNS records and provider tokens are removed at the provider by hand.

## 12. Troubleshooting

| Symptom | Check first | Next step |
|---|---|---|
| Installer reports a port conflict | `ss -lntup`, existing Docker ingress | Identify its owner; plan migration or self-managed Traefik instead of killing a process |
| Berth memory looks high on an idle node | The node memory breakdown, `RssAnon` of `berth-panel` / `berth-agent` in `/proc/<pid>/status` | Compare with the baseline in [IDLE-FOOTPRINT.md](IDLE-FOOTPRINT.md); profile with `--pprof`; tune `GOMEMLIMIT` / `GOGC` in the unit's environment file |
| Panel DNS check fails | A/AAAA, CDN proxy, online ingress, public IP | Correct DNS or the node address and check again |
| Preview DNS resolves but TLS fails | Actual hostname hierarchy, SANs, each ingress certificate | Request the organization-level wildcard; a parent wildcard is insufficient |
| Provider test succeeds but issuance fails | TXT write permissions, zone/CNAME delegation, propagation, ACME errors | Fix permissions; wait for backoff or retry the failed request |
| New organization's previews fail | Organization wildcard DNS | Add its ingress records; automatic certificate issuance does not create A records |
| `/install.sh` returns 503 | Effective panel URL is HTTPS; agent download artifacts available | Complete the panel domain switch and check release files |
| Online node, but cross-node 502/503 | Backend IP still loopback, mesh ACL, backend port, health | Test ingress-to-backend connectivity, then redeploy the test service |
| Panel/preview sign-in fails on secondary ingress | Panel HTTP bound only to `127.0.0.1` | Use a reachable private listener with restricted firewall access |
| Agent cannot connect to new domain | `:7001`, DNS-only mode, endpoint SANs, older-agent support | Keep the old address; repair and verify the new connection per node |
| Node offline after closing public 7001 | Its control path was still `public`, or the reconnect was never confirmed | Reopen 7001 for that node's source IP, wait for `mesh` on the nodes page, confirm a reconnect, then close again |
| Node stays `public` with a switch error | The reason on the nodes page: control node not a tailscale peer, ACL/route timeout, certificate not covering the mesh address | Join the panel host to the mesh, let the mesh sync push the policy, wait for the panel to reissue its certificate (automatic), then wait for the next probe |
| Node public domain has no website | Node role, presence of an HTTP router | The field is not a website; test database TCP or a real service domain |
| Containers run after a reboot but nothing reaches them | `docker inspect -f '{{json .NetworkSettings.Networks}}' <container>` prints `{}`; Docker 29.0 to 29.9 | Berth reconnects them when the agent connects (see the deployment timeline); upgrade Docker to 29.10.0 or later |
| Mesh never becomes ready | tailscaled, TUN, Headscale API key/ACL, TLS | Inspect panel/agent logs; do not bypass mesh readiness to force scheduling |
| DERP only, low throughput | UDP 41641, STUN, NAT, cloud security groups | Repair direct connections and measure; changing a domain alone will not help |
| Image/build download fails | Failing registry, DNS, architecture, trust chain, authorization | Follow §13 separately for Docker, BuildKit, and GitHub downloads |
| Saved database external settings, but connection fails | Effective state, port, node DNS, CIDR, certificate hosts | Test each layer with a real client; saved configuration does not prove connectivity |
| HTTP metrics remain empty | Public HTTP domain, agent version, scrape, real requests | Wait for the first minute and inspect ingress metrics; absence on databases/internal services is expected |
| A database deployment still uses or pulls HAProxy after an upgrade | The deployment's event naming the node and the cause | See "Deployment still uses HAProxy after an upgrade" below |
| Podman node: service names do not resolve in a container, or its Redis keeps HAProxy | `podman exec <ctr> cat /etc/resolv.conf`, `ip -4 addr show dev berth-vip`, `ss -lunp 'sport = :53'` | See "Forwarder on Podman nodes" below |
| Containers on a ufw or firewalld node time out on KV, queues, config or the S3 gateway (ports 7300–7306) | Agent version; `iptables -S BERTH-ISO-IN \| grep 'dport 73'` lists `-j ACCEPT` for each bridge | Upgrade the agent (older ones wrote `RETURN`, which the host's drop policy then dropped); do not open the ports to the network |
| Database multi-ingress node never becomes ready, or clients cannot connect through it | The node's state and reason in the database's external-access page; `ss -ltn` for the port; the host firewall | Open the external port on that node's firewall (§2, §7.5); a node with an agent without the forwarder is `agent_too_old`; DNS follows readiness within seconds, a client keeps an old address for the 60 s TTL |
| A PostgreSQL or MySQL primary's node is gone and writes hang or fail | The database page's members card, `GET .../database/promotion` (`blockers`) | Not automatic. After `--offline-grace`, an owner promotes a replica; see [RECOVERY](RECOVERY.md) §5a. Redis, libSQL and MongoDB recover by themselves |
| A PostgreSQL deployment fails with "open transactions would have made every query behind its proxies wait" | The database name, phase and age in the error; which service keeps that transaction open (a lease or an advisory lock is usually one) | Nothing was paused or restarted. Pause that service on its settings page so it stops by itself and releases the transaction, deploy the database, then resume the service. Do not end its connection on the server: it may be protecting work in progress. See ARCHITECTURE §16b "Before a pause" |
| A node came back and its old database primary refuses writes | The service timeline: the fence and the queued copy | Expected: the old primary is fenced and copied again from the new one; wait for the deployment the panel queued |
| Object storage cluster returns 503 or shows `no_quorum` | The storage page's member list and the `storage_*` alerts | A majority of members must be live. Bring the nodes back, or replace a member whose node is gone for good; writes that landed during a leader election get one 503 and the SDK retries |
| A public bucket domain serves an old object | The bucket's cache setting; `X-Berth-Cache` on the response | An overwrite or delete is not purged by itself: wait for TTL plus stale-while-revalidate, or purge the prefix from the storage page; see [EDGE-CACHE](EDGE-CACHE.md) |
| A regional queue message never arrives | The queue page's cells: backlog and consumer per region | A message sent with `region` is received only by consumers running in that region; start one there, or send without `region` |
| City headers (`X-Berth-Client-City`) are absent | Platform geo setting `city`, the node's geo status (`city`, `city_database`), the node's log for `GeoIP city database download failed` | The City Lite download (about 130 MB) is a second download that retries with backoff; the country header does not depend on it. See [GEO-ROUTING](GEO-ROUTING.md) |
| A WAF node reports `rules_only` | The platform WAF page's node state and reason | No plugin could be staged: use a release that bundles `berth-waf` or a signed release for the panel's version; custom rules and rate limits still work meanwhile |
| A user is locked out by two-factor sign-in | Their recovery codes; the audit log | They sign in with a recovery code (each works once). A platform admin can turn it off for them (`DELETE /platform/accounts/users/{user}/two-factor`, step-up) |
| A container is killed (`container.oom`) soon after start with a volume and a memory limit near 1 GiB, and `free` inside shows more memory used than the limit | The service's memory limit; whether the app maps large files (LMDB: Meilisearch and apps that bundle it) | Raise the memory limit (3 GiB for Meilisearch); see "Known gVisor behaviours" below |
| A .NET app fails at start with `NetworkInformationException (95)` / `NetworkChange.CreateSocket` on a Docker node | The node's engine (Docker, not Podman) | Turn off the app's network-change detection (Jellyfin: `JELLYFIN_DetectNetworkChange=false`); see "Known gVisor behaviours" below |
| OpenSearch logs `FSService IoStats Or DeviceStats are Missing` every few seconds | The node runs gVisor (no `/proc/diskstats`) | Harmless; it cannot be hidden. See "Known gVisor behaviours" below |
| OpenSearch or Elasticsearch on a volume is killed (`container.oom`) or shows inflated memory | Whether `node.store.allow_mmap=false` is set | Add the variable `node.store.allow_mmap=false`; see "Known gVisor behaviours" below |

### Known gVisor behaviours

Services run under gVisor (`runsc`) when the node has it. Five behaviours differ from a plain Docker host:

- **Memory-mapped files on a volume count against the memory limit in full.** The first access to a mapped file on a volume is charged for the whole mapping, not the touched pages, so databases that map large files (LMDB: Meilisearch and apps that bundle it; to a lesser degree Qdrant in on-disk mode and ClickHouse) need a larger memory limit than on plain Docker, and `free` inside the container shows inflated numbers. Meilisearch on a volume is killed at 1 GiB when idle and at 2 GiB while indexing, and runs at 3 GiB; give it 3 GiB. Why the host charges that much memory is not fully understood; the node's memory is the budget, so place one such service per small node.
- **Docker nodes cannot deliver network-change notifications.** A netlink route socket cannot subscribe on Docker nodes (Podman nodes can), which breaks .NET `NetworkChange`. Jellyfin: set `JELLYFIN_DetectNetworkChange=false`.
- **ClickHouse 26.3** needs the setting `skip_binary_checksum_checks`.
- **OpenSearch logs `FSService IoStats Or DeviceStats are Missing`** (a WARN with a `ValidationException` stack trace) every few seconds, because the sandbox has no `/proc/diskstats`. It is harmless and cannot be hidden.
- **OpenSearch and Elasticsearch on a volume** should set `node.store.allow_mmap=false`, because they map index files and gVisor charges those in full (first item). The name contains dots; variables accept dots and dashes.

### Deployment still uses HAProxy after an upgrade

After every node runs the forwarder (v0.1.13 or later) and the services were redeployed, a
replicated Redis/Valkey should run without HAProxy proxies, its external TLS port served by the
node's dataplane, and no node should need `haproxy:3.4.7-alpine@sha256:2caaf8b1…`. HAProxy is
only the rollback path (`--forwarder off`, an older agent binary). If a deployment still starts,
keeps or pulls HAProxy, its timeline says why in one event:

- `The database starts|keeps its HAProxy proxies (…) instead of the agents' forwarders: node X
  runs container(s) of this environment created before the agent resolver, …: service "app",
  job run run_…` — those containers were created before the upgrade (or while the forwarder was
  off) and still resolve the Redis name through HAProxy. Redeploy each named service; a named job
  run finishes or is restarted. Other databases' members and poolers (PgBouncer, ProxySQL) never
  count. A container of an instance "that the panel does not know" is a leftover: remove it on
  that node (`docker rm -f <id>`).
- Hidden managed S3/Valkey services migrate through the forwarder maintenance pass, using their
  live image and existing data volumes. Once their nodes report a working forwarder, allow a
  maintenance interval (30 seconds) plus the deployment's startup/drain time. A failed or
  cancelled managed migration is not retried automatically; investigate that deployment rather
  than repeatedly restarting its data service. A normal business worker still needs its own
  redeploy, and an old draining worker continues to count until its container exits.
- `… the agent on node X does not forward databases itself (<reason>)` — that agent's forwarder is
  off; the reason is the agent's own (not root, `--forwarder off`, the VIP range `198.18.0.0/15`
  is taken by a TUN proxy's fake-IP range — pass another `--vip-range`, the dataplane did not
  answer, port 53 held by a wildcard resolver). Fix it and restart `berth-agent`.
- `… cannot serve the database's external TLS port itself` — upgrade that node's agent.
- `the decision is still pending: node X has not reported its containers yet` / `is not
  connected` / `the dataplane on node X is not answering` — the deployment waited 25 s; deploy
  again once the node is online and its dataplane answers (`journalctl -u berth-dataplane`).

To see the legacy containers on a node yourself:

```sh
docker ps --filter label=berth.managed=1 \
  --format '{{.ID}} {{.Names}} instance={{.Label "berth.instance"}} job={{.Label "berth.job"}} resolver={{.Label "berth.resolver"}} system={{.Label "berth.system"}}'
```

Running rows with an `instance` or `job`, a `resolver` other than `agent-search` and an empty
`system` are legacy. This includes the earlier `agent` resolver policy, which could cache
Docker's HAProxy alias for 600 seconds. Redeploy consumers with the new resolver policy before
retiring the database proxies. A new consumer searches `agent.berth.internal` first and reaches
the stable VIP while the old aliases are still present. Use resolver-relative names for DNS
diagnostics (`nslookup redis`), or query the bridge gateway directly for absolute short names.

### Forwarder on Podman nodes

A Podman node's containers resolve through aardvark-dns at their network's gateway, which hands
every name it does not know to the agent's DNS on the network's own address (a `/32` on
`berth-vip`, from `--vip-range`). Check, in this order:

1. The node reports the forwarder: the node's page (or `journalctl -u berth-agent | grep
   forwarder`) says `agent forwarder on`, or the reason it is off (not root, `--vip-range` taken
   by a host network, dataplane not answering, port 53 held by a wildcard resolver). Fix it and
   restart `berth-agent`.
2. `ip -4 addr show dev berth-vip` lists one address per environment network besides the
   services' virtual IPs, and `ss -lunp 'sport = :53'` shows `berth-dataplane` on those
   addresses and aardvark-dns on the gateways (`10.89.x.1`). A DNS address missing there means
   the network is not on the node yet, or the agent could not add it (see its log).
3. In the container: `cat /etc/resolv.conf` names the gateway and `search agent.berth.internal`
   with `ndots:15`; `podman inspect <ctr> --format '{{.HostConfig.Dns}} {{index .Config.Labels
   "berth.resolver"}}'` shows the network's DNS address first and `agent-search`. A container
   without that label was created before the agent was updated or while the forwarder was off:
   redeploy it. Resolver-relative names work (`nslookup redis`); from the host,
   `dig @<the network's DNS address> redis.<env>.berth.internal` also answers.
4. `iptables -S BERTH-ISO-IN | grep 'dport 53'` lists, per environment gateway, an `ACCEPT` from
   its own bridge followed by a `DROP`; no rule names a DNS address, and `-d 198.18.0.0/15 -j
   DROP` stands before them.
5. Public names fail only: the agent's DNS relays them to the host's resolvers
   (`/etc/resolv.conf`, else `/run/systemd/resolve/resolv.conf`); with systemd-resolved,
   `resolvectl status` must show an upstream. While the dataplane is down aardvark-dns falls back
   to the host's resolvers after its timeout, so only Berth names fail.

To list legacy containers on a Podman node use `podman ps` with the same `--filter` and
`--format` as below.

**A node that cannot reach Docker Hub.** The agent uses Berth's pinned proxy images
(`haproxy`, `edoburu/pgbouncer`, `proxysql/proxysql`, pinned by digest) from the node's own
store without asking the registry: under their own reference, pulled through a mirror (same
digest, other name), or loaded with `docker load` (under any name, even a plain tag). Only a
copy built for the node's architecture counts, and node cleanup keeps it. To load one by hand,
on a machine that can pull it (the node's architecture):

```sh
docker pull --platform linux/amd64 haproxy:3.4.7-alpine@sha256:2caaf8b1a1ef67f3f1ea9b721f2821675d3ba4500fb518e23884fecb93e8dbaa
docker tag haproxy:3.4.7-alpine@sha256:2caaf8b1a1ef67f3f1ea9b721f2821675d3ba4500fb518e23884fecb93e8dbaa haproxy:3.4.7-alpine
docker save --platform linux/amd64 haproxy:3.4.7-alpine -o haproxy.tar   # older Docker: no --platform
scp haproxy.tar node:/tmp/ && ssh node docker load -i /tmp/haproxy.tar
```

Agents before this fix always ask the registry for a digest reference (Docker does too, even when
the image is present), so on those only registry access helps: a trusted `registry-mirrors`
entry in `/etc/docker/daemon.json` or an HTTPS proxy for dockerd (§13). When an image still
cannot be obtained on one node, a database deployment keeps the proxy already running there (or,
if there is none, serves that node's clients through the other nodes' proxies) and says so in a
warning event; it fails when no proxy would be left at all, and when a PgBouncer there would keep
a pooling mode other than the one configured.

**PgBouncer and ProxySQL created before the upgrade.** They are replaced once, at their
database's next deployment (`… is replaced (it was created before the agent resolver …)`): the new
pooler starts first, the old one is paused so running queries finish (PgBouncer with transaction
pooling, ProxySQL; a session-pooling PgBouncer is not paused, its sessions end at the stop), then
stopped; its idle client connections reconnect once. After that, and once every service of the environment was
redeployed, the node retires the environment's HAProxy envproxy (15 s after its last legacy
container goes).

## 13. Restricted download environments

Verify each server separately; a download working on your laptop does not prove it works on the node. Retain HTTPS and digest/signature verification. A one-time speed test or third-party mirror is not a long-term availability guarantee.

- **Docker Hub:** merge trusted HTTPS `registry-mirrors` into `/etc/docker/daemon.json`, preserving `runtimes.runsc`, logging, and other settings. Reload Docker, inspect `docker info`, and pull an image. Berth passes this configuration to its separate BuildKit instance; changes apply after an idle rebuild of that instance.
- **GHCR through Docker:** registry hosts for Docker's containerd image store are different from Hub mirrors. First confirm the relevant snapshotter in `docker info -f '{{ .DriverStatus }}'`. Configure `/etc/docker/certs.d/ghcr.io/hosts.toml` only when supported by the installed Docker version. Give ordinary public mirrors only `pull` capability and keep `skip_verify = false`; tag resolution may still need official GHCR. Do not switch an existing image store just for this.
- **GHCR through BuildKit:** the separate BuildKit does not read the host's registry hosts file. An administrator can set agent environment `BERTH_BUILDKIT_GHCR_MIRRORS=https://<trusted-mirror>`, with multiple sources separated by commas. This grants pull/resolve semantics, so trust only services that return correct content for tags. Repository credentials for another host are not forwarded to the mirror.
- **Public GitHub Releases used by mise:** set agent `BERTH_GITHUB_RELEASE_MIRROR` if needed. It affects only pinned public artifacts, not Git clones, private repositories, or Berth's R2 updates.

These settings belong to the **agent process**, not project build variables. Persist them with a systemd drop-in, run daemon-reload, restart the agent when no build is active, and verify a real build. If a mirror fails, remove only the configuration you added, reload, and return to official sources while preserving other settings.

## 14. Implementation references and further reading

- Control-node installation options and behavior: [scripts/install.sh](../scripts/install.sh).
- New-node installer: [install.sh.tmpl](../internal/panel/install/install.sh.tmpl).
- Uninstalling: [UNINSTALL](UNINSTALL.md) and [scripts/uninstall.sh](../scripts/uninstall.sh).
- Domain generation and existing domains: [domains.go](../internal/panel/api/domains.go).
- Headscale/registry flags: [multinode.go](../cmd/berth-panel/multinode.go); SNI and HTTP backends: [eastwest.go](../cmd/berth-panel/eastwest.go).
- Platform/organization certificates and sharing: [PROJECT-HTTPS](PROJECT-HTTPS.md); interfaces and permissions: [API](API.md).
- Actual CLI commands: [CLI README](../cli/README.md) and `berth help <group>`.
- DNS wildcard/proxy behavior: [Cloudflare wildcard DNS](https://developers.cloudflare.com/dns/manage-dns-records/reference/wildcard-dns-records/), [Proxy status](https://developers.cloudflare.com/dns/proxy-status/).

Commands and configuration entry points have been checked against the source. Deployment acceptance still requires the target Linux servers, real DNS zones, ACME, GitHub, and networking. Documentation examples and a local mock do not establish a successful deployment.

## Application deployment metadata

Environment type, deployment ID, Git SHA, PR number, and public/production URLs are injected automatically. See [Deployment variables](DEPLOYMENT-VARIABLES.md). Upgrade agents before the panel for this feature; existing containers receive the new variables on redeployment.


Optional geographic routing: configure node regions, prepare ingress data, then opt services in. See the [operator guide](GEO-ROUTING.md). DNS/CDN entry selection remains operator-managed.

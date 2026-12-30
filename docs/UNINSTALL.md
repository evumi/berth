# Uninstalling Berth

**English** | [简体中文](UNINSTALL.zh-CN.md)

This guide removes Berth from Linux servers: worker and ingress nodes first, the control node
(the panel host) last. Every path, unit, container label, chain and interface below comes from
the installers ([scripts/install.sh](../scripts/install.sh),
[install.sh.tmpl](../internal/panel/install/install.sh.tmpl),
[gvisor.sh](../internal/panel/install/gvisor.sh)) and the agent (`internal/agent`). Adjust paths if
you installed with `--data-dir`.

[scripts/uninstall.sh](../scripts/uninstall.sh) does the per-server steps of sections 4 to 9. It
is a **dry run unless you pass `--yes`**, so run it once without `--yes` and read what it would do.

## 1. Choose a mode

| | `--keep-data` (default) | `--purge` |
|---|---|---|
| systemd units, binaries | removed | removed |
| Berth containers (apps, databases, Traefik, registry, BuildKit) and `bth-*` networks | removed | removed |
| `BERTH-*` iptables chains, `berth-vip` interface | removed | removed |
| Docker volumes (application, database, registry, BuildKit state) | **kept** | deleted |
| Images Berth built (`berth.org` label) | kept | deleted (only when no container uses them) |
| `/var/lib/berth` (panel database, master key, CA, node identity), `/etc/berth` | **kept** | deleted, except the `/etc/berth/recovery/` directory and `recovery-exports/` |
| gVisor and the `runsc` entry in `/etc/docker/daemon.json` | kept | removed when Berth installed gVisor (`--keep-runtime` keeps them) |
| Registry CA in `/etc/docker/certs.d` | kept | removed |
| Mesh login (`tailscale` against Berth's Headscale) | kept | `tailscale logout`, only while tailscale uses the login server the agent recorded (`--keep-mesh` skips it) |
| `berth-headscale` container, the old version an upgrade kept (`berth-headscale-prev`), their directories and backups | kept | removed; other nodes still in the mesh lose its control plane |
| `berth` user | kept | removed when it is the installer's system user |

Keep data to reinstall on the same machine: run the installer again (the same `--data-dir`), then
redeploy the services. Their named volumes are reattached, because volume names are derived from
the organization, service and environment IDs. Purge to leave nothing behind.

Neither mode removes Docker, the Tailscale client, images Berth pulled but did not build
(Traefik, `registry:2`, BuildKit, HAProxy, application images), your DNS records, or anything at
your DNS or object-storage provider. Neither mode restarts Docker.

## 2. Back up first

A purge cannot be undone. Before it:

- Control plane: create and verify an archive as described in [RECOVERY.md](RECOVERY.md)
  (`berth-panel backup` with a recovery key stored outside the panel's data directory). The
  archive holds the database, `master.key`, the CA and ACME state; it does **not** hold application
  volumes, managed databases, project Valkey data, registry blobs, the Headscale database or
  `/etc/berth`.
- Managed databases: take a backup from the database's page, or dump it with the database's own
  tool, and copy it off the server.
- Application volumes: copy each `berth-...` volume you need, for example with
  `docker run --rm -v <volume>:/data:ro -v "$PWD":/out busybox tar -C /data -czf /out/<volume>.tgz .`
  on the node that holds it (`docker volume ls`).
- `/etc/berth/panel.env`, `/etc/berth/install.env` and `/etc/berth/headscale/`, if you want to keep
  the settings.

The script never deletes `/etc/berth/recovery` (the recovery key) or
`/var/lib/berth/recovery-exports` (local archives). Copy them off the host, then delete them by
hand.

## 3. Remove each node from the panel

Do this for every worker or ingress node before touching the machine, while the panel still
runs. Nodes are platform-wide: you need platform admin rights. On the **Nodes** page, use the
node's actions menu, or the CLI:

1. **Drain** (`berth node drain --node <node id>`, `POST /nodes/{node}/drain`): cordons the node so nothing
   new lands there and moves its stateless services to other nodes. Services with volumes on the
   node, or with a database external port there, stay and are listed as blocked.
2. **Take offline** (`berth node offline --node <node id> --confirm <exact name>`,
   `POST /nodes/{node}/offline`) when blocked services remain: it also moves supported stateful
   volumes and writes a move report. Wait until the report shows no failure. It refuses to remove
   the last worker or the last connected ingress.
3. **Delete** (`berth node remove --node <node id>`, `DELETE /nodes/{node}`): while the node is still
   connected, the panel stops its containers, marks its instances stopped (out of the routes),
   releases its external ports and pins, drops its cleanup queue, **revokes its certificate**,
   **removes it from Headscale** and queues a redeploy of every service that ran there. Data
   volumes on the machine are not touched; a service with volumes starts on new, empty volumes
   elsewhere (with a warning). That is why step 2 comes first.

An ingress node also appears in DNS: remove its IP from the wildcard and panel A records (section
10) before deleting it, so visitors are not sent to a machine that is going away.

The panel does not remove anything else from the machine. The rest is sections 4 to 9.

## 4. Uninstall a worker or ingress node

Copy the script to the node from a checkout of this repository, or download it at the release
tag you run (`https://raw.githubusercontent.com/evumi/berth/vX.Y.Z/scripts/uninstall.sh`), and
read it. Then:

```sh
sudo bash uninstall.sh              # dry run: lists every action of --keep-data
sudo bash uninstall.sh --purge      # dry run of the full purge
sudo bash uninstall.sh --purge --yes
```

The script finds the agent's data directory from `berth-dataplane.service`, `agent.env` or
`berth-agent.service` (`--agent-data-dir` overrides it). It refuses to run with `--yes` as a
non-root user or on a non-Linux host, and it ends with "No Berth installation was found" on a
machine that has none of the resources below.

## 5. Uninstall the control node last

Uninstall the panel host only after every other node is removed (section 3): agents of nodes that
are still enrolled lose their panel and keep retrying. On the control node, the same script also
handles the panel and its local agent:

```sh
sudo bash uninstall.sh --purge          # dry run
sudo bash uninstall.sh --purge --yes
```

It reads the data directory from `/etc/berth/install.env` (`DATA_DIR`, default `/var/lib/berth`)
and the panel's `--data-dir` from `/etc/berth/panel.env`. If the panel was moved to this machine
(RECOVERY.md "4a"), a `<panel data>-standby` directory may exist too; the purge removes it.

`sudo sh install.sh --uninstall [--purge --yes]` (the control-node installer) still works. It
removes the units, Traefik, the binaries and, with `--purge`, labelled containers, networks and
volumes, data and config. It does not remove the iptables chains, `berth-vip`, unlabelled
service volumes, the registry CA in `certs.d` or the mesh login, and it applies without a dry
run. Prefer `uninstall.sh`.

## 6. What the script removes, step by step

To do it by hand, follow the same order: stop the agent before removing what it manages, or it
recreates it.

### 6.1 systemd units

| Unit | Written by | File |
|---|---|---|
| `berth-agent.service` | both installers | `/etc/systemd/system/berth-agent.service` |
| `berth-dataplane.service` | both installers, or the agent itself | `/etc/systemd/system/berth-dataplane.service` |
| `berth-panel.service` | control-node installer, or `berth-panel move-in` | `/etc/systemd/system/berth-panel.service` |
| `berth-panel-move-in.service` | agent, transient (`systemd-run`) during a panel move | none |
| `docker.service` (a drop-in) | agent, on mesh nodes | `/etc/systemd/system/docker.service.d/60-berth-mesh.conf` |

On mesh nodes the agent also writes `/etc/sysctl.d/60-berth-mesh.conf`
(`net.ipv4.ip_nonlocal_bind = 1`). The script removes both files; the running kernel keeps the
setting until the next reboot.

```sh
sudo systemctl stop berth-panel-move-in     # transient: stop only, it cannot be disabled
sudo systemctl disable --now berth-agent
sudo systemctl disable --now berth-dataplane
sudo systemctl disable --now berth-panel    # control node only
sudo rm -f /etc/systemd/system/berth-{agent,dataplane,panel}.service
sudo rm -rf /etc/systemd/system/berth-{agent,dataplane,panel}.service.d   # your drop-ins, if any
sudo systemctl daemon-reload
```

`berth-agent.service` has `Wants=berth-dataplane.service`: remove both unit files, or a disabled
dataplane starts again at boot.

### 6.2 Containers, networks, volumes and images by label

Berth labels everything it creates; select by label, never by image:

| Label | On |
|---|---|
| `berth.managed=1` | application, job, database and env proxy containers; app networks |
| `berth.buildkit` | per-organization `berth-buildkit-*` daemons, their networks and state volumes |
| `berth.system` | `traefik` (`berth-traefik`), `registry` (`berth-registry` and the `berth-registry-data` volume), `volume-helper` containers and image |
| `berth.volume-transfer` | volumes created by a volume move |
| `berth.org` | images the builder produced |

App networks are named `berth-<id>` and their Linux bridges `bth-<11 hex>`. Service volumes carry
**no label**: they are named `berth-<org id>-<service id>-<env id>-<name>`, for example
`berth-org_abc...-svc_def...-env_ghi...-data`.

```sh
for f in label=berth.managed=1 label=berth.buildkit label=berth.system; do
  docker ps -aq --filter "$f"; done | sort -u      # review, then: docker rm -f <id>...
docker network ls --filter label=berth.managed=1    # list the other labels separately
docker volume ls --filter label=berth.managed=1     # the other labels separately; service volumes:
docker volume ls -q | grep -E '^berth-[a-z]+_[a-z0-9]{1,64}-[a-z]+_[a-z0-9]{1,64}(_[a-z0-9]{1,64})?-[a-z]+_[a-z0-9]{1,64}(_[a-z0-9]{1,64})?-.+$'
docker image ls --filter label=berth.org
```

Multiple `--filter label=` options on one Docker command must all match, so run one command per
label. Remove containers first, then networks, then (purge) volumes and images.

The Headscale container (DEPLOYMENT.md 8.3), and `berth-headscale-prev`, the old version an upgrade
keeps for a rollback, are removed with `--purge` only. The script recognises them by the label
`berth.headscale` (Berth manages it) or `berth.panel-move` (a panel move created it), or by an
official Headscale image under those names. It reads another container name from
`BERTH_HEADSCALE_CONTAINER` or `--headscale-container` in `/etc/berth/panel.env`; a container with
another name and no label must also mount `/var/lib/berth/headscale` or `/etc/berth/headscale`, so
a Headscale of your own is left alone. When any of these containers is left alone, cannot be
removed, or the engine does not answer, the Headscale directories stay too and the script says so.

Pulled images stay. Remove the ones you no longer want yourself, for example
`docker image rm traefik:v3.8.3 registry:2`, or `docker image prune -a` if nothing else on the host
needs its images. The purge removes a Berth image with several tags tag by tag, then by ID.

The installers' gVisor check pulls `busybox:1.37` and creates a `berth-gvisor-<tmp>` network that
it removes afterwards. An interrupted install can leave the network behind. It has no label, so
the script lists it and leaves it: `docker network ls | grep berth-gvisor-`, then
`docker network rm <name>`. Remove `busybox:1.37` too if nothing else uses it.

### 6.3 iptables chains and jumps

The agent's east-west isolation (`internal/agent/eastwest`) owns these chains, for IPv4
(`iptables`) and IPv6 (`ip6tables`):

| Table | Chain | Jumped to from |
|---|---|---|
| filter | `BERTH-ISOLATION` | `DOCKER-USER` |
| filter | `BERTH-ISOLATION-INPUT` | `INPUT` |
| filter | `BERTH-EXTERNAL` | `DOCKER-USER` |
| filter | `BERTH-EXTERNAL-INPUT` | `INPUT` |
| filter | `BERTH-ISO-FWD`, `BERTH-ISO-IN` | the two isolation chains |
| nat (IPv4) | `BERTH-VIP-DNAT` | `PREROUTING` (first rule) |

```sh
sudo iptables -S | grep BERTH; sudo iptables -t nat -S | grep BERTH; sudo ip6tables -S | grep BERTH
sudo iptables -D DOCKER-USER -j BERTH-ISOLATION        # each jump, as often as it is listed
sudo iptables -D INPUT -j BERTH-ISOLATION-INPUT
sudo iptables -D DOCKER-USER -j BERTH-EXTERNAL
sudo iptables -D INPUT -j BERTH-EXTERNAL-INPUT
sudo iptables -t nat -D PREROUTING -j BERTH-VIP-DNAT
sudo iptables -F BERTH-ISOLATION; sudo iptables -X BERTH-ISOLATION   # flush all, then delete all
```

Repeat for `ip6tables` (no nat chain). Flush every chain before deleting any, since one jumps to
another. Berth never edits a firewall such as `ufw`, `firewalld` or a cloud security group; close
the ports you opened for it (7000, 7001, 80/443, UDP 41641, UDP 3478, database external ports)
yourself.

### 6.4 The `berth-vip` interface and the WAF cgroup

The agent keeps the forwarder's virtual IPs (default range from `--vip-range`) on a dummy
interface:

```sh
ip -d link show berth-vip          # "dummy"
sudo ip link delete berth-vip
sudo rmdir /sys/fs/cgroup/berth-waf 2>/dev/null   # created when the optional WAF ran
```

### 6.5 gVisor and `daemon.json` (purge)

The installers register gVisor as the Docker runtime `runsc` through
`berth-agent setup-runtime`, which merges it into `/etc/docker/daemon.json` and keeps the previous
file as `/etc/docker/daemon.json.bak`. The purge removes the entry only when Berth installed gVisor:
`/etc/berth/install.env` says `GVISOR_SOURCE=apt` or `binary`, `/usr/local/lib/gvisor/` exists, or
`/usr/local/bin/runsc` links into it. A `runsc` you set up yourself is left alone, and so is
everything when Docker cannot be queried. It runs while the agent binary still exists, reloads
Docker, then checks that `docker info` no longer lists `runsc`:

```sh
sudo /usr/local/bin/berth-agent setup-runtime --remove --name runsc   # --dry-run to preview
sudo systemctl reload docker      # SIGHUP: dockerd drops the runtime, containers keep running
```

The script refuses this step when a container that is not Berth's still uses `runsc`. Without the
agent binary, delete the `"runsc"` object under `"runtimes"` in `daemon.json` by hand (keep the
rest of the file), then reload.

**Do not restart Docker to apply this.** `systemctl restart docker` stops every container on the
host unless `"live-restore": true` is set in `daemon.json` (check with
`docker info --format '{{.LiveRestoreEnabled}}'`). A reload is enough for a runtime change, so
there is no reason to take that risk.

gVisor itself, as `gvisor.sh` installed it:

- binary install: `/usr/local/lib/gvisor/` plus the symlinks `/usr/local/bin/runsc` and
  `/usr/local/bin/containerd-shim-runsc-v1`. The purge removes them.
- apt install: package `runsc`, `/etc/apt/sources.list.d/gvisor.list` and
  `/usr/share/keyrings/gvisor-archive-keyring.gpg`. The purge removes them only on a control node
  whose `/etc/berth/install.env` says `GVISOR_SOURCE=apt`; on other nodes it cannot tell whether
  Berth added the repository, so remove it yourself (`sudo apt-get remove runsc`) if nothing else
  uses it.

### 6.6 Mesh: Tailscale and Headscale

The agent logs the machine in to the panel's Headscale (`tailscale up --login-server=...`) and
records that server as `login_server` in `<agent data>/mesh.json`. The purge runs
`tailscale logout` only when that file exists and tailscale's control server (`ControlURL` in
`tailscale debug prefs`) is the same URL, ignoring a trailing slash. A machine on a tailnet of
your own is left alone. The Tailscale
client was installed by you and stays installed; remove it with your package manager if you
no longer need it. Deleting the node in the panel (section 3) has already removed it from
Headscale.

On the control node, Headscale is a container you ran (DEPLOYMENT.md 8.3): `berth-headscale`,
`/etc/berth/headscale/` (config and TLS copy), `/var/lib/berth/headscale/` (its database and
keys) and `/etc/berth/headscale-api-key`. Upgrades add `/var/lib/berth/headscale-backups/` (copies
with the mesh's private keys) and `/var/lib/berth/headscale-ops/` (their state). The purge first
stops a running operation (`berth-headscale-op.service`), then removes all of them. Every other
node still in the mesh loses its control plane for good, so remove the nodes first (section 3);
the script warns before it starts, in the dry run too. Also remove by hand:

- the `127.0.0.1 mesh.example.com` line you added to `/etc/hosts` (one a panel move added is removed by `--purge`);
- the Certbot certificate and its renewal: `sudo certbot delete --cert-name berth-mesh`, and
  `/etc/berth/mesh-cloudflare.ini` (removed with `/etc/berth` by the purge).

If you used an existing Headscale instead, delete the Berth user and its nodes there:
`headscale nodes list`, `headscale nodes delete -i <id>`.

### 6.7 Registry CA (purge)

Nodes that pull from the panel registry trust the panel CA in
`/etc/docker/certs.d/<registry host:port>/ca.crt`. The purge deletes each `ca.crt` whose subject
is `CN = Berth panel CA`, and its directory when empty:

```sh
for f in /etc/docker/certs.d/*/ca.crt; do openssl x509 -noout -subject -in "$f"; done
```

### 6.8 Binaries

| Path | What |
|---|---|
| `/usr/local/bin/berth-agent`, `berth-agent.prev` | agent; `.prev` is kept by self-update and the installer |
| `/usr/local/bin/.berth-agent.new-*`, `berth-agent.berth-new` | interrupted updates |
| `/usr/local/bin/berth-builder`, `berth-builder.prev` | on-demand build helper; `.prev` is kept by self-update and the installer |
| `/usr/local/bin/.berth-builder.new-*`, `berth-builder.berth-new` | interrupted builder updates |
| `/opt/berth/berth-panel`, `berth-panel.prev`, `.berth-panel.new-*` | panel (control node) |
| `/usr/local/bin/berth-panel` | symlink to `/opt/berth/berth-panel` |

The optional WAF and MoeJS plugin binaries live in the agent's data directory
(`waf-runtime/`, `moe-runtime/`) and go with it.

### 6.9 Data and configuration (purge)

| Path | Contents | Required markers |
|---|---|---|
| `/var/lib/berth/panel` | `berth.db`, `master.key`, `ca/`, `acme/`, `gate/`, `registry/`, `agent-binaries/`, `updates/`, `backups/` | `berth.db` and `master.key` |
| `/var/lib/berth/agent` | `node.json` (identity and pinned CA), `mesh.json`, `traefik/dynamic/`, plugin runtimes, journals | `node.json` |
| `/var/lib/berth/headscale` | Headscale database and keys | `db.sqlite` and `noise_private.key` |
| `/var/lib/berth/headscale-backups`, `/var/lib/berth/headscale-ops` | copies from Headscale upgrades (with its private keys), state of those operations | none |
| `/etc/berth` | `install.env`, `panel.env`, `agent.env`, `headscale/`, `headscale-api-key` | none: every entry is deleted except the `recovery/` directory |

The script deletes a data directory only when it holds all of its markers, so a mistyped
`--data-dir` or `--agent-data-dir` is left alone. It also refuses a directory that holds
`recovery-exports/`, lies in `/etc/berth`, `/opt/berth`, `/root` or `/home`, or equals or contains
another data directory (for example a panel `--data-dir` of `/var/lib/berth` itself). For a
symlinked data directory it removes only the link and reports that the target was kept.
`--keep-data` never deletes any of these.

The purge also removes the `berth` user, but only when `getent passwd berth` shows the installer's
system user: home the panel data directory and a `nologin` or `false` shell. An account that
existed before is kept, with a warning.

## 7. The CLI

The `berth` CLI usually runs on your own computer, not on the servers, and the script does not
touch it. While the panel still runs:

```sh
berth logout                 # revokes the grant on the panel, then deletes local credentials
berth logout --local         # when the panel is already gone: deletes only the local file
```

Then remove the binary (`brew uninstall evumi/berth/cli`, or delete the `berth` file you put on
`PATH`) and its configuration directory, `berth/` under the OS user configuration directory, or
`$BERTH_CONFIG_DIR` / `--config-dir` if you set one:

| OS | Directory |
|---|---|
| Linux | `${XDG_CONFIG_HOME:-~/.config}/berth` |
| macOS | `~/Library/Application Support/berth` |
| Windows | `%AppData%\berth` |

It holds `config.json` (the default panel) and one `<sha256 of the panel URL>.json` credential
file per panel. Signed-in CLIs and MCP clients can also be revoked in the panel's account settings
before you remove it.

## 8. DNS records and certificates

Nothing at your DNS provider is deleted by the script. With a DNS provider configured, the panel
itself wrote these records through its API:

- **ACME DNS-01 challenges**: `_acme-challenge.<name>` TXT records, removed after each issuance;
  delete any leftovers.
- **Database external access**: A records `<label>.db.<base domain>` (TTL 60) for node domains.
- **Placement-aware hostnames** (`--placement-dns`): A records for generated names under the base
  domain, for example `web-production.team1.preview.example.com` (TTL 60). The panel tracks the
  names it created in the `generated_host_dns` setting and removes them when an organization is
  deselected; once the panel is gone, delete them at the provider.

The records you created yourself (DEPLOYMENT.md 1.1) stay until you delete them: the panel
domain, `*.<org>.<base domain>` wildcards, `mesh.example.com`, `derp.example.com`, node and agent
connection domains and custom application domains. Point custom domains elsewhere before the
panel goes away. Also remove the DNS provider API tokens you created for Berth at the provider.

Certificates: the panel's ACME account, platform and project certificates live in the panel data
directory (`acme/`) and are deleted with it. Let's Encrypt certificates expire on their own and
need no revocation unless a private key leaked. Database TLS material copied into containers
(`/etc/berth-tls`) is removed with the containers. The panel CA and node certificates are also in
the data directories; deleting a node in the panel revoked its certificate.

## 9. Verify nothing is left

On each server:

```sh
systemctl list-units --all 'berth*'; ls /etc/systemd/system | grep berth
ls -d /opt/berth /etc/berth /var/lib/berth /usr/local/bin/berth-* 2>/dev/null
for l in berth.managed berth.buildkit berth.system berth.volume-transfer; do
  docker ps -a --filter "label=$l"; docker network ls --filter "label=$l"; docker volume ls --filter "label=$l"; done
docker volume ls -q | grep '^berth-'
docker image ls --filter label=berth.org
ip link | grep -e berth-vip -e 'bth-'
sudo iptables-save | grep BERTH; sudo ip6tables-save | grep BERTH
grep -n runsc /etc/docker/daemon.json
ls /etc/docker/certs.d 2>/dev/null
tailscale status 2>/dev/null | head -n 3
getent passwd berth
sudo bash uninstall.sh --purge    # dry run: "No Berth installation was found" or "Nothing left to remove"
```

With `--keep-data`, the data directories, volumes and the items marked "kept" are expected to
remain. At the DNS provider, look up the names from section 8 (`dig +short <name>`) and delete
what still points at the old servers.

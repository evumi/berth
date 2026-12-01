---
nav: Podman engine and node storage
summary: Opt-in rootful Podman 6.0+ on worker and ingress nodes, agent flags, gVisor runsc registration, Docker differences, and system storage cleanup
---
# Podman engine and node storage

Docker Engine remains Berth's default container engine (and is still required on the control node). Worker and ingress nodes can opt in to **rootful Podman 6.0+** through Podman's Docker-compatible API (`internal/agent/engine`), and mixed Docker + Podman clusters work seamlessly because nodes communicate over the mesh, published ports, and the registry.

## Prerequisites {#prerequisites}

Both the node installer and `berth-agent` run strict preflight checks and refuse unsupported setups instead of silently falling back to Docker:

- **Podman 6.0 or newer** installed from your distribution's packages before running the installer. **Podman 5 is refused**: it does not keep Berth's networks apart from the node's other container networks the way Docker and Podman 6 do.
- **Rootful system service** (`podman.socket` listening on `/run/podman/podman.sock`). **Rootless Podman is refused**: Berth's east-west isolation rules, bridge gateway listeners, and container port publishing require bridges in the host network namespace.
- **cgroup v2** (unified cgroup hierarchy, required for memory, CPU, and PIDs limits).
- **`iptables` command** (the `iptables-nft` package works even when netavark uses the nftables driver).
- **`nft` command and `nft_fib_inet`**: the `nft` command and a kernel with the nftables `fib` expression for the `inet` family (`nft_fib_inet`), required by netavark to publish container ports (stock distribution kernels have it; some minimal or custom kernels do not).
- Standard node prerequisites (systemd, private networking / Tailscale for mesh mode). Docker does not need to be installed on a Podman node.

## Installing a Podman node {#install}

Take the join command from **Nodes → Add node** and add `--engine podman` (or set `BERTH_ENGINE=podman`):

```bash
curl -fsSLo /tmp/berth-node-install.sh https://berth.example.com/install.sh
sudo sh /tmp/berth-node-install.sh \
  --panel berth.example.com:7001 \
  --token '<one-time-join-token>' \
  --ca-sha256 '<panel-ca-sha256>' \
  --hostname node03 \
  --public-ip 203.0.113.30 \
  --engine podman
```

The installer verifies Podman 6.0+, rootful mode, cgroup v2, `iptables`, and `nft`/`nft_fib_inet`, enables `podman.socket` and `podman-restart.service` (required so containers with restart policies come back after a reboot), trusts the panel registry CA in `/etc/containers/certs.d`, installs and registers gVisor (`runsc`) unless `--no-gvisor` is passed, and configures `berth-agent.service` with `--container-engine podman`.

Verify the node after installation:

```bash
systemctl is-active podman.socket berth-agent berth-dataplane
systemctl is-enabled podman-restart.service
sudo journalctl -u berth-agent --since '10 minutes ago' --no-pager
```

## Agent flags and environment variables {#flags}

| Flag | Environment variable | Default | Notes |
|---|---|---|---|
| `--container-engine` | `BERTH_CONTAINER_ENGINE` | `docker` | `docker` or `podman` (rootful). Agent refuses to start if the socket is served by the other engine (`ErrMismatch`). |
| `--engine-socket` | `BERTH_ENGINE_SOCKET` | `DOCKER_HOST` / `/var/run/docker.sock` (Docker); `CONTAINER_HOST` / `unix:///run/podman/podman.sock` (Podman) | Accepts `unix:///path`, an absolute path, or `tcp://host:port`. |
| `--docker-certs-dir` | — | `/etc/docker/certs.d` (Docker); `/etc/containers/certs.d` (Podman) | Directory where the panel registry CA is trusted (`trust-registry` uses `--certs-dir`). |
| `--containers-conf-dir` | — | `/etc/containers/containers.conf.d` | Used by `berth-agent setup-runtime` on Podman to write/remove Berth's runtime drop-in. |

## gVisor (`runsc`) under Podman {#gvisor}

**Rootless Podman is not a substitute for gVisor.** Under either Docker or Podman, user containers run with `runsc` whenever the node has it installed, with no container engine socket, no host bind mounts, and no privileged mode.

- Instead of editing `containers.conf`, `berth-agent setup-runtime --container-engine podman --name runsc --path /usr/local/bin/runsc` writes a dedicated drop-in at `/etc/containers/containers.conf.d/50-berth-runtime-runsc.conf`.
- Loading the drop-in restarts `podman.service` (the API service only); running containers stay up under `conmon`.
- Because Podman 6.2's Docker-compatible create call ignores `HostConfig.Runtime` (fixed upstream after 6.2), the installer also runs `berth-podman-runsc.service`: a second rootful Podman API service with `runsc` as its default runtime listening on `unix:///run/berth/podman-runsc.sock` (override via `BERTH_RUNSC_SOCKET` in `/etc/berth/agent.env`). The agent creates gVisor containers through that socket (with SELinux labelling off via `label=disable`) and manages them through the main socket, advertising `runsc` only while both Berth's drop-in and that service answer with `runsc`.
- `--gvisor-only` detects an already-installed Podman node from `berth-agent.service` automatically.

## Differences from Docker nodes {#differences}

| Area | Docker | Rootful Podman |
|---|---|---|
| API socket | `/var/run/docker.sock` | `unix:///run/podman/podman.sock` (`podman.socket`); gVisor creation via `berth-podman-runsc.service` (`unix:///run/berth/podman-runsc.sock`) |
| Forwarded firewall hook | `filter` / `DOCKER-USER` | `mangle` / `FORWARD` (runs ahead of both iptables and nftables netavark rules) |
| Default bridge | `bridge` (`docker0`) | `podman` (`podman0`) |
| Registry CA trust | `/etc/docker/certs.d` | `/etc/containers/certs.d` |
| Container log driver | `json-file` (`max-size` × `max-file`) | `k8s-file` (combined `max-size` budget, truncated in place) |
| Bridge DNS | Embedded DNS at `127.0.0.11` | `aardvark-dns` on each bridge gateway, forwarding unknown/service names to agent dataplane DNS on `berth-vip` (`--vip-range`) |
| BuildKit (`buildkitd`) | Ordinary container (`buildctl dial-stdio`) | Same container, adding `SecurityOpt: ["unmask=ALL"]` (and `container_engine_t` on enforcing SELinux hosts) |
| East-west forwarder | Agent dataplane forwarder (default) | Runs on Podman nodes as on Docker (falls back to HAProxy env proxies with `db_forwarder_off_reason` if unavailable) |

## Limitations and switching engines {#limitations}

- **Control node requires Docker**: the panel's registry container and Headscale run on Docker; `scripts/install.sh` has no `--engine podman` flag.
- **No in-place engine switch**: the installer refuses to switch an installed node between Docker and Podman. To change engines, drain the node in the panel, remove it, run `scripts/uninstall.sh` (it reads the engine from `berth-agent.service`, or accepts `--engine podman`), and reinstall with the target `--engine`.
- **Unsupported setups are refused**: Podman older than 6.0, rootless Podman, and cgroup v1 hosts are refused.

## Node storage breakdown and safe cleanup {#storage}

Platform administrators can inspect per-node disk usage (images, build cache, logs, service volumes, and orphan volumes) and run safe cleanups from **System settings → Storage** or the CLI:

```bash
# Inspect storage across nodes (--fresh re-measures up to 15 s)
berth platform storage --fresh 1

# Dry-run before freeing unused images, build cache, logs, or temporary directories
berth platform storage-cleanup-preview
berth platform storage-cleanup
```

Orphan service volumes are never deleted by a general cleanup; verify and remove them explicitly with [platform storage-volume-preview](/docs/commands/platform-storage-volume-preview) and [platform storage-volume-delete](/docs/commands/platform-storage-volume-delete). See [platform storage](/docs/commands/platform-storage) and [platform storage-cleanup](/docs/commands/platform-storage-cleanup).

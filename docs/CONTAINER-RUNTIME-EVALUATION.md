# Container runtime evaluation: Docker vs Podman + crun + Buildah

Status: **option B is being implemented** (issue #109): Docker stays the default and rootful
Podman is an opt-in engine per node. This page records what the switch involves; section 8.7
lists what was observed on a real Podman service, and the hard rules in `AGENTS.md` carry the
wording from section 9.

Claims about Berth cite the files they come from. Claims about Podman, crun and Buildah describe
current upstream behaviour as far as it is documented; every one that Berth would depend on is
listed again in the spike's test matrix (section 8.2) and must be confirmed on a real node before
any code is written against it.

## 1. Summary

- Berth talks to Docker through 43 non-test files that import `github.com/moby/moby/client`
  (about 13.6k lines), plus BuildKit's Go client. Most of the API surface it uses exists in
  Podman's Docker-compatible API. The parts that do not map cleanly are not in the API at all:
  they are the host-level contracts Berth built around dockerd — the `DOCKER-USER` iptables
  chain, Docker's embedded DNS at `127.0.0.11`, the `json-file` log files the agent prunes
  itself, `daemon.json` runtime registration and the `Info().Runtimes` check.
- **Buildah cannot replace BuildKit for Berth.** Railpack builds run through a BuildKit gateway
  frontend (`gateway.v0`, `internal/agent/build/build.go`, `railpack.go`) and Worker builds read
  files from the gateway result. Buildah has no LLB/gateway frontend support. BuildKit would stay
  under any engine; `buildkitd` already runs as an ordinary container and would run the same way
  under Podman.
- **Rootless Podman does not fit the agent.** The agent and its dataplane must be root in the
  host network namespace (iptables chains, the `berth-vip` dummy interface, DNS and TCP listeners
  bound on bridge gateways, Traefik on 80/443 with host networking). Rootless networking puts
  container bridges inside a user-owned namespace that those host-side components cannot see.
  The realistic Podman deployment for Berth is **rootful**, which removes most of the security
  argument in #109. Per-container user namespaces (`--userns=auto`) are the rootful feature that
  would add defence in depth, and they would need checking against `runsc`.
- **crun mostly does not run tenant code.** With gVisor installed (the default), user containers
  run under `runsc`; crun vs runc only affects system containers (Traefik, registry, env proxies,
  buildkitd itself, volume helpers) and `--no-gvisor` nodes.
- **Idle savings are real but modest** and unmeasured: an estimated 30-80 MB per node from
  replacing dockerd + containerd and the per-container shims, if the Podman API service is kept
  running (Berth's event stream keeps it up anyway). Under gVisor the per-sandbox cost
  (`runsc-sandbox` + gofer) dominates and does not change.
- **Recommendation: option A (stay on Docker) now; keep option B (a runtime interface in the
  agent with an opt-in Podman backend over its Docker-compatible socket) as the documented path**
  if a concrete driver appears (a distribution without Docker packages, an operator requirement,
  a measured footprint win). Option C (full switch) is not recommended. See section 7.
- **Supporting both engines** means choosing the engine per node and changing it by draining the
  node, not hot-swapping a live one. Estimated cost: about 2-3 engineer-months up front, plus a
  permanent tripled engine test matrix and two firewall integrations to keep secure (section 7,
  "Cost of supporting both engines").

## 2. Docker API surface Berth uses

Counted over non-test Go files. "Compat" is Podman's Docker-compatible REST API
(`podman system service`, socket `/run/podman/podman.sock`), which the moby client can talk to
by setting `DOCKER_HOST=unix:///run/podman/podman.sock`. "libpod" is Podman's native REST API.

### 2.1 Connection and capability discovery

| Use | Where | Podman compat | Notes / gaps |
|---|---|---|---|
| `client.New(client.FromEnv)` + `Ping{NegotiateAPIVersion}` | `internal/agent/docker/runtime.go` `New`; also `dialdeny.go`, `dbbrowse`, `dbcontrol`, `valkey`, `configsrv`, `backup`, `volcopy`, `cmd/berth-panel/multinode.go`, `internal/panel/registry/docker.go` | yes | The compat layer advertises an older API version than Engine 29 (API 1.52, the comment in `New`). The client negotiates down; fields introduced in later API versions are silently ignored by the server. Every option Berth sets must be checked to have taken effect (inspect after create). |
| `Info()` → `Runtimes["runsc"]`, `ServerVersion`, `NCPU`, `MemTotal` | `docker/runtime.go` `Capabilities`; `dockerconf.CheckRuntime` (also checks runsc's runtime args) | partial | `ServerVersion` is Podman's version, so `Hello.docker_version` would carry it. Whether compat `/info` lists runtimes configured in `containers.conf` with their args is the first thing to verify; libpod `/info` (`host.ociRuntime`, configured runtimes) is the fallback. |
| `Info()` registry mirrors | `internal/agent/build/registry_mirrors.go` | partial | Docker's `RegistryConfig.Mirrors` comes from `daemon.json`; Podman mirrors live in `registries.conf` (`[[registry]] location/mirror`), a different shape. The buildkitd mirror config would be derived from that file instead. |

### 2.2 Containers

| Use | Where | Podman compat | Notes / gaps |
|---|---|---|---|
| `ContainerCreate` with labels, env, `Cmd`/`Entrypoint`, `StopTimeout`, `ExposedPorts` | `docker/spec.go` `createOptions`, `job.go`, `ingress.go`, `eastwest/docker.go`, `build/buildkitd.go`, `volcopy`, `panel/registry/docker.go` | yes | |
| `HostConfig.Runtime = "runsc"` | `docker/spec.go` | yes, if the runtime is configured | Podman runs `runsc` directly as an OCI runtime (no containerd shim). See section 3. |
| `CapDrop [NET_RAW, MKNOD]`, `SecurityOpt no-new-privileges`, `Privileged: false`, `PidsLimit 2048` | `docker/spec.go` (`droppedCaps`, `defaultPids`) | yes | Podman's default capability set is already smaller than Docker's (no `NET_RAW`, `MKNOD` by default in recent releases); dropping them again is harmless. |
| `Memory`/`MemorySwap`, `NanoCPUs`, `CPUShares` | `docker/spec.go` | yes (cgroup v2) | `CPUShares` maps to cgroup v2 `cpu.weight` in both engines. |
| `LogConfig json-file` `max-size`/`max-file` | `docker/spec.go` `logConfig`, `build/buildkitd.go`, `ingress.go` | **gap** | Podman's file driver is `k8s-file` (CRI line format, `json-file` accepted as an alias). Its rotation is not Docker's `max-file` set of `.1`/`.2` files. `docker/logretention.go` prunes the files at `ContainerInspect().LogPath` directly and assumes Docker's format and rotation; it would need a Podman variant, or the `journald` driver with journal-side retention. |
| `RestartPolicy on-failure (max 5)`, `unless-stopped` (Traefik), `no` (probe) | `docker/spec.go`, `ingress.go`, `eastwest/external.go` (`ContainerUpdate` to disable it) | mostly | Without a daemon, Podman applies restart policies from the per-container cleanup process. Restoring `unless-stopped`/`always` containers after a host reboot needs `podman-restart.service` enabled; Docker does this inside dockerd. `ContainerUpdate` of the restart policy needs a recent Podman (older releases updated resources only). |
| `PortBindings` on `BackendIP` with `HostPort ""` (engine picks), fixed host ports for external DB access | `docker/spec.go`, `docker/hostport.go`, `docker/events.go` `currentBackend` | yes | The picked port must land in the range the mesh ACL and `dialdeny.go` assume (`defaultPublishedPorts`, 32768-60999 = `ip_local_port_range`). Verify how Podman picks it. Docker also runs `docker-proxy` per binding (the health checker accounts for it, `internal/agent/health/health.go`); netavark uses DNAT only, which changes the "accepts before the app listens" behaviour that code works around — harmless, but the tests encode it. |
| `NetworkMode` + `EndpointsConfig.Aliases`, `ExtraHosts`, `HostConfig.DNS`/search/options | `docker/spec.go`, `withResolver` | yes, with a DNS conflict | See 2.4. |
| `Mounts` type `volume` (user), type `bind` read-only (Traefik's dynamic dir only, `ingress.go`) | `docker/spec.go`, `ingress.go`, `build/buildkitd.go` | yes | Hard rule 6 (no host bind mounts) is about user containers and is unaffected. |
| `CgroupnsMode private`, `CapAdd SYS_ADMIN/NET_ADMIN`, `seccomp/apparmor=unconfined`, empty `MaskedPaths`/`ReadonlyPaths` | `build/buildkitd.go` `spec`/`create` | likely; verify | The rootless buildkitd mode relies on empty masked/readonly paths (`unmask`); Podman's CLI spelling is `--security-opt unmask=ALL`, and whether compat honours the empty lists must be tested. |
| `ContainerStart`/`Stop`/`Kill`/`Restart`/`Remove`/`Rename`/`Wait(next-exit)`/`Update` | `docker/runtime.go`, `teardown.go`, `job.go`, `eastwest/docker.go`, `cmd/berth-panel/movehs_docker.go` | yes | |
| `ContainerInspect`/`ContainerList` with label filters | everywhere (82 / 30 call sites) | yes | Inspect shapes differ in details (`State.Health`, `NetworkSettings.Ports` timing, `LogPath`). |
| `ContainerLogs` (follow, timestamps) | `docker/logs.go` | yes | Multiplexed stream format is the same. |
| `ContainerStats` one-shot (CPU/memory) | `docker/events.go`, `docker/sysmem.go` | yes | Computed from cgroup v2; per-sandbox numbers under `runsc` must be rechecked (gVisor reports through its own cgroup). |
| `ContainerStatPath`, `CopyToContainer`/`CopyFromContainer` | `docker/exec.go`, `docker/files.go`, `eastwest/docker.go`, `backup/backup.go`, `dbcontrol/control.go`, `panel/registry/docker.go`, `build/registry_mirrors.go`, `volcopy/transfer.go` | yes; verify on created-not-started containers | `volcopy` copies volumes through helpers that are **created, never started** (`volcopy/docker.go`); Podman must expose the archive endpoint on such a container with its volumes mounted. |
| `Exec{Create,Attach,Start,Inspect,Resize}` with hijacked streams and half-close | `docker/exec.go` (terminal), `build/execconn.go` (BuildKit `buildctl dial-stdio`), `valkey/exec.go`, `dbbrowse`, `dbcontrol` | yes; **highest-risk path** | BuildKit is reached only through an exec'd `dial-stdio` whose stream is a `net.Conn` with `CloseWrite` (`execconn.go`). Compat exec attach must keep the stream raw (no TTY), honour half-close and not buffer. This is the single most important item in the spike. |
| `Events` (type container, label filter; `start`, `die`, `oom`, `stop`, `health_status`) | `docker/events.go` | yes | Podman emits libpod event names and maps them for compat clients; `die`/`oom`/`health_status` must be verified, since the panel's instance state depends on them. |

### 2.3 Images, volumes, registry

| Use | Where | Podman compat | Notes / gaps |
|---|---|---|---|
| `ImagePull` with `RegistryAuth`, progress JSON | `docker/runtime.go`, `docker/pullprogress.go`, `docker/imagegate.go`, `build/pull_progress.go` | yes | Progress messages differ (the pull-progress parsers already handle two Docker store variants). Short-name resolution: Podman may prompt or apply `unqualified-search-registries`; Berth must always send fully qualified names (it largely does: pinned digests). |
| `ImageInspect`, `ImageList`, `ImageRemove`; `ImageTag`, `ImageHistory` (panel moves) | `docker/imagegate.go`, `docker/pinned.go`, `docker/cleanup.go`; `cmd/berth-panel/movehs_docker.go`, `movein_headscale.go` | yes | `imagegate.go` refuses bare image ids and relies on `berth.org` labels in the image config: both engines keep config labels. |
| `ImageLoad` (BuildKit `docker` exporter tarball) | `build/build.go` `loadImage` | yes | |
| `ImageSave`, `ImagePush` | `cmd/berth-panel/movehs_docker.go` (Headscale image on a panel move), `internal/agent/meshnode.go` (push to the registry) | yes | |
| `ImageImport` (volume helper image from a tar) | `volcopy/docker.go` | yes | |
| `DiskUsage` (images, volumes) | `docker/cleanup.go` | yes (`/system/df`) | Field coverage (shared size, volume usage) to verify. |
| `Volume{Create,Inspect,List,Remove}` with labels | `docker/runtime.go`, `volumes.go`, `build/buildkitd.go`, `volcopy` | yes | Data lives under `/var/lib/containers/storage/volumes` instead of `/var/lib/docker/volumes`; nothing in Berth reads the path directly. |

### 2.4 Networks and the host contracts around them

| Use | Where | Podman | Gap |
|---|---|---|---|
| `NetworkCreate` bridge with `com.docker.network.bridge.name = bth-…` | `docker/runtime.go` `EnsureNetwork`, `build/buildkitd.go` `ensureNetwork` | compat maps it to netavark's interface name; verify | The east-west wildcard rule matches `bth-*` (`docker.BridgePrefix`), so the name must be honoured exactly. |
| `NetworkInspect`/`List`/`Remove`/`Disconnect` | `docker/runtime.go`, `dialdeny.go`, `eastwest` | yes | `dialdeny.go` also denies `docker0` and the default `bridge`; Podman's default network is `podman` / `podman0`. |
| **`DOCKER-USER` chain** | `eastwest/iptables.go` (`BERTH-ISOLATION`, `BERTH-EXTERNAL` jumped to from `DOCKER-USER`; `ErrNoDockerUser`), `eastwest/external.go` | **none** | netavark has no stable user hook evaluated first. Berth would insert its jumps into `FORWARD` itself, re-assert their position after netavark reloads (`podman network reload`, firewalld reload) and handle netavark's nftables driver, the default on newer distributions. With nftables, Berth's iptables-nft rules and netavark's live in different tables: a drop in either still drops, but an accept in Berth's chain no longer short-circuits netavark's rules. The rules are mostly drops, so the model survives; the external-port source filtering (`BERTH-EXTERNAL`, which runs after Docker's DNAT) must be re-derived against netavark's DNAT chains. |
| **Embedded DNS `127.0.0.11`** | `dockerconf` (`runscNetworkArgs`: hostinet so runsc reaches it), §11 "Names" in ARCHITECTURE.md | **none** | Podman's DNS is aardvark-dns listening on **each bridge gateway, port 53**. The dataplane's `vipdns` also listens on `<gateway>:53` of every environment bridge (`internal/agent/vipdns`, ARCHITECTURE.md §11). The two would collide. Options: disable DNS on Berth networks (`dns_enabled=false`) and make `vipdns` answer aliases too (it then owns all names), or move `vipdns` to another gateway port and point aardvark at it as upstream. Either is a design change in the orchestrator/agent-runtime area, not a mapping. **Resolved differently, see 8.7:** aardvark-dns keeps the gateways and forwards to `vipdns` on a per-network address of its own. |
| runsc `--network=host` (hostinet inside the engine's netns) | `dockerconf.runscNetworkArgs` | possible | Under Podman the runtime flag is set per runtime in `containers.conf` or with a wrapper; the reason for it (reaching `127.0.0.11`) disappears with aardvark, so sandbox networking could be re-evaluated. |
| Traefik `NetworkMode: host` on 80/443 (+ UDP for HTTP/3) | `ingress.go` | yes (rootful) | Rootless cannot bind <1024 without lowering `net.ipv4.ip_unprivileged_port_start`. |

### 2.5 Outside the Go code

- `scripts/install.sh` and `internal/panel/install/gvisor.sh`: `--install-docker`, `docker info`
  checks, `systemctl restart/reload docker.service`, the live-restore check before restarting,
  the runsc probe (`docker network create`, `docker create --runtime=runsc …`), and
  `berth-agent setup-runtime` writing `/etc/docker/daemon.json` (`internal/agent/dockerconf`).
  All would get a Podman branch (`containers.conf` runtime table, `podman.socket`,
  `podman-restart.service`).
- `docs/DEPLOYMENT.md`: prerequisites (`systemctl is-active docker`, `/var/lib/docker` disk),
  the registry needing the `docker` group, Headscale run with `docker run`
  (`BERTH_HEADSCALE_CONTAINER`, used by panel moves in `cmd/berth-panel/movehs_docker.go`),
  offline image loading with `docker save`/`docker load`, registry mirrors in `daemon.json`.
- Tests: 57 test files import the moby client and 54 files are `//go:build docker`; they would
  need a second target (`DOCKER_HOST` pointed at Podman) rather than rewriting.

## 3. OCI runtimes: crun, runc, runsc under Podman

- **runsc under Podman.** gVisor supports Podman directly: `runsc` is registered in
  `containers.conf` (`[engine.runtimes] runsc = ["/usr/local/bin/runsc"]`) and selected per
  container (`--runtime runsc`, or `HostConfig.Runtime` through compat). There is no
  `containerd-shim-runsc-v1`; conmon supervises runsc directly. The install script's tarball
  path already installs the shim and `runsc` (`gv_install_binary`); only the registration and the
  `CheckRuntime` probe change. Rootless Podman with runsc needs `--ignore-cgroups`, which drops
  resource limits — unacceptable for Berth's memory/CPU/pids limits.
- **crun vs runc.** crun (C) starts containers faster and uses less memory per invocation than
  runc (Go); both are short-lived (they exit after creating the container), so the steady-state
  saving is in the supervisor (conmon vs containerd-shim), not in the runtime. For Berth, crun
  would run system containers only, plus tenants on `--no-gvisor` nodes. Docker can also use
  crun (`daemon.json` runtimes) without changing engines; that is independently testable.
- **buildkitd's nested runtime.** buildkitd runs build steps with its own bundled runc inside its
  container (`build/buildkitd.go`: private cgroup namespace remounted read-write, `NET_ADMIN` for
  the cgroup-device BPF query on Linux 6.8). The outer engine does not change that.

## 4. Rootless vs rootful

What Berth needs and what rootless Podman does to it:

| Need | Rootful Podman | Rootless Podman |
|---|---|---|
| Per-environment bridges with `bth-*` names visible to host iptables (`eastwest/iptables.go`) | bridges in the host netns, like Docker | bridges live inside the rootless network namespace (pasta / slirp4netns); host `FORWARD`/`INPUT` rules never see container-to-container or container-to-VIP traffic |
| VIPs on the host's `berth-vip` dummy interface reached through the bridge gateway (`internal/agent/vip`) and `netfwd` listeners bound to `bth-E` in the dataplane | works as today | the gateway is not a host address; the root dataplane cannot bind on it or receive the traffic |
| `vipdns` on `<gateway>:53` (dataplane, root, host netns) | works (after the aardvark conflict, 2.4) | not reachable |
| Published ports on `BackendIP` and on the mesh IP, source-filtered by `BERTH-EXTERNAL` | DNAT, sources preserved | user-space port forwarder; source addresses may be rewritten depending on pasta/rootlessport mode, breaking source filtering |
| Traefik on 80/443 with host networking | yes | needs `ip_unprivileged_port_start` lowered (a host-wide setting) |
| Resource limits (memory, CPU, pids) | cgroup v2 | needs systemd cgroup delegation to the user; runsc needs `--ignore-cgroups` |
| Mesh (`tailscaled` on the host, containers reach mesh IPs through host routing) | as today | through pasta; workable, but per-node routes and the dialdeny rules no longer describe the path |
| Agent itself | root (iptables, netlink, dataplane) | still root: a rootless engine under a separate user only splits privilege, the agent still controls it fully through its socket |

Conclusion: rootless would break east-west isolation, VIP forwarding, the dataplane DNS and
external-port filtering — the core of ARCHITECTURE.md §11 — and would still leave a root agent
in charge. Rootful Podman keeps the current network model (minus the DNS and `DOCKER-USER`
changes). The rootless-like benefit that does fit is **rootful Podman with per-container user
namespaces** (`--userns=auto`, `HostConfig.UsernsMode` through compat): container root maps to
an unprivileged host UID range. Its interaction with `runsc` (gVisor's own user namespace
handling) and with named volume ownership must be tested; Docker's nearest equivalent,
`userns-remap`, is daemon-wide.

## 5. Builds: BuildKit vs Buildah

Current (`internal/agent/build`):

- One buildkitd container per org and pool (production / preview), its own state volume and
  `bth-` network, pinned image digests, rootless mode when user namespaces allow, else standard
  with `SYS_ADMIN`+`NET_ADMIN`, never privileged (`buildkitd.go`, ARCHITECTURE.md §1).
- Reached only through `buildctl dial-stdio` over the exec API (`execconn.go`): no socket on the
  host, no port.
- Secrets: `secretsprovider.FromMap` session attachable (`build.go`), consumed by
  `RUN --mount=type=secret`; never build args (hard rule 4). Worker builds with secrets set
  `no-cache` because secret contents are not in cache keys.
- Cache: the daemon's state volume (layer cache and `RUN --mount=type=cache`), isolated per org
  and per preview pool by the daemon split; Railpack cache keys `<org>-<project>[-<env>]`;
  pruning through the BuildKit client (`cleanup.go` `PruneCache`); idle daemons reaped after
  15 minutes.
- Frontends: `dockerfile.v0` and **`gateway.v0` with the pinned Railpack frontend image**
  (`railpack.go`); Worker builds read `/app/bun.lock` from the gateway result.
- Output: the `docker` exporter streamed into `ImageLoad`, or the `image` exporter with
  `push=true` to the registry.

Buildah:

| Concern | Buildah | Effect on Berth |
|---|---|---|
| Railpack | no BuildKit gateway / LLB support | **blocker**: Railpack builds (the default for repositories without a Dockerfile) cannot run |
| Secrets | `--secret id=…,src=<file>` or `env=<VAR>`, consumed by `RUN --mount=type=secret` | compatible with Dockerfiles; values must be written to a 0600 file on tmpfs (env sources would put them in the agent's or a child's environment). Never argv, never build args — rule 4 holds, but the file is a new place a secret exists |
| Cache | layer cache in the engine's image store (`--layers`), `--cache-from/--cache-to` registry repos; `RUN --mount=type=cache` directories on the host | the per-org isolation that comes free from separate buildkitd daemons would have to be rebuilt (separate storage roots per org/pool, or namespaced cache ids); a shared host cache directory would let a preview poison production |
| Isolation of build steps | runs steps with the engine's OCI runtime, in the agent's host context unless wrapped in a container | today each org's steps run in its own buildkitd container and network; Buildah in-process would run them as host children of the agent |
| Go library | `github.com/containers/buildah` (imagebuildah) | requires cgo and C libraries (gpgme, libseccomp, optionally btrfs/devmapper) unless built with exclusion tags; releases are `CGO_ENABLED=0` (`.github/workflows/release.yml`). Also a large dependency tree (containers/storage, containers/image) |
| CLI | `buildah build …` | allowed only as an argv slice with `--` before positional paths, secrets via `--secret src=<file>` (hard rule 1). Adds a second binary to install and pin |

Conclusion: keep BuildKit under either engine. buildkitd is just a container the agent creates
through the Docker API; under Podman it would be created the same way, with the masked-path and
cgroup items in 2.2 verified. Buildah could at most be an alternative for plain Dockerfile builds,
which would split the build path in two for no isolation or footprint gain.

## 6. Idle resources and security

### 6.1 Idle footprint

The #93 baseline (PR #102, `docs/IDLE-FOOTPRINT.md` once merged) measured the Berth processes
only: `berth-panel` ~61 MB RSS (of which ~36 MB file-backed), `berth-agent` ~43 MB (~28 MB
file-backed), CPU under 1 % each, on a node with no deployments. The issue's ~360 MB total also
includes Traefik, the registry, Headscale and the engine, which the nodes page counts as "other".
The engine was not measured. Typical figures, to be **replaced by measurements in the spike**:

| Component | Docker | Podman (rootful) |
|---|---|---|
| Engine daemons | dockerd ~40-80 MB + containerd ~20-40 MB, always running | none; `podman system service` ~30-50 MB **while running**. It exits after an idle timeout, but the agent holds an `Events` stream open permanently (`docker/events.go`), so in practice it runs all the time |
| Per container supervisor | `containerd-shim-runc-v2` ~5-10 MB | `conmon` ~1-2 MB |
| Per published port | `docker-proxy` ~3-5 MB each, unless the userland proxy is disabled | none (DNAT) |
| Per gVisor sandbox | `containerd-shim-runsc-v1` + `runsc-sandbox` + gofer, tens of MB | `runsc-sandbox` + gofer, tens of MB (no shim) |
| DNS | inside dockerd | `aardvark-dns`, a few MB per node |

Estimate for an idle node: 30-80 MB less with Podman, growing by ~5-15 MB per running runc
container (shim + proxy) and less per gVisor container, where the sandbox dominates. That is
comparable to the whole Berth agent, so it is worth measuring, but it is not the bulk of the
reported 360 MB, and Docker's `"userland-proxy": false` captures part of it without an engine
change. CPU at idle is negligible for both.

### 6.2 Security

- **API socket.** Rootful Podman's API socket is exactly as root-equivalent as Docker's. Hard
  rule 6 (no engine socket in user containers) carries over unchanged; "daemonless" removes a
  long-running root process, not the privilege boundary, because the agent itself is root and
  drives the engine.
- **Tenant isolation.** Tenants are already isolated by gVisor (`runsc`): a syscall-level
  sandbox with its own kernel, plus dropped capabilities, `no-new-privileges`, pids/memory/CPU
  limits, no host mounts, per-environment bridges and the east-west chains. Rootless containers
  would mainly protect against a container escape to host root; gVisor already makes that the
  hard part. User namespaces would add a second layer behind gVisor, and are the one security
  feature worth testing (section 4).
- **Failure domain.** Docker: a dockerd crash or restart without live-restore stops every
  container (the gVisor installer checks live-restore before restarting Docker for this reason).
  Podman: containers keep running when the API service exits or upgrades. This is a genuine
  operational advantage, though the dataplane split (ARCHITECTURE.md §11) already keeps
  forwarding alive across agent restarts.
- **Supply chain.** Podman, netavark, aardvark-dns, conmon and crun are distribution packages
  with distribution-specific versions; Docker comes from Docker's apt repository with uniform
  versions. A Podman backend needs a minimum-version check in `Hello` and the installer.

## 7. Options

### A. Stay on Docker

Cost: none. Keeps the tested network model (`DOCKER-USER`, embedded DNS), the installer, the
docs and the 54 docker-tagged test files. Small wins are available without an engine change: crun as a
Docker runtime for system containers, `userland-proxy: false` (needs the health checker's
assumption revisited), and measuring the engine in the idle footprint doc.

### B. Runtime interface in the agent, optional Podman backend over the compat socket

Extract a consumer-side interface for what the agent needs from the engine (the subsets already
exist: `volcopy.Docker`, `dialdeny.go`'s `networkLister`, the `Runtime` methods behind
`agent.go`'s `rt`). Keep one moby-client implementation and point it at either socket; put the
engine-specific host contracts behind small strategy types: firewall hook (DOCKER-USER vs
FORWARD + netavark), DNS (embedded DNS vs aardvark/vipdns ownership), log retention (json-file vs
k8s-file/journald), runtime registration (`daemon.json` vs `containers.conf`), restart-on-boot.
BuildKit unchanged. Cost: medium-large, concentrated in `internal/agent/eastwest`,
`internal/agent/vipdns`/`dataplane`, `internal/agent/docker/logretention.go`, `dockerconf`, the
installers and a second CI target.

#### Cost of supporting both engines

Estimates, not measurements; the spike (section 8.1) is what turns them into numbers.

**"Switching at runtime" means per node, through a drain.** The two engines cannot share a node
while it serves traffic: each owns its containers, volumes, images and bridges; Berth's isolation
chains hook `DOCKER-USER`, which netavark does not have; and aardvark-dns and the dataplane's
`vipdns` both want `<gateway>:53`. Changing a running node's engine is therefore the migration in
section 8.5 (drain, convert, copy images and volumes, swap the firewall hooks, verify isolation,
undrain), and volume-pinned services are down while their data is copied. Hot-swapping a live node
is not offered. Engine choice is a per-node agent flag; mixed clusters work because nodes
reach each other through the mesh, published ports and the registry, never through the engine.

**One-time engineering (about 2-3 engineer-months to production quality):**

| Piece | Estimate | Where the work is |
|---|---|---|
| Spike on one node | ~1 week | Existing `//go:build docker` tests against the compat socket; idle footprint of both engines |
| Engine interface, Docker-only | 1-2 weeks | Most of the 43 moby-client files only need the socket repointed; the work is extracting the host-contract strategies, proven by the unchanged tests |
| Podman backend | 3-6 weeks | Firewall (largest and security-critical): FORWARD hooks that survive netavark and firewalld reloads, both netavark drivers, external-port filtering re-derived against netavark's DNAT. DNS: resolve the `:53` collision (section 2.4). Smaller: log retention, runtime registration, restart on boot, installers, `gvisor.sh` |
| Migration and rollback | 2-3 weeks | Section 8.5/8.6 tooling: volume transfer preserving ownership and xattrs, image reload, pull-ledger rebuild, fail-closed refusal of half-converted nodes |

**Recurring cost (larger than the one-time cost over the life of the feature):**

- **Test matrix x3.** The 54 docker-tagged test files run on Docker, Podman with iptables-netavark
  and Podman with nftables-netavark, on Linux CI runners that have Podman and runsc installed.
- **Every agent feature twice.** Networking, volumes, builds, logs and health checks are
  implemented or at least verified on both engines, and a reviewer must know both.
- **Two isolation implementations.** Hard rule 6 and tenant isolation rest on two firewall
  integrations; a gap in either leaks traffic between tenants, so each change needs review and
  tests on both.
- **Compat-API drift.** Podman's Docker-compatible API differs in details that move between
  releases and distributions; a minimum-version check in `Hello` and the installer must be kept
  current.
- **Support surface.** Two install paths, two sets of failure modes and troubleshooting docs.

**Against that benefit:** an unmeasured 30-80 MB per node (section 6.1), containers that survive
engine restarts, and support for hosts where Podman is the supported engine. Rootless does not
apply (section 4) and BuildKit stays (section 5). A cheap way to keep the option open is the spike
plus the Docker-only interface extraction, which costs about 2-3 weeks and commits to nothing.

### C. Full switch to Podman + crun + Buildah

Everything in B, plus removing Docker support, migrating every install, and replacing BuildKit —
which is not possible without dropping Railpack (section 5). A full switch with BuildKit kept is
B without the fallback. Not recommended.

### Recommendation

**A now, B when there is a concrete driver.** The reasons in #109 are mostly already covered or
do not apply: rootless cannot be used (section 4), gVisor already supplies tenant isolation, crun
does not run tenant code under gVisor, and Buildah cannot run Railpack. What remains — a
daemonless engine whose containers survive engine restarts, and an estimated 30-80 MB per node —
is real but does not justify reworking the east-west firewall and DNS, which are the
security-critical parts of the agent. Triggers to revisit: a target distribution without Docker
packages (e.g. RHEL-family hosts where Podman is the supported engine), operators asking to run
Berth beside an existing Podman setup, or the spike measuring a footprint difference that matters
on small nodes.

## 8. Phased plan for option B (if adopted)

### 8.1 Spike (one node, no product code)

Rootful Podman (current stable, netavark + aardvark-dns, both firewall drivers), crun, runsc from
gVisor's repository. Point the existing `//go:build docker` tests at the compat socket with
`DOCKER_HOST` and record what fails. Measure the idle footprint with the method in
`docs/IDLE-FOOTPRINT.md` for both engines, including the engine processes. Deliverable: a filled
version of the matrix below added to this page.

### 8.2 Compatibility test matrix

| Area | Check | Existing coverage |
|---|---|---|
| Connection | API negotiation; every create option read back by inspect | `docker/spec_test.go` (pure), `docker_integration_test.go` |
| runsc | runtime listed with args; `HostConfig.Runtime` honoured; limits applied; stats sane | `docker/gvisor_docker_test.go`, `dockerconf/check_docker_test.go` |
| Exec | raw hijacked stream, half-close, resize; `buildctl dial-stdio` end to end | `build/*_docker_test.go`, `exec_docker_test.go` |
| Events | `start`/`die`/`oom`/`stop`/`health_status` with labels | `docker/restart_docker_test.go`, `recover_docker_test.go` |
| Ports | picked port range, `BackendIP` binding, fixed external ports | `docker/extraports_test.go`, `eastwest/external_docker_test.go` |
| Firewall | isolation, external filtering, VIP INPUT rules, with iptables and nftables netavark drivers, after `podman network reload` | `eastwest/eastwest_docker_test.go`, `external_route_docker_test.go` |
| DNS | aliases, agent search domain, VIP answers; no `<gateway>:53` conflict | `eastwest/forwarder_docker_test.go` |
| Volumes | volcopy through created-not-started helpers; archive endpoints | `volcopy/docker_test.go`, `teardown_docker_test.go` |
| Images | pull progress, load, save with platforms, push, `berth.org` gate, short names | `docker/imageorg_test.go`, `panelmove_image_test.go` |
| Logs | follow/timestamps; retention by age and size | `docker/logs_test.go`, `logretention_test.go` |
| Builds | rootless and standard buildkitd under Podman; Railpack, Dockerfile, Worker; secrets; cache isolation between pools | `build/docker_test.go`, `git_app_docker_test.go`, `worker_docker_test.go` |
| Lifecycle | restart policies, reboot restore (`podman-restart.service`), engine restart with running containers | `restart_docker_test.go` |
| Ingress | Traefik host network on 80/443/UDP, trust-args rewrite | `ingress_docker_test.go` |

### 8.3 Interface extraction (Docker only, no behaviour change)

Introduce the engine interface and host-contract strategies with Docker implementations only;
the existing tests prove nothing moved. Panel-side users (`internal/panel/registry`,
`cmd/berth-panel/movehs_docker.go`, `multinode.go`) stay on Docker until the agent side is done.
`Hello` gains an engine name and version (a proto change for the integrator).

### 8.4 Opt-in Podman backend

`--container-engine podman` on the agent (and installer), refused unless the node passes the
matrix's preflight (versions, runtime registration, firewall hook, DNS mode). Panel shows the
engine per node. New installs only at first; mixed clusters are fine because nodes talk to each
other through published ports, the mesh and the registry, not the engine.

### 8.5 Migration of an existing node

Treat it as a node replacement rather than an in-place conversion where possible: drain the node
(ARCHITECTURE.md §10 "Node roles, drain"), let the scheduler move instances, convert, undrain.
For volume-pinned services that cannot move:

1. Stop the service's instances; record managed containers, networks and volumes by label.
2. Images: re-pull from the registry, or `docker save` → `podman load` for local-only images
   (built images keep `berth.org` labels in their config; the pull ledger
   `<data dir>/image-pulls.json` is keyed by image id and must be rebuilt or invalidated, since
   ids may differ after a load).
3. Volumes: create the Podman volume with the same name and labels, copy data with ownership
   and xattrs preserved (a volcopy-style archive transfer between engines, no host path access
   by user code).
4. Networks: recreated by `EnsureNetwork` on the next apply; containers are recreated by the
   panel's normal deploy flow, never converted.
5. Firewall: remove Berth's `DOCKER-USER` jumps, install the FORWARD hooks; verify isolation
   before undraining.
6. Stop and disable Docker only after verification; keep its data directory until rollback is
   no longer needed.

### 8.6 Rollback

Docker stays installed and its data untouched during the opt-in period. Rollback is drain,
switch the flag back, start Docker, undrain; volumes written under Podman are copied back with
the same transfer. A half-converted node must fail closed instead of running two engines'
firewall rules. What exists today: the agent refuses a socket served by the other engine than
the one selected, and the node installer refuses to change the engine of an installed node.
Refusing to start while the other engine still holds `berth.managed` containers is not built
yet (`CONTAINER-ENGINE-PLAN.md`, phase 5).

## 8.7 Findings from running against Podman 6.1.3

Option B is being implemented (`internal/agent/engine`, `--container-engine podman`). These were
observed on a rootful Podman 6.1.3 service (netavark 2.1 with the nftables driver, aardvark-dns,
crun) running in a container, with the agent's `docker`-tagged tests pointed at it. They replace
the "verify" notes above where they differ.

| Area | Observed | What the agent does |
|---|---|---|
| API version | Compat API 1.44 (Podman 5.8 and later; 5.0 to 5.7 serve 1.41) | Refuses Podman older than 6.0 (see Networks) and an API older than 1.44 |
| Identity | `/version` lists a component named "Podman Engine"; `/info` `SecurityOptions` contains `name=rootless` for a rootless service; `CgroupVersion` is `2` | Preflight uses the compat API only; no libpod call |
| Exec | Hijacked exec with half-close works: terminal sessions and `buildctl dial-stdio` | Unchanged |
| buildkitd | Empty `MaskedPaths`/`ReadonlyPaths` are ignored (the default masks stay, and build steps cannot mount `/proc`); `SecurityOpt: ["unmask=ALL"]` works | Adds `unmask=ALL` on Podman |
| Runtimes | `/info` `Runtimes` lists every runtime containers.conf has a search path for, installed or not, with the first path only; a `containers.conf.d` drop-in is read when the service starts | Looks for the binary itself and requires Berth's own drop-in |
| Logs | `json-file` is accepted and stored as `k8s-file`; `max-file` is accepted and ignored; conmon opens `ctr.log` with `O_APPEND`; a host's default driver may be journald, which the logs endpoint cannot always read back | Asks for `k8s-file` with the whole size budget; retention truncates in place |
| Networks | `com.docker.network.bridge.name` names the interface, but inspect and list return empty `Options`; the default network is listed as `bridge`; every bridge network is isolated from every other, the default one included (netavark 2's default, `NETAVARK-ISOLATION` chains; Podman 5 only kept compat-created networks apart from each other); DNS is always enabled (aardvark-dns on the gateway) | Derives a Berth network's interface from its name; leaves isolation between networks to the engine, which is why Podman 5 is refused |
| Containers | List and inspect report `HostConfig.NetworkMode: "bridge"` for every bridge network; named volumes also appear under `HostConfig.Binds` | Reads the Berth network from the attached networks |
| Images | An image loaded from a `docker save` archive has a different id (config digest, not manifest digest), and a digest-pinned image arrives without a name | Pinned-image lookup already handles a nameless image |
| Firewall | netavark's nftables driver keeps its rules in its own table; `iptables-nft` is still needed for Berth's chains | Forward chains in the mangle table, INPUT chains in filter |
| DNS for proxies | A container's `resolv.conf` names the bridge gateway, not `127.0.0.11` | The Redis proxy uses `parse-resolv-conf` |
| DNS forwarding | A container's `HostConfig.DNS` servers do not reach its `resolv.conf` (it names the gateway only; `DNSSearch` and `DNSOptions` such as `ndots:15` do). aardvark-dns answers the network's aliases and forwards every other query to the asking container's servers, in order (40 of 40 queries went to the first; the second is tried after about 2.5 s without an answer), over UDP and TCP. The forwarded query comes from the host with the server's own address as its source. A query to another network's gateway is forwarded to the asking container's own servers and does not get the other network's names | The forwarder's DNS gets one address per environment network (below) |
| Local delivery | A socket bound with `SO_BINDTODEVICE` to `lo` refuses a host process's packet to an address on a dummy interface; bound to the dummy interface it takes it, and it takes nothing that arrives on a bridge | DNS listeners on `berth-vip` addresses are bound to `berth-vip` |

**Isolation suites on Podman nodes.** `TestEastWestTwoNodes`, `TestExternalAllowlistDind` and
`TestExternalDirectRouteBlockedDind` pass with `BERTH_TEST_NODE_ENGINE=podman` (and unchanged
on Docker nodes). An intermittent failure seen at first, where another project's container
reached a remote backend, was the test harness: commands were exec'd into the namespaces of the
node's PID 1, which was the Podman service itself, and under load that landed in a network
namespace holding only `lo`, so the rules were written where no container traffic passes. With
an init process as PID 1 the suite passed 12 of 12 runs under the same load (3 of 12 failed
before). The agent itself runs in the host's namespaces and is not affected.

**Podman 6.2.0 in CI.** `.github/workflows/podman.yml` runs the same suites against
`quay.io/podman/stable:v6.2.0-immutable` on every change to the agent: the three isolation
suites on Podman nodes (and on Docker nodes), the runtime, logs, events, stats, exec and
Traefik ingress suites, and a Dockerfile build with a secret under buildkitd. The first runs added these:

| Area | Observed | Consequence |
|---|---|---|
| Kernel | netavark's published-port rules use the nftables `fib` expression. On a kernel built without it every container with a published port fails to start (`netavark: nftables error`, `Could not process rule: No such file or directory`) | A host requirement; the node installer probes for it and refuses the host. CI runs on Blacksmith, whose kernel has `fib` only for the `ip` and `ip6` families; a CI-only `nft` shim in the Podman node image (`.github/podman-node`) stands in for the `inet` one |
| cgroups | The `podman/stable` image sets `cgroups = "disabled"` for containers. Then limits are not applied and the stats endpoint answers 409, "this container does not have a cgroup" | Test-image setting only: a host has cgroups. The CI node enables them, so limits and stats run as on a host |
| Isolation | A user container cannot reach a container on the node's default network, nor the reverse | Now asserted on both engines (`TestEastWestTwoNodes`, step 5b) |
| Proxy replacement | With a replaced proxy removed at once, as the suites do, a name can miss for a moment (HAProxy reloads on a signal; aardvark-dns learns a replaced container after netavark set it up) | An agent keeps the replaced proxy for `ReplaceGrace` (15 s), so clients do not see it. The suite gives such an answer a few seconds and logs each miss |
| Traefik | Podman reports the pinned image by its full name (`docker.io/library/traefik...`), and an installer-started Traefik was created under that name | The agent compared names exactly and left such a container alone, so trusted-proxy changes never reached it. It now compares repository and digest |
| Build helper | The build suite's own client ignored `BERTH_CONTAINER_ENGINE` and skipped on a Podman-only node | It follows the selected engine; a skipped suite fails the job |

**Agent forwarder on Podman nodes.** aardvark-dns owns `<gateway>:53` on every network (the
compat network-create API always enables its DNS), so `vipdns` cannot listen there. It does not
have to: aardvark-dns stays the containers' only resolver and the forwarder's DNS sits behind it.

- Each environment network gets one DNS address from the forwarder's virtual IP range on
  `berth-vip` (allocator key `|dns|<network>`, which no service key can equal). `vipdns` listens
  on its port 53, bound to `berth-vip`, and the destination address tells the networks apart.
- A container on the network is created with that address as its DNS server, then the host's
  resolvers, with the same search domain and `ndots:15` as on Docker (runsc containers through
  the runsc API service too). aardvark-dns answers aliases; the search candidate of a service
  name reaches `vipdns` first, which answers the virtual IP; public names are forwarded by
  `vipdns` to the host's resolvers.
- No rule opens a DNS address to a bridge. The existing drop of the virtual IP range from Berth
  bridges covers them, so a container can ask neither another environment's address nor its own
  directly, and with that rule out of the way the query finds no socket (the listener's
  interface binding). Port 53 on every environment gateway (aardvark-dns's) is accepted from its
  own bridge only and dropped from the others (`ACCEPT`, so a host firewall with a drop policy
  does not break it).
- Docker nodes are unchanged: the listeners stay on the gateways, bound to the bridges, and the
  rendered rules are the same.

`TestForwarderTwoNodes` runs with `BERTH_TEST_NODE_ENGINE=podman` and on Docker nodes: service
names resolve to their virtual IPs and connect, a local container's alias and a name only the
node's resolver knows resolve, another environment gets neither the name nor an answer from
the DNS address, legacy containers bring the HAProxy env proxies back, and a long-running
client keeps the virtual IP through their retirement. Not covered by CI: runsc and SELinux
enforcing with the forwarder (a real host, `CONTAINER-ENGINE-PLAN.md` §4, 4b).

Still open: netavark's `firewalld` driver (netavark 2 has no iptables driver), and a host that
is not a container (systemd units, reboot, SELinux). `CONTAINER-ENGINE-PLAN.md` §4 tracks them.

## 9. Hard-rule changes for a second engine

Rules 1 and 6 in `AGENTS.md` now carry the wording proposed here (rule 1 without "netavark":
the agent runs no netavark command). Rule 4 is unchanged, since Buildah was not adopted.

- **Rule 1**, current: "Talk to Docker through the moby client API, to BuildKit through its Go
  client, to git through go-git." Proposed: "Talk to the container engine (Docker, or Podman
  through its Docker-compatible API) through the moby client API behind the agent's engine
  interface; to BuildKit through its Go client; to git through go-git. Engine-specific host
  tooling (iptables, netavark, systemctl) is argv-only." The rest of rule 1 unchanged.
- **Rule 4**: unchanged while BuildKit is the builder. If Buildah were ever added for Dockerfile
  builds: "Build secrets never become build args. They go in as BuildKit secret mounts, or as
  Buildah `--secret` sources read from a 0600 file on tmpfs that is removed after the build;
  never argv, never the process environment."
- **Rule 6**, current: "No Docker socket, no host bind mounts, no privileged mode for user
  containers. User containers run with the gVisor runtime (`runsc`) when the node has it."
  Proposed: "No container engine API socket (Docker or Podman), no host bind mounts, no
  privileged mode for user containers. User containers run with the gVisor runtime (`runsc`)
  when the node has it, under either engine; a rootless engine is not a substitute for it."
- Rule 5 (log redaction) is unaffected: redaction happens in the agent on the log stream it
  reads, whichever engine produced it.

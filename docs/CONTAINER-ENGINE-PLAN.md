# Container engine plan: Docker and Podman side by side

Status: **the opt-in Podman engine is built for nodes, with the agent forwarder; migration and the
control node are not** (issue #109). This page makes option B of
`CONTAINER-RUNTIME-EVALUATION.md` concrete: section 2 describes what is in the tree, section 3
where that departs from the first draft of this plan and why, section 4 what is left.

Docker stays the default and is unchanged. A node's agent runs on rootful Podman 6 with
`--container-engine podman`; operators install such a node with `--engine podman`
(`DEPLOYMENT.md` §7.5).

## 1. What ships, and what does not

| Asked for in #109 | Outcome | Why |
|---|---|---|
| Podman as the engine | **Yes, opt-in per node.** Docker stays the default and stays fully supported | Existing installs keep working untouched |
| crun | **Yes** as Podman's default OCI runtime; tenants still run under `runsc` when the node has gVisor | crun only ever runs system containers and `--no-gvisor` tenants |
| Buildah for builds | **No.** BuildKit stays under both engines | Railpack is a BuildKit gateway frontend, and Worker builds read files from the gateway result (`internal/agent/build/build.go`). Buildah has neither |
| Rootless | **No.** Podman runs rootful; a rootless service is refused | The agent and dataplane need the host network namespace: iptables chains, `berth-vip`, listeners on bridge gateways, Traefik on 80/443 (evaluation §4) |
| cgroups v2, systemd-native | Required on Podman nodes (preflight) | |
| Migration path | **Not built.** A node changes engine by drain, uninstall, install (§4, phase 5) | Two engines cannot share a serving node: both want the bridge firewall and `<gateway>:53` |

The engine is a property of a node. A cluster can mix Docker and Podman nodes, because nodes
reach each other only through the mesh, published ports and the registry.

The control node keeps Docker: the panel's `--registry` container and Headscale moves drive
Docker directly (`internal/panel/registry/docker.go`, `cmd/berth-panel/movehs_docker.go`).

## 2. What is built

### 2.1 One client, two sockets

The moby client drives both engines. Under Podman it talks to the Docker-compatible API on
`/run/podman/podman.sock` (`podman.socket`). The agent calls no Podman-specific API and runs no
`podman` command, so hard rule 1 holds as written; the installers call `podman` the way they
call `docker`.

### 2.2 The seam: `internal/agent/engine`

Every agent client is built by `engine.Config.NewClient`. `engine.Kind` answers the questions
that differ between the engines, and the rest of the agent asks it instead of assuming Docker:

| Contract | Docker (unchanged) | Podman |
|---|---|---|
| **Firewall hook** (`Kind.FirewallHook`, `eastwest/iptables.go`) | `filter` table, jumps from `DOCKER-USER` | The forwarded-traffic chains live in the `mangle` table and are jumped to from its `FORWARD`, which runs before every filter chain and which netavark does not use. A drop there holds whichever table netavark writes its accepts to. The INPUT chains stay in `filter` |
| **Isolation between bridge networks** | Docker's own isolation chains | netavark's: Podman 6 requires netavark 2, which isolates every bridge network from every other unless a network opts out. Berth's rules do not repeat it, which is what sets the minimum version (§2.3) |
| **DNS** | Embedded resolver at `127.0.0.11` answers aliases and forwards the rest to the agent forwarder's DNS on `<gateway>:53` | aardvark-dns on the bridge gateway answers aliases. It owns `<gateway>:53`, so the agent's DNS listens on **a virtual IP per network** on `berth-vip` instead, and containers get that address as their `--dns` server: aardvark-dns forwards what it does not know there from the host (`eastwest.Forward.EngineDNS`, ARCHITECTURE §11 "Podman nodes"). The forwarder runs on Podman nodes like on Docker ones; when it cannot start the node keeps HAProxy env proxies and still serves database ingress listeners through the dataplane (`newIngressDataplane`) |
| **Logs** (`Kind.LogConfig`, `docker/logretention.go`) | `json-file`, `max-size` split over `max-file` files | `k8s-file` with the whole budget as `max-size` (conmon keeps one file); retention empties `ctr.log` in place |
| **Runtime registry** (`engine/podmanconf.go`, `dockerconf`) | `daemon.json` `runtimes.runsc` with `--network=host`; detected through `/info` | A Berth-owned drop-in per runtime, `/etc/containers/containers.conf.d/50-berth-runtime-<name>.conf`. `runsc` counts as available only when that drop-in exists and the binary the service reports is there: Podman's `/info` lists runtimes that are not installed |
| **Registry trust** (`Kind.CertsDir`) | `/etc/docker/certs.d` | `/etc/containers/certs.d` |
| **Default bridge** (`Kind.DefaultNetwork`, `dialdeny.go`) | `bridge` on `docker0` | `podman` on `podman0`; both are denied on every node |

Smaller engine-aware points: Podman's compat API does not report a network's bridge-name
option or a container's network mode, so the interface is derived from the network name
(`docker.NetworkBridge`) and the network from the attached ones (`docker.ContainerNetwork`);
buildkitd gets `unmask=ALL` because Podman ignores empty masked-path lists; the replicated-Redis
proxy reads its resolver from `resolv.conf` instead of naming `127.0.0.11`.

### 2.3 Selection and fail-closed start

- Agent: `--container-engine docker|podman` (default `docker`) and `--engine-socket`, or
  `BERTH_CONTAINER_ENGINE` and `BERTH_ENGINE_SOCKET`. The same flags exist on `trust-registry`
  and `setup-runtime`.
- `engine.Config.Verify` runs before the runtime is used and refuses, never falls back:
  a socket served by the other engine; Podman older than 6.0; a Docker-compatible API older
  than 1.44; a rootless service; cgroup v1.
- **Why 6.0.** Berth's rules keep a container away from the host, the mesh and other nodes.
  Keeping it away from the node's other bridge networks is left to the engine. Podman 5 marks
  the networks made through the compat API `isolate=true`, which separates them from each other
  but not from a network without the option (the default `podman` network, anything made with
  `podman network create`). Podman 6 stopped setting the option because netavark 2, which it
  requires, isolates every bridge network by default ("strict"). Podman 5.8.0 and 5.8.1 also
  leave `unless-stopped` containers down after a reboot. The two-node suite asserts the
  isolation on both engines. A network created under Podman 5 keeps `isolate=true` after an
  upgrade; no released Berth accepted Podman 5, so there is nothing to recreate.

### 2.4 Reporting

`Hello` carries `container_engine` and `engine_version` (`docker_version` is still filled for
older panels). `core.Node` has `ContainerEngine` and `EngineVersion` (migration 0087, default
`docker`), the API returns them and the nodes page shows "Podman 6.2.0". The panel stores a
reported name or version only when it is a plain identifier.

### 2.5 Installers

`install.sh` (node) takes `--engine podman`: it checks the same things the agent refuses and
that the kernel has the nftables `fib` expression (netavark cannot publish a port without it),
enables `podman.socket` and `podman-restart.service`, orders the units after `podman.socket`,
starts Traefik through `podman` with its configuration directory relabelled for SELinux
(`z`), and never installs Podman or falls back to Docker. It refuses
to change the engine of an installed node. `gvisor.sh` registers `runsc` through
`setup-runtime` and runs its smoke test without `127.0.0.11`. After the smoke test passes it also
installs `berth-podman-runsc.service`, a second Podman API service on
`unix:///run/berth/podman-runsc.sock` (`BERTH_RUNSC_SOCKET`) with `runsc` as default runtime:
Podman 6.2's compat create ignores `HostConfig.Runtime`, so gVisor containers are created through
that socket, with SELinux labelling off, and managed through the main one. A Podman node reports
`runsc` only while that service answers with it (checked through libpod inspect); `podman stop`
is honoured as an operator stop. `install.sh` takes `--backend-cidr`; `buildkitd` runs as
`container_engine_t` under SELinux. `uninstall.sh` reads the engine
from the unit and removes the `mangle` chains and the drop-in.

### 2.6 Tests

- `.github/workflows/podman.yml` pins one Podman release (`PODMAN_IMAGE`, 6.2.0 today). It
  runs the two-node isolation suites and the external allowlist suites on Docker nodes and on
  Podman nodes, and the runtime, logs, events, stats, exec, Traefik ingress and
  Dockerfile-build suites against a Podman service with per-container cgroups. A skipped suite fails the job. All jobs run on
  Blacksmith. Its runner kernel has the nftables `fib` expression for the `ip` and `ip6`
  families but not for `inet`, where netavark keeps its published-port rules, so the Podman
  nodes run a CI image (`.github/podman-node`) whose `nft` shim marks local-destination packets
  in `ip`/`ip6` tables and turns netavark's `fib daddr type local` into a test of that mark.
- Locally: the docker-tagged suites take `BERTH_TEST_NODE_ENGINE=podman` (fake nodes run
  `BERTH_TEST_PODMAN_IMAGE`) or `BERTH_CONTAINER_ENGINE=podman` with `BERTH_ENGINE_SOCKET`.
- Unit tests cover the engine package, the mangle hook, the log translation and the
  installers' Podman paths.

## 3. Where the build departs from the first draft

The first draft of this page was written from upstream documentation before anything ran on
Podman. Running it changed these:

| Draft | Built | Reason |
|---|---|---|
| A thin libpod REST client next to the moby client | Compat API only | Everything the preflight needs is in the compat `/version` and `/info`; no second client to keep in step |
| Jumps at position 1 of `filter` `FORWARD`, re-asserted after reloads | `mangle` `FORWARD` | netavark's accepts are in `filter` (or its own nftables table); a position in the same chain can be lost, an earlier table cannot be bypassed |
| DNS off on Berth networks, the forwarder's DNS answers every name | aardvark-dns kept; the forwarder's DNS behind it on a virtual IP per network | The compat API cannot create a network with DNS off. aardvark-dns forwards unknown names to the container's `--dns` servers, so the forwarder needs neither the gateway's port 53 nor the aliases |
| Minimum Podman 5.0 | 6.0 | §2.3 |
| One drop-in `50-berth.conf`; detection through libpod `/info` plus a start probe | One drop-in per runtime; detection through compat `/info`, the drop-in and the binary | A drop-in per runtime is removed without parsing; the installer's smoke test is the start probe |
| `Hello.oci_runtime` | Not added | Nothing reads it; `runsc` already reports whether tenants are sandboxed |
| Preflight checks `podman-restart.service`, netavark and leftover containers of the other engine | Installer enables `podman-restart.service`; the agent checks version, rootful and cgroup v2 | The rest needs host access the compat API does not give; leftover containers belong to migration (phase 5) |
| Phase 0 spike as a go/no-go gate before product code | The suites were pointed at Podman while the seam was built | The three risks the gate named (exec dial for builds, firewall, DNS) each got a working approach, with DNS as the reduced one above |

## 4. What is left

| # | Phase | Owner | Exit criterion |
|---|---|---|---|
| 4b | **A real host.** Everything so far ran against Podman in a container. Install with `--engine podman` on a host and check: unit ordering, containers after a reboot (`podman-restart.service` starts `always` and `unless-stopped`, not the service containers' `on-failure`), SELinux enforcing (Traefik's dynamic directory is mounted with `z` for it, which has not run on an enforcing host), `runsc` end to end. A first real-host run (Fedora, enforcing SELinux, Podman 6.2) found and fixed the buildkitd SELinux type, the compat API ignoring the runtime (now the runsc API service, §2.5), and recovery after a reboot; more hosts remain to be tried | agent-runtime, installer | A fresh node joins, serves, and comes back after a reboot |
| 4c | **Install dialog.** The web node-install dialog offers the engine; `docker_iptables_off` and the "Restarting Docker" hints get engine-neutral text | web | |
| 5 | **Migration and rollback.** Refuse to start while the other engine still holds `berth.managed` containers; volume transfer between engines (reuse `volcopy`), image re-pull, firewall hand-over | agent-runtime, orchestrator | A volume-pinned service survives Docker → Podman → Docker on one node with data and ownership intact |
| 6 | **Control node on Podman** (registry container, Headscale moves, `scripts/install.sh`) | orchestrator, integrator | Optional |
| - | Registry mirrors on Podman: `Info().RegistryConfig.Mirrors` is empty there, so only `BERTH_BUILDKIT_GHCR_MIRRORS` applies | builder | Mirrors read from `registries.conf` |

Until phase 5, changing a node's engine is: drain, remove the node, `uninstall.sh`, install
again with the other engine. Containers are never converted; the panel recreates them through
the normal deploy flow.

## 5. Risks

| Risk | Consequence | Mitigation |
|---|---|---|
| The engine's bridge isolation changes under Berth (a Podman release, a netavark option) | A user container reaches another network on its node | The two-node suite asserts it on the pinned release for both engines; bump `PODMAN_IMAGE` before raising what the docs call tested |
| A firewall or firewalld reload flushes the `mangle` jumps | Tenant traffic bypasses Berth's drops until the next apply | The reconcile loop re-asserts the jumps; `isolation=false` stops scheduling |
| Podman versions differ per distribution | Behaviour drift | One minimum in the agent and the installer; CI pins one release |
| Two isolation implementations | Review and test cost on every network change | One rule generator, engine-specific only at the hook (`moveChains`); both engines in CI |
| Little host time (phase 4b) | Reboot, SELinux or unit-ordering faults on the first real node | Documented as opt-in for non-production nodes until 4b is done |

## 6. Decisions

Settled by what was built; listed so the issue can be updated.

1. **Buildah and rootless are out.** This departs from the issue text; the reasons are in §1.
2. **DNS on Podman:** aardvark-dns stays the containers' resolver; the forwarder's DNS listens on a
   virtual IP per network and aardvark-dns forwards to it (the former phase 3b). Its checks on a
   real Fedora host (runsc and SELinux included) are part of 4b.
3. **Minimum Podman version:** 6.0. Tested release: the one pinned in
   `.github/workflows/podman.yml`.
4. **netavark firewall drivers:** netavark 2 has no iptables driver. Berth's drops sit in
   iptables' `mangle` table, ahead of netavark's own nftables table; only that driver has been
   run. `firewalld` is not tested, and `none` cannot work: it writes no rules, so nothing
   isolates the networks or publishes ports.
5. **Control node:** Docker only.
6. **Migration tooling:** not built; "drain and reinstall" is the supported path until phase 5.

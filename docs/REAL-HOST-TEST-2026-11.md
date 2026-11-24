# Berth multi-node real-host test report (v0.1.38 → v0.2.0)

**English** | [简体中文](REAL-HOST-TEST-2026-11.zh-CN.md)

Tested on 2026-11-23 on Vultr Tokyo (nrt), with 1 to 6 vc2-2c-4gb hosts mixing Docker and Podman. Every fix and feature below shipped in [v0.2.0](https://github.com/evumi/berth/releases/tag/v0.2.0).

## Status (v0.2.0)

- All 7 defects found on the official v0.1.38 in round 1 are fixed. That includes the two that were left open at the time: Podman nodes now really run tenants under gVisor, through a second runsc API service (`berth-podman-runsc.service`), and an operator's `podman stop` is respected.
- Every defect found in round 2 (panel move, node offline, backup and restore, PITR, #112) is fixed, each with a regression test.
- What is still open is under [Open items and known limits](#open-items-and-known-limits).

The tables in each round keep the state at the time of testing (baseline or candidate build) so the two can be compared.

## Round 1 summary (v0.1.38)

Nodes talk to each other fine in a mixed Podman and Docker cluster. With 6 nodes the service-name matrix passed 25/25, and ingress in both directions, replicas across engines, rolling updates and isolation all passed. The official v0.1.38 had 7 real defects. Six were fixed in candidate v0.1.39-rc.7 and passed a retest on the same topology; the seventh was fixed later in v0.2.0.

- Most serious: after any node rebooted (Docker or Podman), databases never came back on their own while the panel still showed them healthy (defects 4–6).
- Security: Podman nodes never actually used gVisor, while the panel showed it as active (defect 3).
- SELinux hosts (Fedora/RHEL): Dockerfile builds always failed on Podman nodes, and the installer wrongly decided gVisor was unavailable (defects 1, 2).
- On Podman, an operator's `podman stop` was undone by Berth restarting the container (defect 7).
- The control node must still run Docker. "All Podman" in this version means every worker and ingress node runs Podman.

## Environment and baseline

The baseline was the official v0.1.38 package (commit f619b72, which includes Podman PR #142). The control node ran Docker; Podman workers ran Fedora 45's own Podman 6.2.0 (the same version CI uses).

- Release package: downloaded from releases.evumi.dev/berth/v0.1.38/. The minisign signature on SHA256SUMS verified against the repository's pinned key (trusted comment "berth v0.1.38 SHA256SUMS"), every downloaded file matched its SHA-256, and install.sh was byte-identical to `scripts/install.sh` at v0.1.38. The control node was installed with `--require-signature` and the installer printed "release signature verified".
- Region nrt (Tokyo), all hourly Cloud Compute vc2-2c-4gb (2 vCPU / 4 GB / 80 GB, $0.027/h). VPC 10.77.0.0/24 was the private network between nodes ([DEPLOYMENT §8.1](DEPLOYMENT.md) LAN mode, `--backend-ip` + `--backend-cidr 10.77.0.0/24`). The Vultr firewall group allowed only 22 (from the operator's IP), 80/443 and ICMP; 7000/7001 were reachable only inside the VPC.
- Panel domain `berth.203-0-113-10.sslip.io` (switched to https after a Let's Encrypt HTTP-01 certificate), app base domain `203.0.113.11.sslip.io` (resolving to the Podman ingress).

| Role | Hostname / public / VPC | OS / kernel | Engine | Sandbox |
| --- | --- | --- | --- | --- |
| Control node (panel + local agent, Traefik, not a worker) | berth-test-ctl / 203.0.113.10 / 10.77.0.3 | Ubuntu 24.04.5, 6.8.0-149 | Docker 29.10.0 | runsc (apt) |
| Podman worker + ingress | berth-test-pod / 203.0.113.11 / 10.77.0.4 | Fedora 45 Server, 7.3.3-300.fc45, SELinux enforcing, firewalld (nftables) | Podman 6.2.0, netavark 2.1.0, aardvark-dns 2.1.0, crun 1.31, conmon 2.2.1, container-selinux 2.251 | Baseline: installer wrongly found runsc unusable → crun (defect 2) |

Podman node prerequisites: cgroup v2 (cgroup2fs, systemd cgroup manager), systemd 262, rootful (rootless=false), iptables-nft 1.8.13, nftables 1.1.6, nft\_fib probe passed (nft\_fib\_inet/ipv4/ipv6 loaded), podman.socket active at /run/podman/podman.sock, and the panel showed container\_engine=podman, engine\_version=6.2.0.

## Stage 1: a single Podman worker

The Podman node carried ingress and every workload (control node worker=false, services deployment\_regions=\[pod\]). On the v0.1.38 baseline, running, health checks, isolation and recovery after a reboot all worked. But Dockerfile builds always failed on the SELinux host, and gVisor never actually took effect on Podman. The three defects are in the defects section; candidate v0.1.39-rc.3 was retested on the same topology.

Workloads: t1-main (img = traefik/whoami:v1.10.3; app = a Dockerfile build of github.com/virgoone/rolling-whoami, 2 replicas, rolling; vol = busybox httpd + named volume /data; probe = busybox) and t1-other (img, probe, a second environment for the isolation check).

| Check | v0.1.38 baseline | Candidate rc.3 | Evidence |
| --- | --- | --- | --- |
| Install and register (--engine podman --ingress), heartbeat | Pass | Pass | Panel shows container\_engine=podman, engine\_version=6.2.0, online |
| Public ingress | Pass | Pass | img-production.demo-org.203.0.113.11.sslip.io from the operator machine: HTTP 301→HTTPS, valid Let's Encrypt certificate, returns Name: t1-main/img@podman; the other environment's hostname returns t1-other |
| Pull, start and health-check a prebuilt image | Pass | Pass | 5 image services live, instances healthy, `podman ps` shows berth-\* containers published only on 10.77.0.4 |
| Dockerfile build (BuildKit) | **Fail** | Pass | Baseline: RUN step mount proc permission denied (defect 1); rc: 55 s build, 2 replicas healthy |
| Rolling update + version marker | Blocked (needs a build) | Pass | Branch main(v2)→codex/preview-blue(preview-blue-v3); 108 public samples all 200, first v2, then mixed, then all preview-blue-v3 |
| Logs / exec / resource stats | Pass | Pass | `berth logs` shows "Starting up on port 80"; `berth service terminal` (pty) wrote a marker into the volume; metrics have a point every minute |
| Service names and connectivity in one environment | Pass | Pass | probe resolves img/vol/app through aardvark-dns (10.89.0.1); HTTP to img, app:8080 and vol:8080/marker.txt all succeed |
| Isolation between environments | Pass | Pass | From the other environment: DNS NXDOMAIN; direct container IPs, published ports on 10.77.0.4, panel 10.77.0.3:7000, metadata 169.254.169.254 and the local Traefik API all time out; public DNS/HTTP works |
| gVisor | **Fail** (installer misdetects; no effect even when registered) | Reported honestly as unavailable | Defects 2, 3; the actual runtime was crun + SELinux container\_t MCS |
| Reboot the Podman VM | Pass | Pass | Baseline: node online in about 20 s, the panel recovered every container, marker kept; rc: node online at 58 s, app ingress back at 74 s, 17/17 checks pass |

Unit state after a reboot: podman.socket, podman-restart.service, berth-agent and berth-dataplane all active/enabled. podman-restart.service only starts always/unless-stopped containers. Berth containers are on-failure, so the panel brings them back through RecoverContainer once the agent reconnects. On boot the agent logs "config listener … 10.89.x.1:7300 cannot assign requested address" and starts listening once the bridge exists; this is only noise.

Observations (not defects): during the rc.3 reboot, the app's second replica was not brought back by the Hello recovery but by runtime health recovery two minutes later; the other replica kept serving, and the instance API still showed it healthy while it was out of rotation (later found to be defect 5). The CLI's service terminal returns status -1 when stdin is not a TTY and needs a pty.

## Stage 2: a mixed Podman + Docker cluster

Service names, databases, both ingress paths, replicas and isolation across engines all passed, and rebooting one node did not affect services on the other. The problems found were databases not coming back after a reboot (defects 4, 5, on both engines) and `podman stop` not being respected (defect 7).

Added a Docker worker: berth-test-dock (203.0.113.12 / 10.77.0.5, Ubuntu 24.04, Docker 29.10.0, gVisor runsc active, also an ingress). Nodes talked over the VPC in LAN mode; placement was set explicitly with node regions (pod / dock) and service deployment\_regions.

| Check | Result | Placement and evidence |
| --- | --- | --- |
| Podman → Docker service name | Pass | pp (pod) resolves wd → 10.89.3.7 (the Podman-side HAProxy envproxy), TCP 80 open, HTTP returns node=berth-test-dock engine=docker |
| Docker → Podman service name | Pass | pd (dock, runsc) resolves wp → 198.19.113.27 (agent forwarder VIP), HTTP returns node=berth-test-pod engine=podman |
| App and database on different engines (both ways) | Pass | dbapp-pod → db-dock (Postgres 17.11); dbapp-dock (runsc) → db-pod; both write and read back through POSTGRES\_URL + pgbouncer |
| Podman ingress → Docker workload | Pass | From the control node, --resolve 203.0.113.11, strict TLS, returns node=berth-test-dock |
| Docker ingress → Podman workload | Pass | --resolve 203.0.113.12, returns node=berth-test-pod |
| One service with replicas on both engines | Pass (Berth does not restrict it) | rep regions=\[pod,dock\] replicas=2 → one on each engine; 30 samples per ingress, about 50/50 |
| Rolling update across engines | Pass | rep v2→v3, 606 samples over both ingresses, all 200 |
| Stop one replica | Pass (routing) / see defect 7 | About 650 samples, 0 errors, traffic moved to the live replica; after `docker stop` it stayed stopped (documented), after `podman stop` Berth restarted it |
| Isolation between environments (mixed) | Pass | On both engines the other environment's DNS, direct IPs, both nodes' published ports and the other Traefik API are all blocked; across nodes within one environment only service names work |
| Reboot the Podman worker, Docker-side services | Pass | Through the Docker ingress: wd 501/501 returned 200; rep moved to the Docker replica with 0 errors; the Podman node was back in 62 s |
| Connectivity and ingress after the reboot | Pass | 17/17 local checks + service names rechecked both ways |
| Databases after a reboot | Baseline **fail** / rc.6 pass | Baseline: Postgres + pgbouncer stayed Exited(0) on both Podman and Docker while the panel showed healthy; rc.6: writable 41 s after a Docker node reboot, 85 s on Podman (both about 4 s after the agent reconnected) |
| Docker regression | Pass | Dockerfile build 80 s, runsc, 402 rolling-update samples all 200, logs, metrics, terminal (dmesg shows Starting gVisor); Docker containers' SecurityOpt unchanged |

Basis for the verdict: on Podman the agent forwarder is off and east-west traffic goes through the HAProxy envproxy (the documented contract); DNS/TCP/HTTP worked both ways. During testing the operator machine's local proxy re-resolved names by SNI and overrode `curl --resolve`, so every per-ingress sample was redone from the control node with remote\_ip checked.

## Stage 3: all-Podman workers and a 6-node cluster

With 6 nodes (1 Docker control node + 4 Podman + 1 Docker), service names worked 5×5 between nodes, and all-Podman replicas, rolling updates, cross-node databases and isolation passed. Rebooting pod3 showed that a redeployed database's proxy did not come back (defect 6); rc.7 fixed it and passed the retest.

The control node can only be Docker (`scripts/install.sh` has no `--engine`, and the panel's registry and Headscale moves call Docker directly; [CONTAINER-ENGINE-PLAN](CONTAINER-ENGINE-PLAN.md) phase 6 is not done). So "all Podman" means every worker and ingress runs Podman and the control node runs no workloads.

Added nodes (Fedora 45, Podman 6.2.0 / netavark 2.1.0 / aardvark-dns 2.1.0, SELinux enforcing): pod2 (203.0.113.13 / 10.77.0.6, a second Podman ingress), pod3 (203.0.113.14 / 10.77.0.7) and pod4 (203.0.113.15 / 10.77.0.8).

| Check | Result | Evidence |
| --- | --- | --- |
| Service-name matrix between nodes (5 workers × 5 targets) | Pass 25/25 | Each node's probe reaches every node's whoami by service name and the returned Name matches the target; Podman resolves to the local envproxy 10.89.x.x, Docker to the forwarder VIP 198.18/19.x; still 25/25 after pod3 rebooted |
| All-Podman replicas (spread, 4 replicas on 4 Podman nodes) | Pass | One replica per node; 30 samples through each of the pod and pod2 ingresses, 7–8 hits per replica |
| All-Podman rolling update | Pass | spread v1→v2, 472 samples over both ingresses, all 200 |
| Podman → Podman database across nodes | Pass | dbc (pod4) writes to db3 (pod3) through POSTGRES\_URL |
| Isolation between environments (all Podman) | Pass | On pod2 the other environment's DNS for w-pod/w-pod4/spread/db3 is blocked, and pod4's published ports are blocked; within one environment pod2→pod4 works |
| Reboot pod3 (database + 1 spread replica) | rc.6 **fail** / rc.7 pass | spread: about 550 samples, only 3 timeouts (before the backend was removed); on rc.6 pgbouncer stayed Exited(0); on rc.7 every container came back within 0.8 s of the agent reconnecting and the database was writable 98 s after the reboot |

Fedora 45 nodes took about 60–90 s from reboot to agent reconnect, Ubuntu Docker nodes about 40 s. On the new nodes the installer's gVisor probe passed (the defect 2 fix worked), but the following runsc smoke test failed on the SELinux label and fell back to crun (defect 3, solved in v0.2.0 by the runsc API service).

## Round 1 defects and fixes

7 Berth defects, all reproduced on the official v0.1.38. "Candidate retest" is the result at the time; "v0.2.0" is the final state.

| # | Defect | Affects | v0.1.38 baseline | Candidate retest | v0.2.0 | Code |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | Dockerfile builds always fail on Podman nodes with SELinux enforcing: buildkitd runs as container\_t and the nested runc cannot mount /proc (AVC: mount proc\_t, relabelto tmp\_t) | Podman nodes on Fedora/RHEL and other SELinux-by-default hosts | Fail (permission denied in RUN) | Pass: buildkitd as container\_engine\_t, 55 s build, rolling update 108/108 returned 200; Docker builds unchanged | Fixed | `internal/agent/build/buildkitd.go` spec() |
| 2 | The gVisor probe inherits the caller's stdin; when the installer runs over non-interactive SSH, SELinux denies runsc's chown of the sshd pipe and the probe concludes "kernel not supported" | Automated installs on SELinux hosts (node and control-node installers) | Fail (runsc do rc=128; rc=0 with \</dev/null) | Pass: the same non-interactive SSH probe passes | Fixed | `internal/panel/install/gvisor.sh`, `scripts/install.sh` |
| 3 | Podman nodes never really use gVisor: Podman 6.2.0's Docker-compatible create ignores HostConfig.Runtime, so containers run under crun while the panel shows runsc as active; runsc also refuses a spec with an SELinux label | Every Podman node with gVisor installed (hard rule 6) | Fail (silently unsandboxed) | Reported honestly: Podman nodes report runsc=false with a warning; a container whose runtime differs from the request is removed instead of started | Fixed: a second Podman API service has runsc as its default runtime, and the agent creates gVisor containers through it with SELinux labelling off | `internal/agent/docker/runtime.go`, `job.go`; installer `berth-podman-runsc.service` |
| 4 | Databases never recover after a node reboot: a one-member Postgres takes the cluster path, and both container recovery and runtime health recovery skip "cluster members"; the pgbouncer proxy is also treated as a volume holder | Every single-replica database on Docker and Podman nodes | Fail: Exited(0) for 20+ minutes on both engines, panel shows healthy, no event | Pass: writable after 41 s on Docker and 85 s on Podman (about 4 s after the agent reconnected) | Fixed | `internal/panel/deploy/recovery.go` recoverableRun |
| 5 | When several instances of one service exit together only the first is recovered; claimRecovery drops the rest until the runtime health loop (about 2–3 minutes), and a proxy without a health probe never comes back | Multi-replica services and databases after a reboot | Second replica back only after 2 min 17 s | Pass: all recovered within the same Hello | Fixed | `recovery.go`, `orchestrator.go`, `runtime_health.go` |
| 6 | A redeployed database keeps its pgbouncer proxy from the old deployment; recovery skips it as "not the live deployment", so the members come back but clients still cannot connect | Every database deployed more than once | Fail (proxy Exited(0) after pod3 rebooted, not recovered even after a panel restart) | Pass: everything back within 0.8 s of the reconnect | Fixed | `recovery.go` |
| 7 | On Podman an operator's `podman stop` is undone by Berth: Podman's compat event stream has only die, no kill/stop; it also uses up the recovery budget (3 per 30 minutes) | Podman nodes | Reproduced | Not fixed (needed a design decision then) | Fixed: on die the agent reads StoppedByUser and reports it as Docker's stop event | `internal/agent/docker/events.go` |

New regression tests (each fails with its fix removed): TestBuildkitSELinuxTypeOnPodmanOnly, TestGVisorProbeDetachesStdin, TestCapabilitiesRunscPerEngine, TestCheckRuntimeFailsClosed, TestRecoveryOneMemberDatabaseAfterReboot, TestRecoveryLeavesReplicatedDatabaseToCluster.

## Host prerequisites and settings (not Berth defects)

These came from the hosts or the test setup. Once handled, Berth behaved as documented; a few are gaps in the docs or in usability.

- Only Fedora 45 ships Podman 6.2.0 natively (podman-6.2.0-1.fc45, stable since 2026-11-18). Fedora 43/44 have 5.8.10, Ubuntu 26.04/26.10 have 5.x, Debian sid has 5.8.10.
- The Vultr API key's ACL preset "Any IPv4" is off by default and must be enabled by hand.
- Ubuntu on the control node enables ufw by default. Traefik uses the host network, so ufw must allow 80/443 or Let's Encrypt HTTP-01 times out. Fedora Server enables firewalld by default: allow http/https and trust the private subnet as a source (NetworkManager can reset the interface's zone after a reboot, so trusting by source is more robust). With firewalld kept, netavark's port publishing and isolation all work.
- The node installer refuses a panel without https. Here an sslip.io name with HTTP-01 solved it; this is intended.
- The join command defaults to the public `--panel <public-ip>:7001`. For VPC-only joins, first add the private address under "Panel endpoints" so the certificate SAN includes it.
- In LAN mode a node reports "isolation partial" and refuses new work until `--backend-cidr` is set to the VPC range (documented). The node installer had no such flag at the time; the v0.2.0 node installer supports `--backend-cidr`.
- The control-node installer finishes by printing `Panel: http://<public-ip>:7000`, while the panel only listens on the private address given with `--http`. Only the message is wrong.
- The operator machine's local proxy re-resolves names by TLS SNI, overriding `curl --resolve`: the first per-ingress samples from the Mac all landed on the Podman IP embedded in the name. A control with x.192.0.2.1.sslip.io confirmed it, and everything was retested from a cloud host.
- Files copied into a gVisor container with `docker cp` are invisible inside the sandbox (gVisor overlay behaviour); pipe them through stdin instead.
- The CLI's `berth service terminal` returns status -1 when stdin is not a TTY and needs a pty.
- On reboot the Podman agent logs one config listener bind failure and recovers once the bridge exists; only noise.

## Round 2: panel move and node offline

On the final candidate both panel move and taking a node offline were seamless: 0 failed app requests and 0 failed database writes, and the panel's own gap dropped from 66 s to about 9 s. Topology: ctl (Ubuntu 24.04, Docker), pod / pod2 (Fedora 45, Podman 6.2, gVisor), dock (Ubuntu 24.04, Docker), over the Vultr VPC 10.77.0.0/24.

| Scenario | Build | App traffic | Database writes | Result |
| --- | --- | --- | --- | --- |
| Panel ctl → pod → ctl → pod | rc.18 | 0 errors | 0 errors | Panel gap about 9 s (66 s before the fix); moving back to the old node and upgrading agents after the move both worked |
| Take pod2 offline (plain services dbc1, wp2) | rc.18 | 0 errors | — | Moved to dock with no interruption |
| Take pod2 offline (three-node PostgreSQL pgc), attempt 1 | rc.18 | — | About 2 minutes unwritable | Fail: a fence SQL bug broke the switchover and left the proxy paused (fixed) |
| Take pod2 offline (pgc), attempt 2 | rc.19 | — | — | Fail: the "promotion pending" state left by the failed attempt blocked deploys (fixed) |
| Take pod2 offline (pgc), attempt 3 | rc.21 | — | 44 writes, 0 failures | Done in 58 s; during the switchover the proxy held one query for about 6 s without an error |
| Bring pod2 back online | rc.21 | — | — | Succeeded, but the node stayed cordoned (fixed) |

Measurement: app traffic was one strict-TLS HTTPS request every 0.3 s from a cloud host; database traffic was one INSERT every 2 s from a pgclient container on dock, through the database proxy.

## Round 2: database backup, restore and PITR

MySQL and MongoDB backup and restore and PostgreSQL point-in-time recovery all passed on both engines, and restored data matched the source byte for byte. The backup target was a RustFS service in the cluster (S3-compatible, public HTTPS); the official MinIO images can no longer be pulled anonymously.

| Scenario | Source | Target | Result |
| --- | --- | --- | --- |
| MySQL 8.4 backup → import restore | dock (Docker + gVisor) | pod (Podman + gVisor) | Success, all 3 rows identical (compared as HEX) |
| MongoDB 8.0 backup → import restore | pod (Podman + gVisor) | dock (Docker + gVisor) | Success, all 3 documents (with Chinese text) identical |
| PITR: one-member PostgreSQL, restore to just after row 30 following a DROP TABLE | pod (Podman + gVisor) | pod | Done in 18 s, exactly 30 rows, out of recovery mode |
| PITR: three-member pgc (base backup taken from a replica) | dock (Docker primary) | dock | Done in 12 s, 2382 rows matching the source |
| PITR: archiving continues after a switchover | pod → dock | — | Followed the new primary automatically, no gap |

The latest recoverable time (recoverable\_until) trails now by 90–150 s: partial WAL segments upload every 60 s and status is reported every 60 s, so the docs say "one to two minutes". Testing also found that every new MongoDB failed to start (a mongosh 2 behaviour change); fixed.

## Round 2: #112, #84 and the Docker regression

\#112 migrated a real panel from SQLite to PostgreSQL and it ran normally. #84 needs a real DNS zone, so it was covered only by unit tests and code review. The Docker regression had 0 errors.

| Item | Result |
| --- | --- |
| #112 migrate-db | 116 tables and 35,158 rows copied to PostgreSQL 17 (on ctl, over the VPC); row counts match table by table |
| #112 running | 4 nodes reconnected; deploys, git builds, MySQL backups, PITR status and agent upgrades all worked |
| #112 refusals | Panel move, panel self-update and a second panel on the same database are all refused with a reason; the move page shows the reason as soon as it opens |
| #84 multi-ingress | Needs a platform base domain, a Cloudflare DNS provider and the \*.db wildcard certificate; sslip.io / nip.io cannot provide them, so it was not tested on real hosts |
| Docker regression | app moved from pod (Podman) to dock (Docker) with a rolling redeploy, plus 5 Docker services redeployed: 1025 requests, all 200 |

The PITR web card was checked with screenshots of the mock UI and matches the backup section on the same page.

## Round 2 defects and fixes

Round 2 found and fixed the defects below. Each has a regression test (which fails with the fix removed) and passed a retest on the same topology.

| Defect | Impact | Fix |
| --- | --- | --- |
| File reads and writes in gVisor containers used the engine's archive API | 404/500 on Podman, writes to /tmp invisible on Docker; backup, import and TLS rotation failed | exec tar inside the container instead |
| Multi-member databases and proxies did not recover after a reboot | Database unavailable after a node reboot | Rebuild members on Hello, recover proxies and PG/MySQL members in place |
| Leftover gVisor filestore | First start after a power loss failed | Retry once automatically |
| Panel move: --http address, moving back to the old node, agent binaries, source of the final snapshot | Move failed, or agents could not be upgraded afterwards | Rewrite the target address, keep the old directory under a new name, carry the binaries in the bundle, take the snapshot over the private network only |
| The relay held requests for a long time during a panel move | 66 s panel gap | About 9 s |
| Offline: locally built images and multi-replica databases could not move | Offline failed | Rebuild the image; drain the region member by member |
| PostgreSQL fence SQL error | Every switchover failed, about 2 minutes unwritable | Rewrote the fence; on failure, unfence and resume the proxy |
| An interrupted switchover left "promotion pending" | Every later deploy was refused | Cleared automatically when it is provable that no promotion happened |
| MongoDB rs\_sync broke under mongosh 2 | Every new MongoDB failed to start | Check hello.setName |
| After a retried offline, bringing the node online kept the cordon | Node took no new work | Record only the cordon the admin had set |
| PITR: the scheduled job overwrote "disabled" | Re-enabled itself after being disabled | Write only the status fields; resend the stop command |
| PITR: stale resume position, shorter retention window | False gap reports, smaller recoverable range | Resume from the slot position; keep base backups by completion time |
| #84: the database's own node used as an ingress, ports still draining | Port conflicts, database failed to start | Skip the database's node; count draining ports as taken |
| SQLite path containing # or ? | Opened the wrong database file | Escape URI characters |
| Other | Ctrl-D in terminal pipes, EADDRNOTAVAIL log floods, instances stopped outside Berth still receiving traffic | Fixed; the instance API gained `routed` |

## Open items and known limits

None of these block 0.2.0; they are in the release notes or the docs.

- **#84 not tested on real hosts**: needs a real DNS zone Berth can manage (Cloudflare); can be tested later.
- **Operator stops do not survive a panel restart**: an instance stopped with `podman stop` / `docker stop` is started again after the panel restarts; fixing it needs a storage or protocol change.
- **Limits of the PostgreSQL panel store**: no panel move, no in-panel self-update and no panel backups; run `pg_dump` yourself and back up `master.key` and `ca/`.
- **PITR is phase 1 only**: production environments on PostgreSQL 15–18 only; MySQL, MongoDB, restore drills and archive encryption are not done.
- **The control node still needs Docker**: worker and ingress nodes can all be Podman ([#109](https://github.com/evumi/berth/issues/109), CONTAINER-ENGINE-PLAN phase 6).
- **No migration tool for switching a node between Docker and Podman**: drain, uninstall and reinstall (CONTAINER-ENGINE-PLAN phase 5).
- **gVisor on Podman needs a second API service**: the upstream fix (2026-10-19) is not in a Podman release yet; once it is, the service can go. Existing Podman nodes must re-run the node installer to get it.

## Cost

All Vultr resources (instances, VPC, firewall group, temporary SSH key) were deleted through the API after each round, and instances, vpcs, firewalls, ssh-keys, blocks, snapshots and reserved-ips were confirmed empty. The Vultr API key stayed on the operator machine and was never written to cloud-init, remote hosts, code or this report.

| Round | Nodes | Duration | Cost |
| --- | --- | --- | --- |
| Round 1 (v0.1.38 baseline and candidates) | ctl, pod, dock about 2.2–2.75 h each; pod2–pod4 about 0.5 h each | Peak of 6 hosts | About $0.25 (pending bill $0.36) |
| Round 2 (panel move, offline, backups, PITR, #112) | 4 hosts | 2026-11-23 13:14–19:36 UTC, about 6.4 h | About $0.69 (at most about $0.76 billed by whole hours) |

Every host was vc2-2c-4gb at $0.027 per hour.

## Release

All fixes and features were squash-merged in [PR #156](https://github.com/evumi/berth/pull/156). Two flaky tests exposed by the release pipeline were fixed in [#157](https://github.com/evumi/berth/pull/157) and [#158](https://github.com/evumi/berth/pull/158), and then [v0.2.0](https://github.com/evumi/berth/releases/tag/v0.2.0) was released (minisign signature and SHA-256 verified).

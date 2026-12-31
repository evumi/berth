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

## Round 3 (2026-11-24): database moves, multi-ingress DNS, WAF rules

Five Vultr hosts in nrt (control node `ctl` on Ubuntu/Docker; `pod` and `pod2` on Fedora 45/Podman 6.2 with gVisor; `dock` and `dock2` on Ubuntu/Docker), installed from the signed v0.2.0 package, then upgraded through candidates v0.2.1-rc.1 to rc.9. A writer per database wrote once a second (MongoDB every ~4 s) while nodes were taken offline and databases redeployed. A real Cloudflare zone (`apps.example.com`, panel `berth.example.com`) was used for #84 and the app domain.

| Scenario | v0.2.0 | Final candidate |
| --- | --- | --- |
| Redis cluster with a member on a Podman node | Deploy failed: a Docker node's HAProxy could not resolve members on other nodes | Deploys; proxies healthy on every node |
| Redis switchover (rolling redeploy) | 11 failed writes over 20 s (the new primary was restarted) | 0–1 failed writes (one READONLY at the switch, documented) |
| MySQL switchover | 1 failed write, 13 s stall | 0 failed writes, ~6 s hold |
| MySQL replica replaced on a rolling deploy | Copied the primary's whole data again every time | Follows at once (0 recopies) |
| Take offline a node with a MongoDB or libSQL (D2) primary | Refused | 0 failed writes |
| Podman node: one service's member moving | 46 failed Redis writes over 3 min (shared envproxy recreated) | 0 (one envproxy per service) |
| Take offline a node with a single-copy MySQL (100 MB) | Down 59 s (volume copy) | 0 failed writes, longest gap 5 s (moved by replication) |
| Single-copy PostgreSQL with external access | Down 13–22 s | Unchanged by design (volume copy while its port is reserved on the node) |
| #84 multi-ingress on a real domain | Not tested | verify-full TLS with the public `*.db` certificate through each ingress; DNS fails over in ~4 s and back ~20 s after recovery (was up to 10 min) |
| Podman node as a database ingress | Not possible | Serves (firewalld must open the port) |
| Preferred primary region (first deployment region) | Primary flipped every deploy | Stays in the preferred region |
| WAF custom rules and presets | Did not exist | Probe paths 403, normal pages 200, REST PUT 200 with API compatibility, login rate limit 429 with Retry-After per ingress node, events merged with counts |

Defects found and fixed this round: the Redis HAProxy name resolution above; the Redis and MySQL restart of a promoted member; the MySQL relay-log name following the container hostname; the shared Podman envproxy; DNS for multi-ingress waiting for the 10-minute certificate timer; Podman nodes offered as ingress then shown as `agent_too_old`; MongoDB link URLs without `replicaSet` (mongosh wrote to a secondary); WAF custom rules not sent to nodes whose WAF plugin is not installed; a failed database import holding its staging quota (CI flake `TestDownloadLimits`); a full-page skeleton when switching pages; the no-mesh notice ignoring panel endpoints. New: MongoDB and libSQL node offline and region moves, single-copy replication moves, two-factor sign-in (TOTP), container engine badges, WAF rules, presets and rate limits.

Later in round 3 the WAF CRS engine was verified on real hosts too: SQL injection, XSS, path traversal, sqlmap and Log4Shell probes get 403, normal pages and REST PUT/DELETE 200. It first failed with "invalid profile" because Coraza needs a writable temporary directory that the plugin's chroot does not have; `berth-waf` is now built with `-tags no_fs_access`. Packages that fail on macOS (agent, configsrv, dataplane, vipdns, capabilities, databases, dbexternal) passed on Linux.

## Round 4 (2026-11-24): object storage cluster, regional services, forced promotion

Same five hosts, candidates v0.2.1-rc.10 to rc.24. A node loss was simulated by stopping dock2's agent and every Berth container on it (the Vultr API key had stopped working by then), then starting the containers again before the agent, so a former primary came back still claiming the role.

| Scenario | Result |
| --- | --- |
| Object storage as a 3-member VaultS3 cluster (pod, dock, dock2), writes through the S3 gateway from a Podman and a Docker node | Every write that landed on a follower failed (503) until fixed; now 0 failures. Killing the leader under load cost 1–2 writes (503 during the election); all 913 acknowledged objects read back with matching MD5 |
| Public bucket on a custom domain (CDN) | Certificate in 20 s; first request MISS, then HIT on both ingress nodes; listing, `?acl` and PUT refused |
| Regional KV (cells in pod2 and dock) | Each region reads and writes its own cell through the same `BERTH_KV_URL`; a key written in one region is absent in the other; `BERTH_KV_READ_URL` works |
| Regional queues and delayed messages | A send goes to the sender's cell; `region` sends to another region's cell and only its consumers receive it; an unknown region is 400; delayed messages come due in the cell they were sent to |
| Read URLs | MySQL reads from a replica (`app_ro`, writes refused); PostgreSQL works after the database's next deployment (as documented); Redis refused until fixed, now served by a replica with writes refused |
| Node with a MySQL cluster primary lost | Forced promotion offered after the 2-minute grace, 0 transactions lost; the writer's insert was held by ProxySQL and completed, 0 failed writes |
| The lost node returns with the old primary running | Fenced within ~3 s of the agent reconnecting (`super_read_only`), then replaced by a copy of the new primary; the old Redis primary was demoted the same way |
| Node with a PostgreSQL cluster primary lost | Promoted in 8 s, 0 bytes lost; one write queued in PgBouncer failed after its 2-minute wait, the rest resumed at once. A lagging replica (4112 bytes behind) is refused until the exact loss phrase is typed; the replica that was ahead is then copied again. The promoted member restarts as primary after a crash. A deployment while the node is away skips the stranded member (57 s, 0 failed writes). The returning old primary is fenced within 5–9 s and copied again |
| Other databases while dock2 was down | MongoDB 11 s gap, libSQL 3 s, both 0 failures; Redis failed over after the 2-minute grace (writes failed for that time); the single-copy MySQL on dock2 was down until it returned |
| Two-factor sign-in | Enable, challenge, wrong and right code, one-time recovery code, TOTP replay refused, disable, admin reset |
| WAF | SQL injection, XSS, query-string traversal and Log4Shell 403; normal page 200 |

Defects found and fixed this round:

- **Storage cluster writes on followers (503).** A follower forwards metadata writes to the leader's Raft address, which is the container's address and unreachable from other nodes. The panel now writes `cluster.peer_apis` (each member's alias) into every member's config.
- **The cluster start script never ran.** The VaultS3 image's entrypoint is `vaults3`, which took the script as ignored arguments and started from the default config, so the replica count never applied either. Members now run the script in place of the entrypoint. A member always gets the current panel's script, and a formed cluster restarts once (leader last) when the script or peer list changes.
- **Containers on Docker nodes with ufw could not reach the agent's KV, queue, config and S3 gateway listeners.** The rules returned to an INPUT chain that drops by default; they are ACCEPT now.
- **Forced promotion was refused almost every time.** The lost primary's proxies fail health checks, and each check holds the service slot for a few seconds. The promotion now waits up to 90 s for such checks; a running deployment still refuses at once.
- **`REDIS_READ_URL` was refused on databases that keep HAProxy** (any environment with a Podman node, which has no agent forwarder yet). The proxy now serves the read port too: replicas whose link is up, otherwise the primary.
- **The promotion view showed `offline_since` for online nodes.** It is now shown only for offline ones.
- **A replica could not resolve a primary whose traffic was withdrawn** (it had exited once; health checks restore it, but not while a deployment holds the service), so a deployment right after a promotion waited 10 minutes and then copied again in vain. Database member aliases now stay reachable while withdrawn; only the slug needs a routed instance.
- **A restarted PostgreSQL replica went back to the primary of the deployment that created it,** cascading from another replica after a switchover, and the promotion check then read that as "the primary is alive" and refused for good. A restart of the same container now keeps the primary the agent last set, and the agent reports the replica's upstream, so only streaming from the primary counts.
- **A replica that was ahead of the promoted one was only marked to be copied again;** nothing copied it until someone deployed. The promotion now queues that copy.

The Linux-only test packages (agent, configsrv with two Valkey cells, dataplane, vipdns, capabilities, databases, dbexternal, objectstorage) passed in a Linux container on the control node.

## Round 5 (2026-11-24): migration, read standbys, Podman forwarder, city headers

Same five hosts, candidates v0.2.1-rc.25 to rc.30.

| Scenario | Result |
| --- | --- |
| Single-node storage (40 seeded objects, a writer once a second) migrated to a 3-member cluster | Done in 91 s: forming 11 s, 1084 objects (35 MB) copied, two diff passes (31 and 8 objects), final pass, cutover. All 40 seeded objects read back with matching MD5; 1160 objects listed; the old storage kept as a 7-day archive. The writer got `403` for about 16 s after cutover (old key revoked until its redeploy finished, the documented window) |
| Read standby on the application's node | Reads through `BERTH_S3_READ_ENDPOINT` 200, writes through it 403, writes through the normal endpoint 200; the standby reached `read_status: ready` (a verified read and a refused write) |
| Agent forwarder on Podman | Podman nodes report the forwarder; the replicated Redis moved from HAProxy to forwarder mode once the applications were redeployed (the console names the containers still on the old resolver); `REDIS_URL` reaches the primary and `REDIS_READ_URL` a replica from a Podman node, 0 failed writes |
| Queue `route_to_consumers` | With the option on, a send from dock without a region went to pod2, the only cell with a consumer, and was pulled there; without it, the message stayed in dock's cell |
| City-level location headers | City Lite (127 MB) loaded on all ingress nodes in 30–60 s; city, region and coordinates set, forged client values replaced; with city off the request headers are exactly as before; the country header keeps coming from Country Lite and only with routing on |
| Header cost per request (2 vCPU, real databases) | Country lookup 0.8 µs, city lookup 1.1 µs (2.0 before), the whole location step 4.4–4.8 µs (8.5 before), 4 allocations |
| GitHub App from the new-service wizard | Reloaded the page (`/new?`) without starting: the create form was nested inside the wizard's form. Fixed; the flow returns to the wizard |

Defects found and fixed this round: the nested GitHub App form; the client IP's trusted CIDR lists parsed on every request; City Lite replacing the country database (the country could change); a failed S3 gateway dial undone by the next probe (2 in 20 Linux test runs); a flaky deploy test that raced its failure event.

## Round 6 (2026-11-24): what rounds 4 and 5 left untested

Same five hosts, candidates v0.2.1-rc.31 and rc.32. Two writers (one on a Podman node, one on a Docker node) put a 32 KB object into the clustered storage once a second throughout.

| Scenario | Result |
| --- | --- |
| Storage observability | Capacity per member, the gateway's member picks, write amplification (3.16 with 3 replicas) and per-host edge traffic shown in the API and the console |
| `storage_member_offline` alert (rule window shortened for the test) | One member stopped: fired at 11:19:08, resolved at 11:21:08 after it returned |
| Rolling back a migration to the single-node storage | About 4 minutes; all 40 seeded objects read back with matching MD5, 6042 objects listed. The writer got `403` for about 54 s, then recovered without a redeploy once the gateway picked up the new key |
| Deleting the archive | A wrong confirmation is 422; the right one deletes it |
| Removing a member of a 3-member cluster | Refused: "A storage cluster keeps at least 3 members. Replace this member instead." |
| Replacing a member under writes (about 35,000 objects, 880 MB) | 31 minutes: new member started and joined in 23 s, old member removed 6 s later, repair copied the missing replicas, then the older members restarted one at a time to learn the new member's address and a final repair found nothing left. Each writer had 2 failed writes (`503` for about 5 s while the restarted leader was replaced) out of about 2000. All 11,935 objects the Podman writer acknowledged since it started at 08:40 UTC read back with matching MD5 |
| Queue spill | With dock's own cell stopped, a send from dock with `spill` went to another region's cell (`spilled_from: dock`); without `spill`, 503 |
| Region relabel | Moving a node to another region reaches the agents' queue routing in about 1 s, both ways |
| WAF logs | Platform WAF events in the API, the CLI and the console's new **Logs** tab |
| CLI | WAF rule add (a path blocked with 403), switch to log only (200) and remove; bucket CDN cache set and purge; registry check; `queue list --region` |
| Console on the real panel | Regional KV, storage cluster, WAF logs, read standby and PostgreSQL pages render the real data with no console errors |

Defects found and fixed this round:

- **The CLI showed only "API returned HTTP 409"** for this round's error codes (`quorum`, `cluster_busy` and 25 more): it prints the panel's message only for codes it knows. Every code the panel documents is now in the CLI's list, and a test fails when one is missing.
- **A storage repair never finished under steady writes.** Each round found the objects written during the previous one, so a round never came back empty, and the cluster refused other changes (`cluster_busy`) for about 25 minutes. Repair now finishes when a round repairs no more than the round before (from the second round on), as long as nothing is undecidable or unrecoverable.

Still not verified on real hosts: the S3 gateway moving to another member while a node is lost (covered by tests); reads served by the nearest member (unit tests only); Cloudflare's `cf-ipcity` header (needs a zone-level managed transform); building a private repository and pulling a private ghcr.io image (need a GitHub App and a token from the owner).

## Open items and known limits

None of these block 0.2.0; they are in the release notes or the docs.

- **Operator stops do not survive a panel restart**: an instance stopped with `podman stop` / `docker stop` is started again after the panel restarts; fixing it needs a storage or protocol change. (Changed since: the agent remembers the stops it sees; see "Engine restarts and stops by hand" in ARCHITECTURE.md.)
- **Limits of the PostgreSQL panel store**: no panel move, no in-panel self-update and no panel backups; run `pg_dump` yourself and back up `master.key` and `ca/`.
- **PITR is phase 1 only**: production environments on PostgreSQL 15–18 only; MySQL, MongoDB, restore drills and archive encryption are not done.
- **The control node still needs Docker**: worker and ingress nodes can all be Podman ([#109](https://github.com/evumi/berth/issues/109), CONTAINER-ENGINE-PLAN phase 6).
- **No migration tool for switching a node between Docker and Podman**: drain, uninstall and reinstall (CONTAINER-ENGINE-PLAN phase 5).
- **A single-copy database with external access** still moves by volume copy (a short outage) while its port is reserved on the node.
- **gVisor on Podman needs a second API service**: the upstream fix (2026-10-19) is not in a Podman release yet; once it is, the service can go. Existing Podman nodes must re-run the node installer to get it.
- **After upgrading, applications on Podman nodes must be redeployed once** before a replicated Redis leaves HAProxy for the agent forwarder; the console names them.
- **Migration to a cluster, and rolling one back, has a short `403` window** for bound applications (old keys revoked until their redeploy finishes or the gateway picks up the new key; about 16 s for a migration and 54 s for a rollback here).
- **Restarting a storage cluster's leader costs a few seconds of `503` on writes** while a new leader is elected (1–2 writes per writer here). It happens when the leader's node is lost and during the rolling restart after a replace or a panel upgrade.
- **An agent self-update cuts requests in progress on the agent's per-network listeners** (config, KV, queues and the S3 gateway); the edge and panel relay listeners are handed over. One write was cut here. AWS SDKs retry such requests; a plain `curl` does not.
- **Private ghcr.io images need a registry credential** (a classic token with `read:packages`); the GitHub App's authorization does not cover them.
- **Forced promotion is manual for PostgreSQL and MySQL**: when a primary's node is lost, writes wait (ProxySQL holds them; PgBouncer fails them) until an owner promotes a replica, at the earliest after `--offline-grace`. Redis fails over by itself after the same grace and fails writes meanwhile.
- **Two databases of the same kind linked to one application without a prefix**: the later link overwrites `<KIND>_URL` (and now `<KIND>_READ_URL`). Only links that cross a project are refused.
- **The storage cluster is no longer labelled beta in Berth.** Upstream VaultS3 5.0.16 still calls its clustering beta, and a long soak, growing to 5 members and an engine upgrade have not been run on real hosts yet.

## Cost

All Vultr resources (instances, VPC, firewall group, temporary SSH key) were deleted through the API after rounds 1 and 2, and instances, vpcs, firewalls, ssh-keys, blocks, snapshots and reserved-ips were confirmed empty. The Vultr API key stayed on the operator machine and was never written to cloud-init, remote hosts, code or this report.

| Round | Nodes | Duration | Cost |
| --- | --- | --- | --- |
| Round 1 (v0.1.38 baseline and candidates) | ctl, pod, dock about 2.2–2.75 h each; pod2–pod4 about 0.5 h each | Peak of 6 hosts | About $0.25 (pending bill $0.36) |
| Round 2 (panel move, offline, backups, PITR, #112) | 4 hosts | 2026-11-23 13:14–19:36 UTC, about 6.4 h | About $0.69 (at most about $0.76 billed by whole hours) |

Every host was vc2-2c-4gb at $0.027 per hour. The round 3 and 4 hosts were kept for hands-on testing after the rounds; their cost will be added once they are deleted.

## Release

All fixes and features were squash-merged in [PR #156](https://github.com/evumi/berth/pull/156). Two flaky tests exposed by the release pipeline were fixed in [#157](https://github.com/evumi/berth/pull/157) and [#158](https://github.com/evumi/berth/pull/158), and then [v0.2.0](https://github.com/evumi/berth/releases/tag/v0.2.0) was released (minisign signature and SHA-256 verified).

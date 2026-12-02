# Idle footprint

What an idle Berth control node costs, how to measure it, and how to tune it. Issue #93
reported ~360 MB "with no deployments"; this page records where that memory goes and the
baseline to compare against when a change might regress it.

## What "Berth" memory is made of

The nodes page (memory breakdown) groups these under **Berth**: the panel's and the agent's
resident sets (`VmRSS`), Traefik, the east-west proxies and the registry (container memory
from Docker stats). buildkitd is shown separately under builds and is stopped after 15 idle
minutes; the dataplane, Headscale and other processes count as **other**. On a single host
with no deployments the two Go processes account for roughly 100 MB of it; the rest is
Traefik, the registry (when `--registry` is on), Headscale and any proxies still running.

`VmRSS` includes the executable's file-backed pages (`RssFile`). Those pages are shared page cache
that the kernel can reclaim, whereas `RssAnon` in `/proc/<pid>/status` is the process's own memory.
`berth-builder` (BuildKit/Railpack/go-git) is split into an on-demand binary that exits when idle,
so it holds 0 B of RAM outside builds; Route 53 uses a stdlib AWS SigV4 + XML client instead of
`aws-sdk-go-v2`.

## Baseline (2026-11-12)

Measured on Linux arm64 (Alpine container in a 6-CPU, 12 GiB VM), Go 1.26.10, `CGO_ENABLED=0`,
a fresh data directory, panel with `--no-acme --template-catalog-url off`, and one enrolled
ingress agent with no deployments (no Traefik, so the agent retries unconfirmed routes every
15 s, which inflates its CPU slightly). Figures taken about 5 minutes after start, before and
after the fixes for #93, from two containers run side by side:

| Process | Metric | Before | After |
|---|---|---|---|
| berth-panel | VmRSS (RssAnon + RssFile) | 62.6 MB (27.4 + 35.1) | 61.1 MB (25.5 + 35.7) |
| berth-panel | Go heap in use / allocated | 21.6 / 18.2 MB | 10.3 / 6.7 MB |
| berth-panel | Go runtime Sys | 40.6 MB | 28.0 MB |
| berth-panel | goroutines | 53 | 54 |
| berth-panel | CPU (60 s profile) | 0.67 % | 0.28 % |
| berth-panel | CPU time over the first ~5 min | 2.60 s | 1.45 s |
| berth-agent | VmRSS (RssAnon + RssFile) | 42.4 MB (14.4 + 28.0) | 42.8 MB (15.1 + 27.8) |
| berth-agent | Go heap in use | 10.2 MB | 9.9 MB |
| berth-agent | goroutines | 52 | 52 |
| berth-agent | CPU (60 s profile) | 0.82 % | 0.67 % |

The heap saved in the panel was mostly never touched (a fresh channel buffer is zeroed
memory from the OS), so RSS barely moves at idle; it stops counting against the GC's heap goal
and the soft memory limit, and it would have become resident as soon as the channels filled.

What the profiles showed and what changed:

| Finding | Evidence | Change |
|---|---|---|
| Log drain intake preallocated 40,000 item slots | 7.0 MB, 38 % of idle heap (`logdrains.New`) | channel of pointers (8 B per slot) |
| Runtime log queue preallocated 20,000 line slots | 3.1 MB, 17 % of idle heap (`runtimelogs.New`) | channel of pointers |
| SQLite connections closed and reopened between bursts (default 2 idle of 8 open) | 35 % of idle panel CPU in `dsnConnector.Connect` → `sqlite3ReadSchema` | keep up to 8 idle, close after 5 idle minutes |
| Disabled WAF and Moe plugin loops woke every second to `os.RemoveAll` their runtime dir | both `run` loops in the idle agent CPU profile | remove once, then sleep until `Set` |

Keeping up to 8 idle SQLite connections trades a little RSS outside the Go heap for that CPU:
each connection holds its own parsed schema and page cache (SQLite's default cache is up to
2 MiB, filled only by reads). On a quiet panel only the connections used within the last
5 minutes stay open.

Regression guards: `TestIntakeQueuesPointers` (logdrains), `TestQueueHoldsPointers`
(runtimelogs), `TestPoolKeepsConnectionsBetweenBursts` (store/sqlite), `TestDisabledLoopSleeps`
(wafplugin, moeplugin), `TestPanelHasNoAWSSDKDependency` (`internal/panel/certs`), and
`TestAgentHasNoBuilderDependencies` (`cmd/berth-agent`).

## Binary / `RssFile` footprint reduction (2026-12-02)

Stripped Linux arm64 binaries (`CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "-s -w"`):

| Binary | Before | After | Delta | Notes |
|---|---|---|---|---|
| `berth-panel` | 65.60 MB (62.56 MiB) | 60.62 MB (57.81 MiB) | −4.98 MB (−7.6 %) | Replaced `aws-sdk-go-v2` + `smithy-go` + lego route53 with stdlib SigV4 + XML (`internal/panel/certs/route53_client.go`) |
| `berth-agent` | 38.34 MB (36.56 MiB) | 25.95 MB (24.75 MiB) | −12.39 MB (−32.3 %) | Split BuildKit, Railpack, `go-git`, `containerd`, and transitive OTel SDK into `berth-builder` |
| **Combined resident** | **103.94 MB (99.13 MiB)** | **86.57 MB (82.56 MiB)** | **−17.37 MB (−16.7 %)** | Resident binaries on an idle control node |
| `berth-builder` | — | 29.43 MB (28.06 MiB) | on-demand (0 B RAM idle) | Spawned by `berth-agent` on first build / cache prune; exits automatically after idle grace once no `buildkitd` daemons remain |

## Measuring

Start the panel and the agent with `--pprof 127.0.0.1:<port>` (loopback only, off by default),
for example by adding it to `BERTH_PANEL_EXTRA_ARGS` / `BERTH_AGENT_EXTRA_ARGS` and restarting.
Let the processes settle for a few minutes, then run the following. It uses the panel on
`127.0.0.1:6060`; for the agent use its own port (for example `--pprof 127.0.0.1:6061`) and
`berth-agent` as the unit:

```sh
unit=berth-panel port=6060   # agent: unit=berth-agent port=6061
pid=$(systemctl show -p MainPID --value $unit)
grep -E 'VmRSS|RssAnon|RssFile' /proc/$pid/status
curl -s "http://127.0.0.1:$port/debug/pprof/heap?debug=1" | grep -E '^# (HeapInuse|HeapAlloc|Sys) '
curl -s "http://127.0.0.1:$port/debug/pprof/goroutine?debug=1" | head -1
curl -so heap.pb.gz "http://127.0.0.1:$port/debug/pprof/heap?gc=1"
curl -so cpu.pb.gz "http://127.0.0.1:$port/debug/pprof/profile?seconds=60"
go tool pprof -sample_index=inuse_space -top heap.pb.gz
go tool pprof -top -cum cpu.pb.gz
```

`systemctl status` reports the unit's cgroup memory, which also counts page cache the
process read (the database, agent binaries served from `/downloads/`); it is larger than RSS
and mostly reclaimable. Compare RSS and heap figures with the table above, not cgroup totals.

## Tuning

The Go binaries set a soft memory limit when `GOMEMLIMIT` is not set: 128 MiB for `berth-panel`,
128 MiB for `berth-agent`, and 256 MiB for `berth-builder`. Below it the GC follows `GOGC`
(default 100: the heap may grow to twice the live heap before a collection); near it the GC
collects harder and returns memory to the OS after bursts such as logins (argon2id, 64 MiB each)
or builds.

Set them in the unit's environment file (`/etc/berth/panel.env`, `/etc/berth/agent.env`) and
restart the service:

- `GOMEMLIMIT=96MiB` lowers the target on small hosts. Keep it well above the live heap
  (`HeapInuse` after a GC): a limit below it makes the GC run continuously, capped at about half
  a CPU. `GOMEMLIMIT=off` removes the limit.
- `GOGC=50` trades some CPU for a smaller heap between collections; the default suits most hosts.
- `GOMAXPROCS` defaults to the CPUs available to the process (cgroup-aware); lowering it on a
  large host slightly reduces per-P caches and GC worker threads.

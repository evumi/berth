---
nav: Performance & QPS benchmark
summary: Real-host QPS numbers on 2 vCPU / 4 GB nodes across HTTP, PostgreSQL, Redis, built-in KV, Edge Cache, WAF, and OpenTelemetry
---
# Performance & QPS benchmark

How many QPS can Berth handle on budget 2 vCPU / 4 GB Linux servers, and what actually happens when you turn on Edge HTTP Cache, WAF, and OpenTelemetry? We ran **167 benchmark runs (1.69M+ requests)** on five real Vultr Tokyo `2 vCPU / 4 GB` VMs (mixed Docker and Podman + gVisor) so you can see the numbers at a glance.

**These numbers were measured on v0.3.1.** Later versions brought more performance work and the full benchmark has not been repeated, so treat them as a guide rather than results for the current version.

## At-a-glance QPS summary {#summary}

Every public figure below goes end-to-end through **HTTPS TLS 1.3 → Traefik v3 → Berth Edge** (measured on `v0.3.1`; all four bottlenecks uncovered during testing were fixed in `v0.3.2`, noted below).

| Workload | Peak QPS | Typical Latency (P50) | Max Tested Concurrency | Unexpected Errors | Plain-English Takeaway |
|---|---:|---:|---:|---:|---|
| **Edge Cache HIT (2 ingress nodes)** | **6,484 QPS** | 8.53 ms | c=256 | 0.00% | Two 2 vCPU VMs serve ~6.5k HTTPS QPS; 256 concurrent misses hit origin once |
| **Edge Cache HIT (1 ingress node)** | **4,467 QPS** | 6.08 ms | c=256 | 0.00% | **2.1×–2.4× faster** than origin with half the latency |
| **Direct LAN `/ping` (no Edge)** | **4,013 QPS** | 28.9 ms (c=128) | c=256 | 0.00% | Single-replica Bun (1.5 vCPU + gVisor) internal ceiling |
| **Public HTTPS `/ping`** | **2,862 QPS** | 2.08 ms (c=1) / 10.0 ms (c=32) | c=512 | 0.00% | Only **+1.28 ms** over direct LAN; `v0.3.2` raises idle pool 32 → 256 |
| **WAF Custom Go Rule Block** | **2,334 QPS** | ~1.46 ms (c=1) | c=64 | 0.00% | Drops `/wp-admin` probes in Go ahead of Coraza; 34k blocks merge into 3 events |
| **Built-in Project KV Read** | **1,544 QPS** | 2.96 ms (c=1) / 18.9 ms (c=32) | c=256 | 0.00% | Local node bridge (Valkey) — faster than cross-node Redis, zero errors |
| **Managed Redis 7 Read / Write (AOF)** | **1,436 / 1,539 QPS** | 3.84 ms (c=1) / 20.1 ms (c=32) | c=256 | 0.00% | Cross-node 0.5 vCPU Redis with AOF enabled, zero errors at c=256 |
| **Managed PostgreSQL 17 Read / Write** | **798 / 919 QPS** | 5.82 ms (c=1) / 36.8 ms (c=32) | c=256 | 0.00% | 1 vCPU PG + PgBouncer hits **862 QPS** with 2 app replicas, 0% errors |
| **Mixed Full-Stack `/mix` (Redis + PG)** | **648 QPS** (2 replicas **701 QPS**) | 7.83 ms (c=1) / 46.2 ms (c=32) | c=256 | 0.00% | One Redis read + one PostgreSQL query per request (typical dynamic API / SSR) |
| **Everything On (Cache + WAF + OTel 10%)** | Dynamic **563 QPS** / Cached **3,358 QPS** | Dynamic 11.2 ms (c=1, **+3.3 ms**) | c=128 | 0.00% | Full security + observability costs ~11%–17% throughput on a dedicated ingress |

## Hardware & how we tested {#setup}

Each layer ran on its own dedicated **2 vCPU / 4 GB** Vultr Tokyo VM (~$0.027/hr each) over a `10.77.0.0/24` VPC so nothing fought for CPU and home-network latency never skewed the results:

- **Dedicated load generator**: a Go closed-loop load generator on `dock2` making strict TLS 1.3 requests over public ingress IPs.
- **Dedicated ingress**: `pod` (Podman 6.2 + gVisor) running Traefik v3, Berth Edge, HTTP Cache, `berth-waf`, and Edge Tracing.
- **Dedicated app & databases**: `dock` running a Bun 1.4.3 app (1.5 vCPU); `pod2` running managed PostgreSQL 17.11 (1.0 vCPU / 512 MB + PgBouncer) and managed Redis 7.4.11 (0.5 vCPU / 256 MB, AOF on).
- **Dataset & timing**: 10,000 indexed PostgreSQL rows, 1,000 keys each in Redis and built-in KV; 2 s warmup + 8 s sampling per run, using `Server-Timing` to separate upstream app/DB time from Edge/WAF time. See [Platform Architecture](/docs/platform/architecture) and [Podman engine](/docs/platform/podman) for topology details.

## HTTP, PostgreSQL, Redis & built-in KV {#core}

| Workload (1× Edge HTTPS unless noted) | c=1 | c=8 | c=32 | c=64 | c=128 | c=256 | Peak QPS |
|---|---:|---:|---:|---:|---:|---:|---:|
| **Direct LAN `/ping`** (no Edge) | 960 QPS / 0.94 ms | 3,546 QPS / 1.96 ms | 3,392 QPS / 8.23 ms | 3,430 QPS / 16.8 ms | **4,013 QPS** / 28.9 ms | 3,118 QPS / 73.9 ms | **4,013** |
| **Public HTTPS `/ping`** | 446 QPS / 2.08 ms | 2,120 QPS / 3.32 ms | **2,862 QPS** / 10.0 ms | 2,264 QPS / 24.2 ms | 1,617 QPS / 64.1 ms | 1,215 QPS / 148 ms | **2,862** |
| **PostgreSQL 17 indexed read** | 161 QPS / 5.82 ms | 588 QPS / 12.3 ms | **798 QPS** / 36.8 ms | 770 QPS / 77.1 ms | 764 QPS / 142 ms | 707 QPS / 286 ms | **798** |
| **PostgreSQL 17 random write** | — | 530 QPS / 14.2 ms | 791 QPS / 38.9 ms | 764 QPS / 75.2 ms | **919 QPS** / 123 ms | — | **919** |
| **PostgreSQL 17 hot-row write** | — | **406 QPS** / 16.6 ms | 215 QPS / 103 ms | 226 QPS / 250 ms | 224 QPS / 509 ms | — | **406** |
| **Managed Redis 7 read** | 238 QPS / 3.84 ms | 1,058 QPS / 6.90 ms | **1,436 QPS** / 20.1 ms | 1,189 QPS / 47.4 ms | 954 QPS / 114 ms | 831 QPS / 242 ms | **1,436** |
| **Managed Redis 7 write (AOF)** | — | — | 1,434 QPS / 21.0 ms | **1,539 QPS** / 39.9 ms | 1,252 QPS / 85.4 ms | — | **1,539** |
| **Built-in Project KV read** | 311 QPS / 2.96 ms | 1,080 QPS / 6.80 ms | **1,544 QPS** / 18.9 ms | 1,312 QPS / 46.9 ms | 1,027 QPS / 108 ms | 995 QPS / 226 ms | **1,544** |
| **Mixed `/mix` (Redis + PG)** | 124 QPS / 7.83 ms | 472 QPS / 15.8 ms | **648 QPS** / 46.2 ms | 627 QPS / 101 ms | 642 QPS / 191 ms | 634 QPS / 344 ms | **648** |

- **PgBouncer stays rock-solid**: zero errors up to `c=256` with only 183 MB peak Postgres RAM. A 1 vCPU Postgres tops out around **850–920 QPS**; scaling to 2 app replicas lifted `/pg/read` to **862 QPS** and `/mix` to **701 QPS**.
- **Connection pool fix in `v0.3.2`**: the `v0.3.1` dip past `c=32` was caused by Edge's `MaxIdleConnsPerHost: 32` cap. `v0.3.2` raises both Edge and Traefik to **`256`** (`MaxIdleConns: 1024`) and predicts Podman lazy-bridge gateway endpoints for container #1 KV/config injection.

## Edge HTTP Cache speedup {#cache}

Return a normal `Cache-Control: public, max-age=60` header and Berth Edge serves straight from memory LRU:

| Mode (`GET /cached`) | c=1 | c=8 | c=32 | c=64 | c=128 | c=256 |
|---|---:|---:|---:|---:|---:|---:|
| **Cache OFF (origin)** | 410 QPS / 2.26 ms | 1,693 QPS / 4.14 ms | 2,171 QPS / 12.6 ms | 2,056 QPS / 26.6 ms | 1,682 QPS / 60.1 ms | — |
| **Cache ON (1× 2 vCPU ingress)** | **917 QPS** / 1.00 ms | **3,725 QPS** / 1.84 ms | **4,467 QPS** / 6.08 ms | **4,114 QPS** / 12.4 ms | **3,993 QPS** / 25.2 ms | **3,100 QPS** / 62.2 ms |
| **Cache ON (2× 2 vCPU ingress)** | — | — | — | **6,484 QPS** / 8.53 ms | **5,158 QPS** / 18.4 ms | **3,420 QPS** / 40.8 ms |

Single-node throughput jumps **2.1×–2.4×**, P50 latency drops in half, and P99 drops **81%**. At TTL expiry under 256 concurrent clients, Berth served **24,903 HITs with only 1 origin MISS** thanks to built-in singleflight collapsing.

## WAF overhead & practical tips {#waf}

`berth-waf` runs in an isolated sandbox (see [Optional Plugins](/docs/platform/plugins)). Under Paranoia 1 + `api_compat: true`, SQLi, XSS, and traversal attacks get **403** while normal GET/JSON REST requests return **200**.

| Workload | Concurrency | WAF OFF | WAF P1 (`fail_open`) | WAF P1 (`fail_closed`, `v0.3.1`) | WAF P2 + Phase 3 (`fail_open`) |
|---|---:|---:|---:|---:|---:|
| **`GET /ping`** | c=1 | 446 QPS / 2.08 ms | 198 QPS / 4.77 ms (+2.4 ms) | 162 QPS / 5.84 ms (0% 503) | 148 QPS / 6.33 ms (+3.9 ms) |
| **`GET /ping`** | c=32 | 2,862 QPS / 10.0 ms | 1,898 QPS / 14.7 ms | 220 QPS (87.6% 503) | 1,654 QPS / 16.0 ms |
| **`GET /mix`** | c=32 | 648 QPS / 46.2 ms | 615 QPS / 51.1 ms | 214 QPS (88.7% 503) | 564 QPS / 53.9 ms |
| **`POST 64B JSON`** | c=1 | — | 70.9 QPS / 13.4 ms (+5.5 ms) | 59.7 QPS / 15.6 ms (0% 503) | — |
| **`POST 3.6KB JSON`** | c=1 | — | 14.2 QPS / 69.2 ms (+60 ms) | 10.7 QPS (24.6% 503) | — |

- **Custom Go Rules are blazing fast**: blocking `/wp-admin` probes ran at **2,334 QPS** ahead of Coraza with zero engine slot usage.
- **Fixed in `v0.3.2`**: `v0.3.1` had only 2 instant-reject slots on default `cpu_limit=1` and a 6 ms/KiB body budget. `v0.3.2` raises concurrency to `min(max(cpu*4, 4), 64)`, adds a **256-deep FIFO wait queue**, raises JSON body timeouts to **`20 ms/KiB` (rounded up)**, and exposes queue counters on `/_berth/metrics`.

## OpenTelemetry & tracing cost {#otel}

When using `berth-otel` and Edge Tracing (see [OpenTelemetry](/docs/platform/otel)), **sampling ratio makes all the difference**:

| Workload | Concurrency | OTel OFF | 100% Sampling | 100% Delta | 10% Sampling (`v0.3.2` default) | 10% Delta |
|---|---:|---:|---:|---:|---:|---:|
| **`GET /ping`** | c=1 | 446 QPS / 2.08 ms | 344 QPS / 2.53 ms | -22.9% / +0.45 ms | **441 QPS / 2.09 ms** | **-1.1% / +0.01 ms** |
| **`GET /ping`** | c=32 | 2,862 QPS / 10.0 ms | 1,681 QPS / 15.6 ms | -41.3% | **2,363 QPS / 11.8 ms** | -17.5% |
| **`GET /mix`** | c=8 | 472 QPS / 15.8 ms | 373 QPS / 19.3 ms | -20.9% | **476 QPS / 15.8 ms** | **~0%** |
| **`GET /mix`** | c=32 | 648 QPS / 46.2 ms | 519 QPS / 58.3 ms | -19.9% | **579 QPS / 50.8 ms** | **-10.6%** |
| **`GET /mix`** | c=128 | 642 QPS / 191 ms | 556 QPS / 206 ms | -13.3% | **590 QPS / 197 ms** | **-8.1%** |

- **10% (`0.1`) is the sweet spot** (now the production default in `v0.3.2`): virtually zero low-load latency cost (**+0.01 ms**), only **8%–10%** peak throughput cost, while the node still keeps **100% of error traces and slow traces (≥ 500 ms)**.
- **Zero drops**: across 124,557 spans / 1,230 gzip OTLP batches, `berth-otel` had **0 dropped spans and 0 rate-limit 429s**, with complete 4-span cross-node waterfalls (`Edge → App → Redis / PG`) and error fingerprinting.

## Full stack combined & sizing rules {#fullstack}

With **Edge Cache + WAF P1 + OTel 10% + Edge Tracing** all enabled together:

| Workload | Concurrency | Bare Edge | Full Stack (Dedicated Ingress) | Full Stack (Ingress + App Colocated on 2 vCPU) |
|---|---:|---:|---:|---:|
| **`GET /mix` (dynamic)** | c=1 | 124 QPS / 7.83 ms | **83.2 QPS / 11.2 ms** (+3.3 ms) | — |
| **`GET /mix` (dynamic)** | c=64 | 627 QPS / 101 ms | **560 QPS / 111 ms** (-10.7%) | **375 QPS / 158 ms** (-40.2%) |
| **`GET /mix` (dynamic)** | c=128 | 642 QPS / 191 ms | **563 QPS / 211 ms** (-12.3%) | **373 QPS / 310 ms** (-41.9%) |
| **`GET /cached` (cached)** | c=64 | 4,114 QPS / 12.4 ms | **3,358 QPS / 16.7 ms** (-18.4%) | — |

Three quick sizing rules to keep in mind:

1. **Don't colocate ingress/WAF and busy apps on the same 2 vCPU VM**: sharing 2 cores dropped dynamic `/mix` throughput by **33%** (560 → 375 QPS). Dedicate a separate small VM to ingress once traffic grows.
2. **Use Edge HTTP Cache wherever you can**: one 2 vCPU ingress handles **4,467 QPS** cached (**3,358 QPS** even with WAF + OTel enabled).
3. **Scale the actual bottleneck**: a 1 vCPU PostgreSQL peaks near **800–920 QPS** — upgrade DB CPU or add a read replica before adding app replicas, and put noisy scanner paths in **WAF Custom Go Rules** (2,300+ QPS) ahead of Coraza.

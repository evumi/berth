# Berth Real-Host Performance & QPS Benchmark

**English** | [简体中文](BENCHMARK.zh-CN.md)

The most common question before self-hosting a PaaS is simple: **how many QPS can Berth actually handle on cheap 2 vCPU / 4 GB VPS nodes — and how much does turning on Edge Cache, WAF, and OpenTelemetry really cost?**

To answer with real numbers instead of guesses, we ran **167 benchmark runs (1,692,629 measured requests)** on a real 5-node cluster (Vultr Tokyo, five `2 vCPU / 4 GB` VMs mixing Docker and Podman + gVisor) covering raw HTTP, managed PostgreSQL 17, managed Redis 7, built-in Project KV, Edge HTTP Cache, Coraza WAF, OpenTelemetry (`berth-otel`), and the full stack combined.

> These measurements were captured on **`v0.3.1`** (2026-12-03). Four bottlenecks surfaced directly by this benchmark — Edge/Traefik `32`-connection idle pool caps, instant-reject WAF slots, tight 3.6 KiB JSON body timeout budgets, 100% default production OTel sampling, and Podman lazy-bridge first-container KV endpoints — were fixed in **[`v0.3.2`](https://github.com/evumi/berth/releases/tag/v0.3.2)**. Each section notes both the measured baseline and what `v0.3.2` improves.

---

## At-a-Glance QPS Cheat Sheet

Every public number below goes end-to-end through **HTTPS TLS 1.3 + Traefik v3 + Berth Edge**:

| Workload | Peak QPS | Typical Latency (P50) | Max Tested Concurrency | Unexpected Errors | Plain-English Takeaway |
|---|---:|---:|---:|---:|---|
| **Edge HTTP Cache HIT (2 ingress nodes)** | **6,484 QPS** | 8.53 ms | c=256 | 0.00% | Two tiny 2 vCPU nodes push ~6.5k HTTPS QPS; 256 concurrent misses collapse to 1 origin hit |
| **Edge HTTP Cache HIT (1 ingress node)** | **4,467 QPS** | 6.08 ms | c=256 | 0.00% | **2.1×–2.4× faster** than uncached origin with half the latency |
| **Direct Internal East-West `/ping` (no Edge)** | **4,013 QPS** | 28.9 ms (c=128) | c=256 | 0.00% | Raw single-replica Bun (1.5 vCPU + gVisor) ceiling inside the cluster |
| **Public HTTPS `/ping` (1 ingress node)** | **2,862 QPS** | 2.08 ms (c=1) / 10.0 ms (c=32) | c=512 | 0.00% | Only **+1.28 ms** overhead over direct LAN; `v0.3.2` raises idle pool from 32 → 256 |
| **WAF Custom Go Rule Block (`/wp-admin`)** | **2,334 QPS** | ~1.46 ms (c=1) | c=64 | 0.00% | Blocks scanners natively in Go without touching Coraza; 34k blocks merge into 3 events |
| **Built-in Project KV Read (local Valkey)** | **1,544 QPS** | 2.96 ms (c=1) / 18.9 ms (c=32) | c=256 | 0.00% | Served on the local node bridge — faster than cross-node Redis, zero errors at c=256 |
| **Managed Redis 7 Read / Write (AOF on)** | **1,436 / 1,539 QPS** | 3.84 ms (c=1) / 20.1 ms (c=32) | c=256 | 0.00% | Cross-node 0.5 vCPU Redis with AOF enabled stays error-free at c=256 |
| **Managed PostgreSQL 17 Read / Random Write** | **798 / 919 QPS** | 5.82 ms (c=1) / 36.8 ms (c=32) | c=256 | 0.00% | 1 vCPU PG + PgBouncer pooling reaches **862 QPS** with 2 app replicas, 0% error at c=256 |
| **Full-Stack Dynamic API `/mix` (Redis + PG)** | **648 QPS** (2 replicas **701 QPS**) | 7.83 ms (c=1) / 46.2 ms (c=32) | c=256 | 0.00% | Realistic SSR / CRUD API hitting both Redis and PostgreSQL per request |
| **Everything On (Cache + WAF P1 + OTel 10%)** | Dynamic **563 QPS** / Cached **3,358 QPS** | Dynamic 11.2 ms (c=1, **+3.3 ms**) | c=128 | 0.00% | Full security + observability stack adds ~3.3 ms and ~11%–17% throughput cost on a dedicated ingress |

---

## Hardware & Test Setup (No Synthetic Shortcuts)

To avoid laptop-to-datacenter RTT noise and prevent components from fighting for the same CPU cores, each tier got its own dedicated **2 vCPU / 4 GB** Vultr Tokyo VM (`vc2-2c-4gb`, ~$0.027/hr) connected over a `10.77.0.0/24` VPC:

- **`ctl` (Docker)**: `berth-panel` control plane only.
- **`dock2` (Docker + gVisor)**: standalone Go closed-loop load generator (`bench-loadgen`) hitting public HTTPS TLS 1.3 domains with strict certificate validation.
- **`pod` (Podman 6.2 + gVisor)**: dedicated ingress running Traefik v3 + Berth Edge + HTTP Cache + `berth-waf` + Edge Tracing.
- **`dock` (Docker + gVisor)**: `bench-app` (Bun 1.4.3, 1.5 vCPU limit).
- **`pod2` (Podman + gVisor)**: managed PostgreSQL 17.11 (1.0 vCPU / 512 MB + PgBouncer 1.26.1) and managed Redis 7.4.11 (0.5 vCPU / 256 MB, AOF enabled).

Dataset: 10,000 indexed rows in PostgreSQL, 1,000 keys in Redis and built-in KV. Each run uses **2 s warmup + 8 s steady-state sampling** and parses `Server-Timing: berth-upstream` on every response to split upstream app/DB time from edge/WAF overhead.

---

## 1. Raw HTTP, PostgreSQL, Redis, Built-in KV & Scaling

### Raw HTTP: Direct Internal vs Public HTTPS Edge

| Path | c=1 | c=8 | c=32 | c=64 | c=128 | c=256 | c=512 | Errors |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| **Direct LAN `/ping`** (no Edge) | 960 QPS / 0.94 ms | 3,546 QPS / 1.96 ms | 3,392 QPS / 8.23 ms | 3,430 QPS / 16.8 ms | **4,013 QPS** / 28.9 ms | 3,118 QPS / 73.9 ms | — | 0.00% |
| **1× Edge HTTPS (`pod`, H1.1)** | 446 QPS / 2.08 ms | 2,120 QPS / 3.32 ms | **2,862 QPS** / 10.0 ms | 2,264 QPS / 24.2 ms | 1,617 QPS / 64.1 ms | 1,215 QPS / 148 ms | 406 QPS / 1,031 ms | 0.00% |
| **1× Edge HTTPS (`pod`, H2)** | — | — | — | 1,919 QPS / 30.2 ms | 1,671 QPS / 71.7 ms | — | — | 0.00% |

**What this means in practice**:
- At normal traffic, TLS 1.3 + Traefik + Berth Edge adds just **+1.28 ms** total.
- The drop past `c=32` in the `v0.3.1` table came straight from `MaxIdleConnsPerHost: 32` in Berth Edge causing TCP connection churn above 32 concurrent origin requests. **`v0.3.2` raises both Edge and Traefik `MaxIdleConnsPerHost` to `256` (`MaxIdleConns: 1024`)**, eliminating that cliff.

### Databases, Built-in KV & Mixed Dynamic API (via 1× Edge HTTPS)

| Workload | c=1 | c=8 | c=32 | c=64 | c=128 | c=256 | Peak QPS | Errors |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| **PostgreSQL 17 indexed read** (`/pg/read`) | 161 QPS / 5.82 ms | 588 QPS / 12.3 ms | **798 QPS** / 36.8 ms | 770 QPS / 77.1 ms | 764 QPS / 142 ms | 707 QPS / 286 ms | **798** | 0.00% |
| **PostgreSQL 17 random write** (`POST /pg/write`) | — | 530 QPS / 14.2 ms | 791 QPS / 38.9 ms | 764 QPS / 75.2 ms | **919 QPS** / 123 ms | — | **919** | 0.00% |
| **PostgreSQL 17 hot-row write** (same-row lock) | — | **406 QPS** / 16.6 ms | 215 QPS / 103 ms | 226 QPS / 250 ms | 224 QPS / 509 ms | — | **406** | 0.00% |
| **Managed Redis 7 read** (`/redis/read`) | 238 QPS / 3.84 ms | 1,058 QPS / 6.90 ms | **1,436 QPS** / 20.1 ms | 1,189 QPS / 47.4 ms | 954 QPS / 114 ms | 831 QPS / 242 ms | **1,436** | 0.00% |
| **Managed Redis 7 write** (`INCR`, AOF on) | — | — | 1,434 QPS / 21.0 ms | **1,539 QPS** / 39.9 ms | 1,252 QPS / 85.4 ms | — | **1,539** | 0.00% |
| **Built-in Project KV read** (local Valkey) | 311 QPS / 2.96 ms | 1,080 QPS / 6.80 ms | **1,544 QPS** / 18.9 ms | 1,312 QPS / 46.9 ms | 1,027 QPS / 108 ms | 995 QPS / 226 ms | **1,544** | 0.00% |
| **Mixed `/mix` (Redis + PG) via Edge** | 124 QPS / 7.83 ms | 472 QPS / 15.8 ms | **648 QPS** / 46.2 ms | 627 QPS / 101 ms | 642 QPS / 191 ms | 634 QPS / 344 ms | **648** | 0.00% |
| **Mixed `/mix` (Redis + PG) direct LAN** | — | — | 774 QPS / 40.1 ms | 931 QPS / 64.7 ms | **1,057 QPS** / 113 ms | — | **1,057** | 0.00% |

**What this means in practice**:
- **PgBouncer handles bursts effortlessly**: `default_pool_size = 40` / `max_client_conn = 4000` absorbed `c=256` with **0.00% errors** and only 183 MB peak Postgres RAM. A 1 vCPU Postgres tops out around **850–920 QPS**; beyond that, give Postgres more CPU or add read replicas (`POSTGRES_READ_URL`).
- **Built-in Project KV is faster than cross-node Redis** at low concurrency (**2.96 ms** vs 3.84 ms) because it runs through the local node bridge (`:7301`).
- **2-replica horizontal scaling (Docker + Podman)**: `/pg/read` climbed to **862 QPS** and `/mix` to **701 QPS**. We also caught a Podman lazy-bridge (`netavark`) edge case where container #1 could receive a placeholder KV hostname before the bridge came up — fixed in `v0.3.2` via planned gateway endpoints.

---

## 2. Edge HTTP Cache Speedup

With a standard `Cache-Control: public, max-age=60` response:

| Mode (`GET /cached`) | c=1 | c=8 | c=32 | c=64 | c=128 | c=256 |
|---|---:|---:|---:|---:|---:|---:|
| **Cache OFF (origin every time)** | 410 QPS / 2.26 ms | 1,693 QPS / 4.14 ms | 2,171 QPS / 12.6 ms | 2,056 QPS / 26.6 ms | 1,682 QPS / 60.1 ms (p99 527 ms) | — |
| **Cache ON (1× 2 vCPU ingress)** | **917 QPS** / 1.00 ms | **3,725 QPS** / 1.84 ms | **4,467 QPS** / 6.08 ms | **4,114 QPS** / 12.4 ms | **3,993 QPS** / 25.2 ms (p99 99 ms) | **3,100 QPS** / 62.2 ms |
| **Cache ON (2× 2 vCPU ingress)** | — | — | — | **6,484 QPS** / 8.53 ms | **5,158 QPS** / 18.4 ms | **3,420 QPS** / 40.8 ms |
| **Single-node speedup** | **2.24×** (-56% lat) | **2.20×** (-56% lat) | **2.06×** (-52% lat) | **2.00×** (-53% lat) | **2.37×** (-81% P99) | **1** origin miss at c=256 |

- Built-in singleflight stampede protection worked as designed: when the TTL expired under 256 concurrent clients, Berth served **24,903 HITs and sent exactly 1 MISS** to the origin.

---

## 3. WAF (`berth-waf`, Coraza + OWASP CRS v4.25.0) Impact

Security check first: **Paranoia 1 + `api_compat: true`** blocked SQLi, XSS, and path traversal with **403** while passing clean GET and JSON POST traffic with **200**. Native **Custom Go Rules** blocked `/wp-admin` probes at **2,334 QPS** without touching Coraza slots and merged 34,428 blocks into just 3 retained events.

| Workload | Concurrency | WAF OFF | WAF P1 (`fail_open`) | WAF P1 (`fail_closed`, `v0.3.1`) | WAF P2 + Phase 3 (`fail_open`) |
|---|---:|---:|---:|---:|---:|
| **`GET /ping`** | c=1 | 446 QPS / 2.08 ms | 198 QPS / 4.77 ms (**+2.4 ms**) | 162 QPS / 5.84 ms (0% 503) | 148 QPS / 6.33 ms (**+3.9 ms**) |
| **`GET /ping`** | c=4 | — | 778 QPS / 4.61 ms | 319 QPS (53.9% 503) | — |
| **`GET /ping`** | c=32 | 2,862 QPS / 10.0 ms | 1,898 QPS / 14.7 ms | 220 QPS (87.6% 503) | 1,654 QPS / 16.0 ms |
| **`GET /mix`** | c=1 | 124 QPS / 7.83 ms | 98.5 QPS / 9.69 ms | 90.7 QPS / 10.5 ms (0% 503) | 81.5 QPS / 11.7 ms |
| **`GET /mix`** | c=32 | 648 QPS / 46.2 ms | 615 QPS / 51.1 ms | 214 QPS (88.7% 503) | 564 QPS / 53.9 ms |
| **`POST 64B JSON`** | c=1 | — | 70.9 QPS / 13.4 ms (**+5.5 ms**) | 59.7 QPS / 15.6 ms (0% 503) | — |
| **`POST 3.6KB JSON`** | c=1 | — | 14.2 QPS / 69.2 ms (**+60 ms**) | 10.7 QPS (24.6% 503) | — |

**What we learned & fixed in `v0.3.2`**:
- Per-request Coraza cost on 2 vCPU is roughly **+2.4 ms** for GET, **+5.5 ms** for tiny JSON POSTs, and **~17 ms/KiB** for multi-KiB JSON bodies.
- The `v0.3.1` 503 wall at `c=4` happened because default `cpu_limit=1` gave only `2` instant-reject slots with no queue, and the body budget assumed `6 ms/KiB`.
- **`v0.3.2`** raises engine concurrency to `min(max(cpu*4, 4), 64)`, adds a **256-deep bounded FIFO queue** sharing the inspection timeout, increases the JSON body budget to **`20 ms/KiB` (rounded up)**, and exposes `edge_waf_queued` / `edge_waf_queue_rejected_total` on `/_berth/metrics`.
- **Practical tip**: put scanner paths (`/wp-admin`, `.env`, bot UAs) and rate limits in **Custom Go Rules** first — they run at **2,300+ QPS** ahead of Coraza. Enable `api_compat: true` for REST APIs using `PUT`/`PATCH`/`DELETE`.

---

## 4. OpenTelemetry & Tracing (`berth-otel` + Edge Tracing) Cost

| Workload | Concurrency | OTel OFF | OTel 100% Sampling | 100% Delta | OTel 10% Sampling (`v0.3.2` default) | 10% Delta |
|---|---:|---:|---:|---:|---:|---:|
| **`GET /ping`** | c=1 | 446 QPS / 2.08 ms | 344 QPS / 2.53 ms | -22.9% / +0.45 ms | **441 QPS / 2.09 ms** | **-1.1% / +0.01 ms** |
| **`GET /ping`** | c=32 | 2,862 QPS / 10.0 ms | 1,681 QPS / 15.6 ms | -41.3% | **2,363 QPS / 11.8 ms** | -17.5% |
| **`GET /ping`** | c=64 | 2,264 QPS / 24.2 ms | 1,581 QPS / 36.2 ms | -30.2% | **2,215 QPS / 25.2 ms** | **-2.2%** |
| **`GET /mix`** | c=1 | 124 QPS / 7.83 ms | 116 QPS / 8.01 ms | -6.3% / +0.18 ms | **129 QPS / 7.36 ms** | **~0%** |
| **`GET /mix`** | c=8 | 472 QPS / 15.8 ms | 373 QPS / 19.3 ms | -20.9% | **476 QPS / 15.8 ms** | **~0%** |
| **`GET /mix`** | c=32 | 648 QPS / 46.2 ms | 519 QPS / 58.3 ms | -19.9% | **579 QPS / 50.8 ms** | **-10.6%** |
| **`GET /mix`** | c=128 | 642 QPS / 191 ms | 556 QPS / 206 ms | -13.3% | **590 QPS / 197 ms** | **-8.1%** |

- **Use 10% (`0.1`) head sampling in production** (now the default in `v0.3.2`): low-load latency overhead drops to **+0.01 ms** and peak dynamic API overhead stays around **-8% to -10%**, while the node still retains **100% of error traces and slow traces (≥ 500 ms)**.
- **Zero telemetry loss under load**: across **124,557 spans / 1,230 gzip OTLP batches**, `berth-otel` recorded **0 dropped spans and 0 HTTP 429s**, cleanly stitching cross-node 4-span waterfalls (`Edge → App → Redis / PG`) and error tracking fingerprints.
- Edge root span emission is rate-limited per host (`20 req/s`, burst `40`) to protect `berth-otel`; `v0.3.2` exports `edge_otel_spans_emitted_total` and `edge_otel_spans_dropped_total` on `/_berth/metrics`.

---

## 5. Full Stack Combined & Node Sizing Rules of Thumb

With **Edge Cache + WAF P1 + OTel 10% + Edge Tracing** all enabled together:

| Workload | Concurrency | Bare Edge | Full Stack (Dedicated Ingress `pod`) | Full Stack (Ingress + App Colocated on 2 vCPU) |
|---|---:|---:|---:|---:|
| **`GET /mix` (dynamic)** | c=1 | 124 QPS / 7.83 ms | **83.2 QPS / 11.2 ms** (**+3.3 ms**) | — |
| **`GET /mix` (dynamic)** | c=32 | 648 QPS / 46.2 ms | **537 QPS / 55.4 ms** (-17.1%) | **338 QPS / 88.6 ms** (-47.8%) |
| **`GET /mix` (dynamic)** | c=64 | 627 QPS / 101 ms | **560 QPS / 111 ms** (-10.7%) | **375 QPS / 158 ms** (-40.2%) |
| **`GET /mix` (dynamic)** | c=128 | 642 QPS / 191 ms | **563 QPS / 211 ms** (-12.3%) | **373 QPS / 310 ms** (-41.9%) |
| **`GET /cached` (cached)** | c=64 | 4,114 QPS / 12.4 ms | **3,358 QPS / 16.7 ms** (-18.4%) | — |

**Practical sizing rules**:
1. **Separate ingress from busy apps on small VMs**: colocating TLS + Edge + WAF with a busy app on the same 2 vCPU box cut `/mix` throughput by **33%** (560 → 375 QPS). Dedicating one cheap 2 vCPU box to ingress immediately pays for itself.
2. **Cache everything cacheable**: one 2 vCPU ingress serves **4,467 QPS** cached (and **3,358 QPS** even with WAF + OTel enabled).
3. **Scale the real bottleneck**: a 1 vCPU managed Postgres peaks at **~800–920 QPS**; add CPU or a read replica (`POSTGRES_READ_URL`) before adding more app replicas.

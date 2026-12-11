# Berth 3 年冷热分层统计存储与灾备集成设计方案

> **状态**：Implemented（Phase 1–4 均已实现并交付，等待代码审查）
> **目标**：在不引入 CGO / DuckDB 依赖的前提下，将 Berth 全量内置分析与监控统计的保留期扩展至最长 **3 年（1095 天）**，与 `berth.db` 物理分离，提供热/温/冷三层存储，并完整纳入控制面灾备（`.bdr`）、恢复演练与面板迁移（`panelmove`）。
> **相关文档**：[ARCHITECTURE.md](../ARCHITECTURE.md)、[API.md](../API.md)、[OTEL.md](../OTEL.md)、[RECOVERY.md](../RECOVERY.md)、[POSTGRES.md](../POSTGRES.md)、[IDLE-FOOTPRINT.md](../IDLE-FOOTPRINT.md)、[AGENTS.md](../../AGENTS.md)

---

## 1. 背景与设计原则

### 1.1 现有痛点

| 模块 | 当前存储位置 | 当前上限与粒度 | 核心问题 |
|---|---|---|---|
| **Edge 流量分析** | `berth.db` / PG `edge_traffic_hourly` | **30 天**，仅小时表 | 缺少按天聚合表，无法查看季度/年度/3 年流量趋势 |
| **OTel（RED / Errors / Traces）** | `<DataDir>/otel/<org-slug>/{metrics,traces}.db` | **1–90 天** + `100 MB` 默认帽；RED 仅 `1m`（7d）与 `1h`（90d） | 明细与汇总共享 90 天上限；大跨度查询扫 `service_red_1h` 并在 Go 内存解码合并直方图 |
| **容器 / 节点 / HTTP 指标** | `berth.db` / PG `metrics` / `node_metrics` / `http_metrics` | **7 天**，仅 1 分钟粒度 | 缺少 `1h` / `1d` 降采样表；`metrics` 按 `instance_id` 索引，实例重建后难以做长周期服务级趋势 |
| **WAF 拦截事件** | `berth.db` / PG `waf_events` | **1–90 天**（默认 7 天，10 万条上限） | 缺少长期趋势统计与合规原始事件归档 |
| **Evumi Web 分析** | Evumi 自身 DuckDB（本地卷或 R2） | Berth 前端预设最长 `90d` | 仅受前端区间预设限制，后端已支持多年度查询 |

此外，当前除 OTel 外的高频遥测与统计全部写入 `berth.db`：
- `berth.db` 开启了 `synchronous=FULL` 与 `_txlock=immediate`（[db.go](../../internal/panel/store/sqlite/db.go)），高频统计写入会与部署、路由、域名等核心控制面事务争抢单写锁。
- 每次自升级回滚备份、定期灾备（`--dr-*`）与面板迁移均对整个 `berth.db` 执行 `VACUUM INTO`（[disaster/archive.go](../../internal/panel/disaster/archive.go)），历史统计直接膨胀核心库会拖慢升级与恢复。

### 1.2 核心架构原则

1. **纯 Go / `CGO_ENABLED=0` 零妥协**：沿用 `modernc.org/sqlite` + `klauspost/compress/zstd` + 纯 Go Parquet 编码 + `minio-go/v7`，保持跨平台静态编译与 `berth-panel` `GOMEMLIMIT=128MiB` 基线。
2. **控制面本地物理分离，SQLite 与 PostgreSQL 面板行为统一**：所有独立热/温/冷遥测文件统一存放在控制节点 `--data-dir` 下（与现有 `otelstore` 一致），`berth.db` / PostgreSQL 仅保留控制面事务状态、配置、配额与归档元数据。
3. **三层冷热分离（Hot / Warm / Cold）**：
   - **热层（Hot）**：近期高粒度高频写入（7–90 天），活跃 SQLite WAL（`synchronous=NORMAL`）。
   - **温层（Warm）**：最长 **3 年（1095 天）**按天预聚合汇总，**按自然年分片为独立 SQLite 文件**（`stats-<YYYY>.db`）；往年封档后转只读紧凑单文件，空闲释放句柄（0 内存），过期整文件 `os.Remove` 零碎片。
   - **冷层（Cold）**：超过热窗口的**原始明细**（OTel Traces/Spans、WAF 原始事件）按天打包为 **Zstd 压缩 Parquet**（默认 XChaCha20-Poly1305 加密落远端），**Archive-Before-Prune** 保证不丢数据，最长留存 **3 年（1095 天）**。
4. **灾备分层集成**：
   - **温层 3 年汇总库**体积小、查询高频，**默认纳入 `.bdr` 备份与 `panelmove`**，恢复或迁移后 3 年图表零丢失。
   - **冷层 3 年原始明细**体积大且分片不可变，**通过 S3/R2 独立增量同步**（不重复打进每日全量 `.bdr`）；本地离线 `berth-panel backup` 提供 `--include-cold-archive` 可选开关，面板迁移支持增量流式拷贝。
5. **严守 `AGENTS.md` 安全红线**：
   - **Hard Rule 1**：全链路纯 Go，绝不拼接 shell 命令。
   - **Hard Rule 2**：所有租户读/写先过 `store.Store.Org(orgID)` 校验实体归属，再按合法 `org_slug`（`^[a-z0-9][a-z0-9-]{0,62}$`）打开独立目录，打开时强制核验 `meta.org_id == orgID`（防串租户）。
   - **Hard Rule 3 & 5**：冷归档 S3 凭据经 `secrets.Box.SealSystemSecret` 加密入库，API 仅返回 `last4` 且响应带 `Cache-Control: no-store`；明细落冷归档前保持既有的脱敏边界。

---

## 2. 总体架构与目录布局

```mermaid
flowchart TB
    subgraph Ingest["采集与写入路径（berth-panel）"]
        A1["Heartbeat / Router / Edge\n(指标 / HTTP / Edge流量)"]
        A2["WAF Event Drain"]
        A3["berth-otel Uplink\n(RED / Traces / Errors)"]
    end

    subgraph ControlPlane["核心控制面库（不变）"]
        CP["berth.db 或 PostgreSQL\n(组织 / 服务 / 部署 / 凭据 / 配置 / 归档水位线)"]
    end

    subgraph Hot["热层 Hot（--data-dir，SQLite WAL, synchronous=NORMAL）"]
        H1["telemetry/system/hot.db\n(node_metrics 1m/7d, 1h/90d)"]
        H2["telemetry/orgs/<slug>/hot.db\n(metrics 1m/1h, http 1m/1h,\nedge_traffic_hourly 30d, waf_events 7-90d)"]
        H3["otel/<slug>/{metrics,traces}.db\n(RED 1m/1h, errors 1m/1h, traces 90d)"]
    end

    subgraph Warm["温层 Warm（按年分片 SQLite，最长 3 年 / 1095d）"]
        W1["telemetry/system/stats-<YYYY>.db\n(node_metrics_1d)"]
        W2["telemetry/orgs/<slug>/stats-<YYYY>.db\n(edge_traffic_daily, service_metrics_1d,\nhttp_metrics_1d, waf_daily_stats)"]
        W3["otel/<slug>/stats-<YYYY>.db\n(service_red_1d, error_buckets_1d)"]
    end

    subgraph Cold["冷层 Cold（Step 2，Archive-Before-Prune，最长 3 年）"]
        C1["本地暂存 / 本地模式\narchive/orgs/<slug>/{otel-traces,waf-events}/dt=YYYY-MM-DD/*.parquet"]
        C2["S3 / R2 增量冷归档桶\n<prefix>/orgs/<slug>/<dataset>/dt=YYYY-MM-DD/<part>"]
    end

    subgraph Backup["灾备与面板迁移"]
        B1[".bdr 加密归档（默认含 ControlPlane + Warm 3 年汇总）"]
        B2["panelmove（热+温随快照迁移，本地冷归档增量流式拷贝）"]
    end

    A1 --> H1
    A1 --> H2
    A2 --> H2
    A3 --> H3

    H1 -->|"小时/天 Rollup"| W1
    H2 -->|"小时/天 Rollup"| W2
    H3 -->|"小时/天 Rollup"| W3

    H2 -->|"Prune 前归档 WAF 明细"| C1
    H3 -->|"Prune 前归档 Traces 明细"| C1
    C1 -->|"单次增量上传 + 校验"| C2

    CP --> B1
    Warm -->|"往年直拷 / 当年 VACUUM INTO"| B1
    B1 --> B2
    C1 -.->|"可选 --include-cold-archive 或迁移增量同步"| B2
```

### 2.1 控制节点磁盘目录结构

```text
<DataDir>/
├── berth.db                                      # 核心控制面（synchronous=FULL，不再存放高频统计表）
├── otel/
│   └── <org-slug>/                               # 兼容既有 OTel 路径，零迁移成本
│       ├── traces.db                             # Hot: trace_summaries, trace_spans, error_issues, error_buckets_1h/1m
│       ├── metrics.db                            # Hot: service_red_1m (7d), service_red_1h (90d)
│       └── stats-2026.db                         # Warm: service_red_1d, error_buckets_1d (可写当年)
│       └── stats-2025.db                         # Warm: 已封档只读单文件 (sealed=1, immutable=1)
├── telemetry/                                    # 新增：统一非 OTel 遥测与统计存储
│   ├── system/
│   │   ├── hot.db                                # Hot: node_metrics_1m (7d), node_metrics_1h (90d)
│   │   ├── stats-2026.db                         # Warm: node_metrics_1d (当年)
│   │   └── stats-2025.db                         # Warm: 已封档只读单文件
│   └── orgs/
│       └── <org-slug>/
│           ├── hot.db                            # Hot: metrics_1m, service_metrics_1h, http_metrics_1m/1h,
│           │                                     #      edge_traffic_hourly, waf_events, rollup_watermarks
│           ├── stats-2026.db                     # Warm: edge_traffic_daily, service_metrics_1d,
│           │                                     #       http_metrics_1d, waf_daily_stats (当年)
│           └── stats-2025.db                     # Warm: 已封档只读单文件
└── archive/                                      # 新增（Step 2）：冷层原始明细归档
    └── orgs/
        └── <org-slug>/
            ├── manifest.json                     # 已归档分区索引、SHA-256、远端同步状态、水位线
            ├── otel-traces/
            │   └── dt=2026-09-01/
            │       └── part-0001.parquet.berth   # Zstd Parquet + XChaCha20-Poly1305（或明文 .parquet）
            └── waf-events/
                └── dt=2026-09-01/
                    └── part-0001.parquet.berth
```

> **组织删除清理**：删除组织时，同步清理 `otel/<org-slug>/`、`telemetry/orgs/<org-slug>/`、`archive/orgs/<org-slug>/`，若配置了远端 S3/R2 冷归档桶，异步清理该组织在远端前缀下的冷归档对象。

---

## 3. 全数据集保留策略与容量估算

### 3.1 保留策略矩阵（最长 3 年 = `1095` 天）

| 数据集 | 热层（Hot） | 温层（Warm，按年分片 SQLite） | 冷层（Cold，Zstd Parquet） |
|---|---|---|---|
| **Edge 流量** | `edge_traffic_hourly`：默认 **30d**（可配 7–90d） | `edge_traffic_daily`：默认 **365d**，可配 **30–1095d（3 年）** | 不需要（日表含 HLL + Top-N 已完整保留趋势） |
| **OTel RED 指标** | `service_red_1m`（7d）、`service_red_1h`（默认 90d，可配 7–90d） | `service_red_1d`：默认 **365d**，可配 **30–1095d（3 年）** | 不需要（1d 含 40 桶对数直方图，已支持 P50/P95/P99） |
| **OTel Errors 趋势** | `error_issue_buckets_1m`（7d）、`error_buckets_1h`（90d） | `error_buckets_1d`：默认 **365d**，可配 **30–1095d（3 年）** | 随 `otel-traces` 归档关联保留 |
| **OTel Traces / Spans** | `traces.db`：默认 **30–90d** + 单组织容量帽（FIFO） | — | `otel-traces`：可选开启，可配 **90–1095d（3 年）** + 单组织冷配额 |
| **容器资源指标** | `metrics_1m`（7d，按实例）、`service_metrics_1h`（90d，按服务） | `service_metrics_1d`：默认 **365d**，可配 **30–1095d（3 年）** | 不需要 |
| **节点内存指标** | `node_metrics_1m`（7d）、`node_metrics_1h`（90d） | `node_metrics_1d`：默认 **365d**，可配 **30–1095d（3 年）** | 不需要 |
| **HTTP 路由指标** | `http_metrics_1m`（7d）、`http_metrics_1h`（90d） | `http_metrics_1d`：默认 **365d**，可配 **30–1095d（3 年）** | 不需要 |
| **WAF 拦截事件** | `waf_events`：默认 **7d**（可配 1–90d，10 万条上限） | `waf_daily_stats`：默认 **365d**，可配 **30–1095d（3 年）** | `waf-events`：可选开启，可配 **90–1095d（3 年）** + 单组织冷配额 |
| **Evumi Web 分析** | Evumi 自身 DuckDB（Berth 不落盘） | Berth UI 放开 `180d` / `1y` / `3y` 预设范围 | 由 Evumi 自身本地卷或 R2 管理 |

### 3.2 3 年温层容量估算（为什么完全不需要 DuckDB）

以一个中等规模组织（10 个生产服务、每服务 30 个 OTel operation、正常流量）存满 **3 年（1095 天）**为例：

- `edge_traffic_daily`：10 服务 × 1095 行 × ~4 KB ≈ **43 MB**（封档 VACUUM 后约 25–30 MB）
- `service_red_1d`：10 服务 × 30 ops × 1095 行 × ~220 B ≈ **72 MB**（单年分片约 24 MB）
- `service_metrics_1d` + `http_metrics_1d`：10 服务 × 1095 行 × ~300 B ≈ **6.5 MB**
- `waf_daily_stats`：10 服务 × 20 命中规则 × 1095 行 × ~120 B ≈ **26 MB**
- `node_metrics_1d`（平台级 10 节点）：10 × 1095 × ~120 B ≈ **1.3 MB**

**合计**：一个 10 服务组织存满 3 年全部温层统计仅约 **100–150 MB**（分摊到 3 个年度分片文件，单个年文件约 35–50 MB），SQLite 按主键范围查询耗时在 **2–20 ms**；全平台即便有 20 个活跃组织，3 年温层也远低于 `.bdr` 32 GiB 上限。

---

## 4. 数据模型与 Schema 设计（Step 1：热层与温层）

### 4.1 公共元数据表（每个独立 `.db` 文件必带）

```sql
CREATE TABLE IF NOT EXISTS telemetry_meta (
    scope          TEXT PRIMARY KEY,   -- 'system' 或 'org'
    org_id         TEXT NOT NULL DEFAULT '',
    shard_kind     TEXT NOT NULL,      -- 'hot' | 'stats_year' | 'otel_stats_year'
    shard_year     INTEGER NOT NULL DEFAULT 0, -- 0=hot, 2024/2025/2026...
    schema_version INTEGER NOT NULL,
    sealed         INTEGER NOT NULL DEFAULT 0, -- 1=已封档只读
    sealed_at      INTEGER NOT NULL DEFAULT 0,
    created_at     INTEGER NOT NULL
) WITHOUT ROWID;
```

每个 `hot.db` 额外维护一张水位线表，确保 Rollup 与 Cold Archive 幂等、可断点续跑：

```sql
CREATE TABLE IF NOT EXISTS rollup_watermarks (
    dataset       TEXT PRIMARY KEY, -- 'edge_daily', 'svc_metrics_1h', 'svc_metrics_1d', 'http_1h', 'http_1d', 'waf_daily', 'cold_waf', 'cold_traces'
    watermark_ts  INTEGER NOT NULL, -- 已完整处理到的 UTC 秒/纳秒边界
    updated_at    INTEGER NOT NULL
) WITHOUT ROWID;
```

### 4.2 关键表结构要点

#### A. 服务资源指标解耦 `instance_id`（关键细节）
现有 `metrics` 按 `(instance_id, at)` 存储，但 3 年内服务会经历数百次部署，旧 `instance_id` 会消失。因此：
- **`hot.db` `metrics_1m`（7d）**：保留 `instance_id` 以完全兼容现有按实例实时图表，同时冗余记录写入时已解析的 `service_id` 和 `environment_id`（避免后续降采样去 join `berth.db` 中可能已删的 `instances` 行），并将网络字节拆成累计值或增量值以防容器重启计数清零误差。
- **`hot.db` `service_metrics_1h`（90d）与 `stats-<YYYY>.db` `service_metrics_1d`（3y）**：按服务环境聚合：

```sql
CREATE TABLE IF NOT EXISTS service_metrics_1d (
    service_id       TEXT NOT NULL,
    environment_id   TEXT NOT NULL,
    day_utc          INTEGER NOT NULL, -- UTC 00:00:00 unix seconds
    cpu_milli_avg    INTEGER NOT NULL DEFAULT 0,
    cpu_milli_max    INTEGER NOT NULL DEFAULT 0,
    memory_mb_avg    INTEGER NOT NULL DEFAULT 0,
    memory_mb_max    INTEGER NOT NULL DEFAULT 0,
    net_rx_bytes     INTEGER NOT NULL DEFAULT 0, -- 当日总增量字节
    net_tx_bytes     INTEGER NOT NULL DEFAULT 0,
    replicas_avg_x10 INTEGER NOT NULL DEFAULT 0, -- 保留 1 位小数
    replicas_max     INTEGER NOT NULL DEFAULT 0,
    sample_count     INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (service_id, environment_id, day_utc)
) WITHOUT ROWID;
```

#### B. 节点内存指标（`telemetry/system/`）
- `hot.db`：`node_metrics_1m`（7d）+ `node_metrics_1h`（90d）
- `stats-<YYYY>.db`：`node_metrics_1d`（3y），记录 `mem_total_mb`、`mem_used_mb_avg`、`mem_used_mb_max` 及各分项（`workloads_mb_avg/max`、`buildkit_mb_avg`、`ingress_mb_avg`、`panel_mb_avg`、`agent_mb_avg` 等）。

#### C. HTTP 路由指标（`telemetry/orgs/<slug>/`）
- `hot.db`：`http_metrics_1m`（7d，沿用现有结构）+ `http_metrics_1h`（90d）
- `stats-<YYYY>.db`：`http_metrics_1d`（3y）：

```sql
CREATE TABLE IF NOT EXISTS http_metrics_1d (
    service_id     TEXT NOT NULL,
    environment_id TEXT NOT NULL,
    day_utc        INTEGER NOT NULL,
    requests       INTEGER NOT NULL DEFAULT 0,
    peak_qps       REAL NOT NULL DEFAULT 0,
    avg_qps        REAL NOT NULL DEFAULT 0,
    status_2xx     INTEGER NOT NULL DEFAULT 0,
    status_3xx     INTEGER NOT NULL DEFAULT 0,
    status_4xx     INTEGER NOT NULL DEFAULT 0,
    status_5xx     INTEGER NOT NULL DEFAULT 0,
    statuses_json  TEXT NOT NULL DEFAULT '{}', -- 精确状态码汇总
    PRIMARY KEY (service_id, environment_id, day_utc)
) WITHOUT ROWID;
```

#### D. Edge 流量日表（`telemetry/orgs/<slug>/stats-<YYYY>.db`）
完全复用现有 `core.MergeEdgeTrafficBucket` 语义（含 1024-register HLL 合并、Top 50 页面/30 404/30 来源/20 静态资源/20 探测与 `_other` 溢出守恒），主键为 `(service_id, environment_id, day_utc)`。
- 查 `today / 24h / 7d / 30d`：仍读 `hot.db` 的 `edge_traffic_hourly` + 内存待刷增量（保留现有客户端本地时区对齐能力）。
- 查 `90d / 180d / 1y / 3y`（及自定义大跨度）：直接读跨越年份的 `stats-<YYYY>.db` `edge_traffic_daily`，并把“当天尚未封口的小时桶”实时归并进最后一天，实现**零延迟、跨年毫秒出图**。

#### E. OTel 3 年日表（`otel/<org-slug>/stats-<YYYY>.db`）
```sql
CREATE TABLE IF NOT EXISTS service_red_1d (
    service_id     TEXT NOT NULL,
    environment_id TEXT NOT NULL,
    day_utc        INTEGER NOT NULL,
    operation_key  TEXT NOT NULL,
    requests       INTEGER NOT NULL DEFAULT 0,
    errors         INTEGER NOT NULL DEFAULT 0,
    duration_sum_us INTEGER NOT NULL DEFAULT 0,
    duration_max_us INTEGER NOT NULL DEFAULT 0,
    hist_blob      BLOB NOT NULL, -- 与 1m/1h 完全一致的 40 桶对数直方图，支持跨年合并计算精确 P50/P95/P99
    PRIMARY KEY (service_id, environment_id, day_utc, operation_key)
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS error_buckets_1d (
    issue_id       TEXT NOT NULL,
    service_id     TEXT NOT NULL,
    environment_id TEXT NOT NULL,
    day_utc        INTEGER NOT NULL,
    count          INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (issue_id, day_utc)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_error_buckets_1d_svc_day
    ON error_buckets_1d(service_id, environment_id, day_utc);
```
- `QueryRED` 自动路由策略：
  - 窗口 ≤ 48h 且完全在最近 7 天内 → `service_red_1m`
  - 窗口 ≤ 30 天且完全在最近 90 天内 → `service_red_1h`
  - 窗口 > 30 天或超出 90 天（最长 3 年 / 1095 天） → 跨年读取 `stats-<YYYY>.db` 的 `service_red_1d` + 合并当日 `service_red_1h`。

#### F. WAF 日汇总表（`telemetry/orgs/<slug>/stats-<YYYY>.db`）
```sql
CREATE TABLE IF NOT EXISTS waf_daily_stats (
    project_id     TEXT NOT NULL,
    service_id     TEXT NOT NULL,
    environment_id TEXT NOT NULL,
    day_utc        INTEGER NOT NULL,
    action         TEXT NOT NULL,       -- 'block' | 'log'
    rule_id        INTEGER NOT NULL,    -- 0 表示汇总或无规则 ID，>0 为命中规则 ID
    count          INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (project_id, service_id, environment_id, day_utc, action, rule_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_waf_daily_proj_day ON waf_daily_stats(project_id, day_utc);
```

---

## 5. 年度分片生命周期与内存控制

沿用并抽象 `otelstore` 的句柄池为共享基础组件 `internal/panel/shardpool`（或置于 `internal/panel/telemetry`）：

1. **LRU 句柄池（严控 128 MiB 内存基线）**
   - `hot.db` 与 `stats-<YYYY>.db` 共享全局打开句柄上限（默认最多同时打开 `32` 个组织槽位），空闲 `5 分钟` 自动 checkpoint 并关闭连接，非活跃组织与往年分片 **0 内存常驻**。
2. **滚动 Rollup 任务（每 15 分钟 / 每小时整点后低优先级运行）**
   - 按 `rollup_watermarks` 增量将已完成的小时/自然日写入 `1h` / `stats-<YYYY>.db`；
   - **必须先成功提交 Rollup 事务并推进水位线，才允许后续 Prune 删除超期热数据**。
3. **跨年封档（Seal）**
   - 进入新自然年（UTC 1 月 1 日）并确认上一年度最后一天（12 月 31 日）所有迟到数据窗口（如延迟 24 小时）已 Rollup 完毕后，后台对上一年 `stats-<YYYY>.db` 执行封档：
     1. 写 `telemetry_meta.sealed = 1, sealed_at = now`；
     2. `PRAGMA wal_checkpoint(TRUNCATE)`；
     3. `PRAGMA journal_mode = DELETE` + `VACUUM`（缩减文件体积并消除 `-wal`/`-shm`）；
     4. `chmod 0400`（只读权限，防止误写）。
   - 后续查询打开已封档文件统一带 `mode=ro&immutable=1`（零文件锁、零 WAL 内存开销）。
4. **3 年到期淘汰（O(1) 删整文件）**
   - 当某年度分片的 12 月 31 日已早于 `now - retention_days`（如配置 1095 天，当前为 2029 年，则 `stats-2025.db` 已整体过期），关闭其句柄后直接 `os.Remove("stats-2025.db")`。
   - 对跨边界年份（例如保留 1095 天时当前最早年份的前半段），保留整年或按月清理（单年汇总仅几十 MB，建议按自然年整文件淘汰，简单且零锁）。

---

## 6. Step 2：冷层原始明细归档（最长 3 年）

冷层面向**高体积原始明细**：**OTel Traces / Spans** 与 **WAF 原始拦截事件**（均已在采集侧完成脱敏）。

### 6.1 为什么选纯 Go Zstd Parquet + 可选加密封装

- **纯 Go 零 CGO**：使用纯 Go Parquet 写入器 + `klauspost/compress/zstd`（已在 `go.mod` 中），`CGO_ENABLED=0` 完全不受影响；按小批量（如 4,096 行一个 RowGroup）流式写入，峰值临时堆内存 < 16 MiB。
- **高压缩比**：列存 + 字典编码 + Zstd，Traces/Spans 与 WAF JSON 事件的归档体积通常仅为 SQLite 的 **1/5 ～ 1/10**。
- **未来生态兼容**：
  - 导出为标准 Parquet Schema，用户可通过 `berth-panel archive export` 直接解出标准 `.parquet` 文件，用本地 DuckDB / ClickHouse / Python Polars 一行 SQL 分析；
  - 若未来确实需要上线可选的 `berth-duckdb` 控制面只读查询插件，可直接挂载同一份 Parquet 分区，**无需二次数据迁移**。
- **静态加密**：上传至 S3/R2 或写入冷归档时，默认复用 `internal/panel/disaster` 经过审计的 **XChaCha20-Poly1305 分帧加密**（`.parquet.berth`，密钥由平台独立恢复密钥或专用冷归档密钥派生，绝不复用 `master.key` 明文上传）；若运营者明确需要外部引擎（如 Athena / DuckDB 直连 S3）直接读取，支持显式开启“非加密 Parquet 模式”（仅限明确勾选并记录审计日志）。

### 6.2 Archive-Before-Prune 数据不丢失协议

```text
[定时触发（每小时 / 热库达 80% 容量水位）]
    1. 读取 hot 库待归档区间 [watermark, cutoff]（如早于 hot_retain_days 或接近 FIFO 水位的最早整天/小时）
    2. 流式编码为本地临时文件 .part-<uuid>.tmp（同时计算 SHA-256 与行数/最小最大时间）
    3. fsync + 原子 rename 为 archive/orgs/<slug>/<dataset>/dt=YYYY-MM-DD/part-<seq>.parquet.berth
    4. 若启用 S3/R2 冷归档：
       a) PutObject 上传至 `<prefix>/orgs/<slug>/<dataset>/dt=YYYY-MM-DD/part-<seq>.parquet.berth`（默认 prefix 为 `berth-cold-archive`）
       b) 校验 ETag / SHA-256（或读回校验）
       c) 更新并上传该组织的 manifest.json（带分区、时间范围、行数、大小、SHA-256）
       d) 若模式为 "s3_only"（省控制节点磁盘），上传校验通过后删除本地分片副本，仅保留 manifest 缓存
    5. 推进 hot 库的 cold_<dataset> watermark
    6. 仅在步骤 1–5 全部成功后，Prune 才允许删除 hot 库中 <= watermark 的原始明细
```

> **故障退避策略**：若 S3/R2 不可达，默认暂存本地 `archive/` 目录（受单组织/平台本地冷暂存上限保护）并随周期 sweep 重试，同时在面板日志记录警告；本地暂存也满时，按管理员配置策略决定“降级按热库 FIFO 淘汰并记录警告（`fifo_with_alert`）”还是“暂停清理等待干预（`pause_prune`）”（默认：`fifo_with_alert`，保护控制节点磁盘不被打满）。

### 6.3 冷归档配置与读取能力

- **配置与凭据管理**：在「平台设置 → 遥测与冷热归档」（`PUT /api/v1/platform/telemetry`）独立配置冷归档 S3/R2 目标（`endpoint`、`region`、`bucket`、`prefix`，默认前缀 `berth-cold-archive`，可选复用与 DR 同一存储桶下的独立前缀；凭据用 `secrets.Box.SealSystemSecret` 密封保存，仅返回 `credentials_configured` 与 `access_key_last4`，更改 `endpoint` 或 `bucket` 时强制重新输入凭据）。
- **查询与导出路径**：
  - **Web UI（组织级）**：在 OTel 与 WAF 页面提供「历史归档分区列表」（按天列出已归档条数、体积、状态），支持按天/分区下载解密后的 `.parquet` 文件（仅组织级 `eng` / `owner`，带限流、审计日志与 `Cache-Control: no-store`），并支持按 `trace_id` / `request_id` 在选定单日分区内做纯 Go RowGroup 裁剪检索。
  - **运营者 CLI**：
    - `berth-panel archive status`：查看各组织温/冷用量与远端同步水位；
    - `berth-panel archive export --org <slug> --dataset otel-traces|waf-events --from 2025-01-01 --to 2025-12-31 --out ./export/`：流式拉取并解密为标准 `.parquet` 目录；
    - `berth-panel archive sync-down --data-dir <dir>`：灾备恢复后按需把远端冷归档拉回本地。

---

## 7. 灾备（`.bdr`）、恢复与面板迁移（`panelmove`）集成方案

这是本次设计的核心约束之一，按“**温层必保、冷层增量、旧版兼容**”设计：

### 7.1 `.bdr` 归档格式升级（Manifest Format v2，向下兼容 v1）

现有 [disaster/archive.go](../../internal/panel/disaster/archive.go) 使用 `Manifest.Format = 1` 与严格白名单 `allowed(name)`。

- **新增白名单路径**（当对应文件存在时默认纳入 `.bdr`）：
  - `telemetry/system/stats-<YYYY>.db`（温层系统 3 年汇总）
  - `telemetry/orgs/<org-slug>/stats-<YYYY>.db`（温层组织 3 年汇总）
  - `otel/<org-slug>/stats-<YYYY>.db`（温层 OTel 3 年汇总）
  - 可选：`telemetry/system/hot.db`、`telemetry/orgs/<org-slug>/hot.db`、`otel/<org-slug>/metrics.db`、`otel/<org-slug>/traces.db`（用于 `--include-hot-telemetry`、`--dr-include-hot-telemetry`、`--final` 面板迁移与 `panelmove` 最终快照，确保迁移切换后 7d/30d 细粒度曲线、近期 Trace 与错误追踪状态零断档；定时 S3 DR 默认仅打温层，并在快照前自动触发 `telemetry.Manager.PrepareBackup` 刷新已结束自然日的温层汇总并重试未完成的冷归档清理）。
  - 显式本地/定时开关：`berth-panel backup --include-cold-archive` 与定时灾备 `--dr-include-cold-archive`（`BERTH_DR_INCLUDE_COLD_ARCHIVE=1`）允许将本地 `<DataDir>/archive/**` 一并打入 `.bdr`（并在检测存在本地冷归档但未传入开关时在 `stderr` 提示）；`--exclude-telemetry` / `--dr-exclude-telemetry` 允许紧急最小化灾备（仅核心 `berth.db` + 密钥）。`Manifest.Telemetry` 记录本次归档包含的 `warm` / `hot` / `cold` 分层布尔与文件数摘要。
- **快照方式优化（快且一致）**：
  - **已封档往年文件（`sealed=1`）**：只读不可变，直接 `copyPrivate` + SHA-256 校验，**无需 `VACUUM INTO`**，几乎零 CPU/锁开销。
  - **当年活跃 `stats-<YYYY>.db` / `hot.db`**：执行在线 `VACUUM INTO` 生成一致快照（文件通常仅几 MB～几十 MB，耗时毫秒到秒级）。
- **限制与校验增强**：
  - `maxFiles` 从 `4096` 提升至 `16384`（3 年 × 多组织仍保持严格上限防 zip-bomb）；`maxArchiveBytes` 保持 `32 GiB`（温层 3 年汇总远小于此值）。
  - `Restore` 同时兼容 `Format == 1`（老备份无遥测目录）与 `Format == 2`（含温层/热层/冷层分片），新增校验：
    1. 对每个恢复的 `telemetry/**.db` 和 `otel/**.db`（含 `metrics.db`、`traces.db`）执行 `PRAGMA quick_check`；
    2. 校验 `telemetry_meta.org_id` / `otel_meta.org_id` 与 `berth.db` `orgs` 表中的 `(org_id, slug)` 一致，防止错位或篡改；
    3. 对包含的冷归档 `archive/orgs/<slug>/manifest.json` 校验组织归属、`pending_purges` 合法性，以及每个本地 Parquet 分区文件的存在性与 SHA-256 一致性；
    4. 恢复后把 `sealed=1` 的年度分片维持 `0400` 只读权限。
  - 更新 `disaster.NotInBackup()` 提示文案：明确说明热层工作库（除非传入 `--include-hot-telemetry` / `--final`）与冷层原始归档（S3/R2 增量同步，除非传入 `--include-cold-archive`）未打入默认 `.bdr`。

### 7.2 定时 S3 灾备（`--dr-*`）与冷层增量协同

- **每日 `.bdr`**：体积小、全量自包含（核心控制面 + 3 年温层汇总），维持现有“本地先完整 `Restore` 演练验证 → 上传 S3 → 读回逐字节校验 → 清理过期 `.bdr`”的强验证语义。
- **冷层 S3 增量归档**：运行在独立的前缀 `<prefix>/orgs/<slug>/<dataset>/dt=YYYY-MM-DD/`（默认 `berth-cold-archive`，可复用 DR 桶或指向独立冷归档桶），每个分片**只上传一次**、不可变、按 3 年 TTL 滚动删除旧日期目录，避免每天重复上传数十 GB 冷数据。
- **故障全量恢复路径**：
  1. `berth-panel restore --input <latest.bdr> ...` → 立刻恢复全部控制面状态 + **完整 3 年趋势汇总图表**，面板即刻上线服务；
  2. 面板启动后自动连接冷归档 S3 桶读取 `manifest.json`（零拷贝即可浏览/下载过去 3 年的冷归档分区），若需要本地副本再异步执行 `berth-panel archive sync-down`。

### 7.3 面板在线迁移（`panelmove`）集成

- **温层 3 年汇总 + 热层统计**：随 `panelmove` 现有的预备快照与最终快照（`disaster.Create` / `Restore`）自动迁至目标节点，无需额外手工步骤。
- **本地未上云的冷归档（如有）**：完全沿用现有 `panelmove` 的镜像仓库预拷贝模式（见 [RECOVERY.md](../RECOVERY.md) §4a）：
  - 准备阶段在 `/api/v1/panel-move/archive/...`（迁移令牌派生的只读 bearer）按 `manifest.json` 比对 SHA-256 增量流式拉取到目标机；
  - 切换后仅补齐准备阶段之后新生成的极少量分片，**绝不拉长停写切换窗口**。

### 7.4 PostgreSQL 面板模式（[POSTGRES.md](../POSTGRES.md)）的行为一致性

- 在 PostgreSQL 面板模式下，独立遥测目录（`telemetry/`、`otel/`、`archive/`）同样存放在控制节点的 `--data-dir` 下，**SQLite 与 PostgreSQL 面板的 3 年分层存储、查询代码路径、配额与冷归档完全一致**。
- 区别仅在于灾备：PostgreSQL 面板本来就不使用 `berth-panel backup`（见 [POSTGRES.md](../POSTGRES.md)），因此额外提供一个独立的轻量子命令 `berth-panel telemetry-backup` / `telemetry-restore`（复用同一套加密 tar 框架），方便 PG 面板运营者在 `pg_dump` 之外一并备份控制节点的 3 年温层分片。

### 7.5 服务 / 项目删除时的全层数据彻底清理

删除服务（`DELETE /orgs/{org}/services/{service}`）或项目（`DELETE /orgs/{org}/projects/{project}`）时，通过 `deploy.Hooks.ServicesDeleted` 联动 `telemetry.Manager.PurgeService` / `PurgeProject`，确保被删目标的冷热数据无残留：

1. **热层 SQLite**：删除 `telemetry/orgs/<slug>/hot.db` 中对应 `service_id` / `project_id` 的指标、HTTP、Edge 流量与 WAF 事件，以及 `otel/<slug>/{traces,metrics}.db` 中对应的 Traces、Spans、Error Issues / Buckets、RED 指标并重新统计用量与回收空间（`incremental_vacuum`）。
2. **温层年度分片（含已封档 `0400` 往年分片）**：对活跃与已封档的 `telemetry/orgs/<slug>/stats-<YYYY>.db`、`otel/<slug>/stats-<YYYY>.db` 先只读探测是否命中目标行；未命中则原封不动，命中时由 `telemetry.PurgeSealedShard` 临时 `chmod 0600` → 事务删除 → 校验 `wal_checkpoint(TRUNCATE)` & `journal_mode=DELETE` → `VACUUM` → 清理 `-wal`/`-shm` → 重新 `chmod 0400` 封档。
3. **冷层 Parquet（本地 + S3/R2，防崩溃/防断网）**：先将删除意图原子持久化至 `manifest.json` 的 `pending_purges`；读/查/导出路径立即按 `pending_purges` 过滤掉已删服务行与跨服务分布式 Trace 中的子 Span；随后清理全部受影响分区——全为已删服务行的分区从本地与 S3/R2 删除并逐分区落盘 `manifest.json`，与其他服务混存的分区则分配新的 `part-NNNN` 文件名与独立派生密钥流式重写、上传至新 S3 key、原子提交 `manifest.json` 后再清理旧分区文件（杜绝原地覆盖导致的崩溃损坏）；若当时 S3 不可达或进程异常退出，后台 `SweepAll`（即便 `mode=off`）、`SyncDownOrg` 及 `PrepareBackup` 会持续幂等重试直至清零。

---

## 8. 历史数据平滑迁移策略（从 `berth.db` / PG 迁出）

为避免升级卡死或停机，从现有主库迁移采用**零停机双读 + 后台回填**：

1. **写入切换**：新版本面板启动后，所有新到达的 `metrics`、`node_metrics`、`http_metrics`、`edge_traffic_hourly`、`waf_events` 直接写入 `telemetry/` 的 `hot.db`。
2. **启动后台一次性回填**：启动异步迁移协程，分批将主库（`berth.db` 或 PG）中残留的 7 天指标、30 天 Edge 流量与 7–90 天 WAF 事件回填至 `telemetry/`（幂等 `ON CONFLICT DO UPDATE` / `INSERT OR IGNORE`），同时生成首批日级汇总；完成后记录迁移标记并清空旧表（SQLite 下触发增量释放）。
3. **双读兜底**：在回填未完成前，查询接口合并读取 `telemetry/` 与主库旧表；回填完成后彻底关闭旧表查询路径。
4. **OTel 零迁移**：既有 `otel/<org-slug>/{metrics,traces}.db` 位置不变，升级后后台直接从现有 `service_red_1h` 与 `error_buckets_1h` 一次性回填最近 90 天的 `stats-<YYYY>.db` 日表，立即提速 90 天查询。

---

## 9. API 与 Web UI 变更概览

### 9.1 后端 API

| 路由 | 变更内容 |
|---|---|
| `GET /api/v1/orgs/{org}/services/{service}/edge-traffic` | `range` 扩展为 `today \| 24h \| 7d \| 30d \| 90d \| 180d \| 1y \| 3y` 及自定义 `from`/`to`（最长 1095d） |
| `GET /api/v1/orgs/{org}/services/{service}/otel/red` | `parseOTelTimeRange` 上限从 `91d` 放宽至 `1096d`，自动路由 `1m → 1h → 1d`；返回 `resolution_seconds` |
| `GET /api/v1/orgs/{org}/services/{service}/metrics` | 放宽 `since` 至最长 `3y`，自动路由 `1m → 1h → 1d`，响应向后兼容新增 `resolution_seconds`、`tier` 及 `series[]`（含 `cpu_milli_max`、`memory_mb_max`、`replicas_avg/max`） |
| `GET /api/v1/orgs/{org}/services/{service}/http-metrics` | 放宽 `since` 至最长 `3y`，新增 `1h` / `1d` 分辨率 |
| `GET /api/v1/nodes/{node}/metrics` | 放宽 `since` 至最长 `3y`，自动路由 `1m → 1h → 1d` |
| `GET /api/v1/orgs/{org}/projects/{project}/waf/trend` | **新增按天趋势序列查询**（`7d`\|`30d`\|`90d`\|`180d`\|`1y`\|`3y`，最长 `3y`，读 `waf_daily_stats`） |
| `GET/PUT /api/v1/platform/telemetry` | **新增平台设置接口**（仅平台管理员）：热/温/冷各层保留天数（热 `7–90`、温 `30–1095`、冷 `90–1095`）、单组织磁盘配额、冷归档 S3/R2 目标与加密选项、全局与单组织用量总览 |
| `GET /api/v1/orgs/{org}/telemetry/archives` | **新增冷归档分区列表接口**（组织级查看权限 `org:admin`、`access_scope: all_projects`）：按数据集列出可下载的冷归档分区元数据 |
| `POST /api/v1/orgs/{org}/telemetry/archives/export` | **新增冷归档下载/单日检索接口**（带限流、审计、`Cache-Control: no-store`） |

### 9.2 Web UI

- **服务「分析」→ Edge / Evumi**：时间范围选择器统一支持 `今天 / 24小时 / 7天 / 30天 / 90天 / 180天 / 1年 / 3年`（Evumi 侧同步扩展 `AnalyticsRangePreset`）。
- **服务 / 项目 OTel**：RED 与错误趋势支持最长 `3 年` 范围；Traces 页面在所选日期早于热保留期且已开启冷归档时，展示对应日期的冷归档下载/单日检索入口。
- **服务「指标」/ 节点内存 / WAF**：增加 `30天 / 90天 / 1年 / 3年` 切换，图表 Tooltip 自动展示均值与峰值（avg / max）。
- **平台设置 → 遥测与冷热归档**：集中管理各层保留天数（热 7–90 天、温 30–1095 天、冷 90–1095 天）、单组织容量配额、本地/S3 冷归档配置与健康状态、以及各组织热/温/冷磁盘占用明细。

---

## 10. 分阶段实施路线与验收标准

### Phase 1：独立遥测存储内核与年度分片引擎（基础设施）
- 新建 `internal/panel/telemetry` 包：实现通用按组织/系统隔离的 SQLite 句柄池（LRU、5m 空闲关闭、`telemetry_meta` 归属校验）、年度分片打开/封档（Seal）/只读不可变模式/3 年整文件过期删除、以及用量统计。
- 在 `internal/core` 增加平台遥测保留策略类型（`TelemetryPlatform`，校验热 `7–90` / 温 `30–1095` / 冷 `90–1095` 天）及校验逻辑。
- 在 `internal/panel/otelstore` 接入年度分片 `stats-<YYYY>.db`（`service_red_1d`、`error_buckets_1d`）与 `QueryRED` 三级路由。
- **验收**：跨租户隔离测试、并发打开/淘汰句柄测试、封档只读重开测试、1095 天查询基准测试（< 50 ms）全部通过 `go test -race`。

### Phase 2：全量业务温层 3 年 Rollup + 主库剥离 + API / UI 升级
- 实现 Edge 流量（`edge_traffic_daily`）、容器指标（`service_metrics_1h/1d`）、节点指标（`node_metrics_1h/1d`）、HTTP 指标（`http_metrics_1h/1d`）、WAF（`waf_daily_stats`）的热写迁移与后台 Rollup 任务。
- 实现启动时从 `berth.db` / PG 的一次性零停机回填与双读过渡，并把既有 `PruneMetrics` / `PruneEdgeTraffic` / `PruneWAFEvents` 改为严格遵循水位线。
- 升级所有对应 HTTP API、i18n 与前端图表时间选择器（含 Evumi `180d / 1y / 3y`）。
- **验收**：全量单元测试 + Cross-Tenant 测试 + `make test-postgres` + 前端 `pnpm typecheck && pnpm test`。

### Phase 3：灾备（`.bdr` v2）、恢复校验与面板迁移集成
- 升级 `internal/panel/disaster`：Manifest v2 向下兼容 v1、白名单纳入 `telemetry/**` 与 `otel/*/stats-*.db`、封档直拷 + 活跃 `VACUUM INTO`、恢复期 `PRAGMA quick_check` 与 `org_id` 一致性校验。
- `cmd/berth-panel/disaster.go` 增加 `--exclude-telemetry`、`--dr-include-hot-telemetry`，并为 PG 面板提供 `telemetry-backup` / `telemetry-restore`。
- `internal/panel/panelmove` 集成热/温快照传递，并验证迁移后 3 年图表无断层。
- **验收**：v1 老备份兼容恢复测试、v2 含温层全量备份→篡改检测→恢复→新面板读取 3 年数据端到端测试、PG 模式测试。

### Phase 4：Step 2 — 冷层原始明细 Parquet 归档与 S3/R2 增量同步
- 新建 `internal/panel/coldarchive` 包：纯 Go Zstd Parquet 写入器（OTel Traces/Spans、WAF Events）、可选 XChaCha20-Poly1305 分帧加密、Archive-Before-Prune 水位线调度器。
- 接入 S3/R2 增量上传校验与 `manifest.json` 索引管理、单组织冷容量帽与 3 年到期分区目录自动清理。
- 落地 `berth-panel backup --include-cold-archive`、`berth-panel archive {status,export,sync-down}` CLI、`panelmove` 本地冷归档增量预拷贝，以及平台管理 UI 与组织冷归档下载入口。
- **验收**：归档中途崩溃/S3 断网幂等重试测试（确保热库不丢数据）、加解密 Parquet 往返与 DuckDB CLI 可读性校验、本地与远端 3 年配额 FIFO 淘汰测试。

---

## 11. 风险、边界与未来可扩展性

1. **内存与磁盘边界**：Parquet 编码以固定小批次（4,096 行/RowGroup）流式落盘，避免大查询/大导出冲破 `GOMEMLIMIT=128MiB`；所有组织温层与冷层均有可配磁盘上限，防止单一高流量租户撑爆控制节点磁盘。
2. **现有模块边界不冲突**：
   - OTel Hop 3 外部导出（VictoriaTraces / Grafana LGTM / Jaeger）与 Log Drains 继续保持完全独立、并行可用。
   - Evumi 仍是专业站点访客分析（多维漏斗、来源/国家/浏览器明细），Berth Edge 侧重零脚本服务器侧请求与异常分析，两者定位互补。
3. **面向未来 DuckDB 插件的平滑预留**：
   - Phase 4 产出的冷归档已经是标准按天分区 Zstd Parquet（`orgs/<slug>/<dataset>/dt=YYYY-MM-DD/part-*.parquet`）。
   - 如果未来真有大量用户提出“必须在 Berth Web UI 内对 3 年原始 Trace / WAF 明细做任意多维 SQL 聚合”，只需挂载一个可选、按需拉起、空闲退出的 `berth-duckdb` 只读控制面插件读取这批现成分区即可，**底层数据与架构无需推倒重来**。

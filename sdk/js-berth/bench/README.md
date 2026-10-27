# Document database benchmark

These are measured results, not a prediction for a production node. The harness compares:

1. Bun `bun:sqlite`, synchronous local file calls.
2. Bun with `@libsql/client` using a local `file:` database and its native driver.
3. Bun with `@libsql/client` over loopback HTTP to `sqld` in a Docker Linux VM.

Every path runs raw SQL and the document SDK on the same JSON table, dataset, expression index and statement shapes. Raw SQL templates are captured from the SDK once before timing, then replayed directly with bound values and JSON decoding. Thus the comparison isolates SDK validation/query compilation/materialization overhead rather than comparing different SQL algorithms. This is deliberately **not** a comparison against a hand-designed relational schema.

The primary matrix uses WAL + `synchronous=NORMAL` on all three paths. The pinned server rejects client PRAGMA writes and reports NORMAL; its settings are recorded, not assumed. This is weaker than the local SDK adapters' default FULL. A separate local-only FULL matrix measures that default. The harness refuses mismatched synchronous settings. Equal PRAGMA values do not make macOS APFS and the Docker Linux storage stack identical, and neither result establishes replication or node-loss durability.

## Reproduce

Use Bun and Docker; install the locked SDK dependencies first. This harness **deletes `_berth_documents` contents** on its chosen server. Only point it at the disposable container below. It accepts an explicitly supplied loopback URL, never production bindings from `LIBSQL_URL`.

```sh
cd sdk/js-berth
pnpm install --frozen-lockfile

docker run --detach --rm --name berth-document-bench-v007 \
  --publish 127.0.0.1:18085:8080 --env SQLD_NODE=standalone \
  ghcr.io/tursodatabase/libsql-server:v0.24.33

# Wait until the new server answers /health, then collect the matched matrix.
curl --fail http://127.0.0.1:18085/health
BENCH_SYNCHRONOUS=NORMAL BENCH_LIBSQL_URL=http://127.0.0.1:18085 \
  BENCH_OUTPUT=bench/results-normal.json bun bench/documents.ts

# Default durability of the two local convenience factories.
BENCH_SYNCHRONOUS=FULL BENCH_OUTPUT=bench/results-full-local.json bun bench/documents.ts

docker stop berth-document-bench-v007
```

The image used for the checked-in run resolved to digest `sha256:f8ca0134cdded747793888e48591aece07647d9d598d3ac229aabfa93159ca88`. Runtime/engine versions, host CPU, actual PRAGMA readings, start/end time, query plans, counts and all measurements are in the JSON files.

`BENCH_SIZES=1000,10000,100000`, `BENCH_SAMPLES=120` and `BENCH_CONCURRENCY=8` are the defaults. Each document has deterministic id, indexed and unindexed integer fields, a counter and a fixed payload. Seeding uses transactions of 500 and is excluded from timing. Each operation has 120 samples, except full scans (60) and concurrent increments (240). Each suite asserts the final counter equals 240 and the final document count equals the seed count plus one. No retries are performed; errors are counted and fail the run.

The concurrent local cases issue eight promises but native local calls serialize on the Bun event loop; HTTP permits eight outstanding requests. They measure the default one-process worker usage pattern, **not** eight independent local writers. A separate test uses four Node worker threads and separate libSQL connections to verify that 400 atomic increments are not lost. CPU scheduling, filesystem caches, WAL checkpoints and a single fixed execution order can affect short measurements. Repeat runs before using small differences to make a decision.

## Recorded run

Host: Apple M4 Max, macOS arm64, Bun 1.3.14, `@libsql/client` 0.17.4. Bun SQLite reports 3.54.0; local and HTTP libSQL report SQLite 3.45.1. The primary run completed all 126 timed cases without errors; every counter/count assertion passed. The supplemental FULL run completed 84 timed cases without errors.

The table below selects SDK results at 100,000 documents, with matched WAL/NORMAL durability. Values are milliseconds; full raw-SQL comparisons and 1k/10k cases remain in [results-normal.json](results-normal.json).

| Path | Operation | P50 ms | P95 ms | operations/s |
| --- | --- | ---: | ---: | ---: |
| bun-sqlite | readById | 0.011 | 0.017 | 79236 |
| bun-sqlite | indexedEquality | 0.012 | 0.016 | 78605 |
| bun-sqlite | unindexedEquality | 36.751 | 38.694 | 27 |
| bun-sqlite | updateIncrement | 0.020 | 0.047 | 42925 |
| bun-sqlite | concurrentIncrement | 0.146 | 0.222 | 52077 |
| libsql-file | readById | 0.015 | 0.020 | 63600 |
| libsql-file | indexedEquality | 0.016 | 0.021 | 59407 |
| libsql-file | unindexedEquality | 42.878 | 45.400 | 23 |
| libsql-file | updateIncrement | 0.047 | 0.092 | 18209 |
| libsql-file | concurrentIncrement | 0.342 | 3.436 | 4979 |
| libsql-http-loopback | readById | 0.442 | 0.675 | 2133 |
| libsql-http-loopback | indexedEquality | 0.483 | 0.584 | 2032 |
| libsql-http-loopback | unindexedEquality | 42.099 | 43.884 | 24 |
| libsql-http-loopback | updateIncrement | 2.849 | 3.939 | 334 |
| libsql-http-loopback | concurrentIncrement | 48.307 | 60.571 | 162 |

With the default local WAL/FULL setting, SDK update P50/P95 at 100k was 0.044/0.058 ms for Bun SQLite and 0.069/0.118 ms for local libSQL in this run. See [results-full-local.json](results-full-local.json). The consistent practical finding is that an indexed predicate avoids a full JSON scan; the HTTP transport and server write path add work that a local file does not perform. Some SDK read measurements are faster than raw SQL in this single run, which reflects run-order and timing variation, not an SDK acceleration claim.

## Multiple Bun processes sharing one local SQLite file

```sh
BUN_CONCURRENCY_OUTPUT=bench/results-bun-multiprocess.json bun test/documents.concurrency.bun.ts
```

This separate correctness test launches **four OS processes**, each with its own Bun SQLite connection, plus two reader processes. A start barrier overlaps their lifetimes. Every writer attempts 250 atomic increments while replacing a nested JSON snapshot; readers check monotonically increasing counters and consistent snapshot fields. Each writer yields every five writes so readers and competing writers both get execution time. A fresh connection after all writers exit verifies the persisted final value.

The checked-in run completed 1,000 of 1,000 writes and 191 document read checks with a final counter of 1,000. It recorded zero busy errors, failed operations or invalid/torn JSON reads. WAL/FULL and a 5,000 ms SQLite lock wait are used. **There is no application retry**: attempts, successful operations, driver busy errors and other failures are counted separately, and any failure fails the test. The instrumentation observes native SQLite errors before the SDK translates them into its public error shape.

This tests writers on one host and one local filesystem. It does not test SQLite over a network filesystem or turn a local file into a replicated database. Production/preview worker containers use separate named volumes; the process test deliberately shares a file to exercise the document update's atomicity under contention.

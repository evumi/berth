// Run with Bun. See bench/README.md; no production endpoint is selected implicitly.
import { Database } from 'bun:sqlite';
import { createClient, type Client } from '@libsql/client';
import { mkdtemp, readFile, writeFile, rm } from 'node:fs/promises';
import { tmpdir, cpus, platform, arch } from 'node:os';
import { join, resolve } from 'node:path';
import { createDocumentStore, type DocumentClient, type SQLValue } from '../src/documents.js';

const sizes = (process.env.BENCH_SIZES ?? '1000,10000,100000').split(',').map(Number);
const samples = Number(process.env.BENCH_SAMPLES ?? 120);
const concurrency = Number(process.env.BENCH_CONCURRENCY ?? 8);
const httpURL = process.env.BENCH_LIBSQL_URL;
const synchronous = process.env.BENCH_SYNCHRONOUS ?? 'FULL';
if (!['NORMAL', 'FULL'].includes(synchronous)) throw new Error('BENCH_SYNCHRONOUS must be NORMAL or FULL');
const libsqlVersion = JSON.parse(await readFile(new URL('../package.json', import.meta.resolve('@libsql/client')), 'utf8')).version;
const output = resolve(process.env.BENCH_OUTPUT ?? 'bench/results.json');
if (sizes.some(n => !Number.isInteger(n) || n < 100 || n > 1000000) || !Number.isInteger(samples) || samples < 10 || !Number.isInteger(concurrency) || concurrency < 1 || concurrency > 64) throw new Error('Invalid benchmark settings');
if (httpURL && !['127.0.0.1', 'localhost', '[::1]'].includes(new URL(httpURL).hostname)) throw new Error('Benchmark HTTP server must be loopback');
const temporary = await mkdtemp(join(tmpdir(), 'berth-document-bench-'));
type Statement = { sql: string; args: SQLValue[] };
type Backend = { name: string; path: string; client: DocumentClient; seed(statements: Statement[]): Promise<void>; close(): void; metadata: Record<string, unknown> };
const backends: Backend[] = [];
const results: Record<string, unknown>[] = [];
const errors: Record<string, unknown>[] = [];
const started = new Date().toISOString();

async function metadata(client: DocumentClient) {
  const out: Record<string, unknown> = {};
  for (const [key, sql] of Object.entries({ sqliteVersion: 'SELECT sqlite_version() AS version', journalMode: 'PRAGMA journal_mode', synchronous: 'PRAGMA synchronous', pageSize: 'PRAGMA page_size', busyTimeout: 'PRAGMA busy_timeout' })) {
    try { out[key] = (await client.execute({ sql, args: [] })).rows[0]; } catch { out[key] = 'unavailable'; }
  }
  return out;
}
async function libsqlBackend(name: string, url: string): Promise<Backend> {
  const client = createClient({ url });
  const configuration: Record<string, unknown> = {};
  for (const sql of ['PRAGMA journal_mode=WAL', `PRAGMA synchronous=${synchronous}`, 'PRAGMA busy_timeout=100']) {
    try { await client.execute(sql); configuration[sql] = 'accepted'; } catch { configuration[sql] = 'rejected'; }
  }
  return { name, path: url.startsWith('file:') ? 'Bun -> @libsql/client native local file (same event loop)' : 'Bun -> @libsql/client HTTP -> Docker Linux VM -> sqld', client,
    async seed(statements) { await client.batch(statements, 'write'); }, close: () => client.close(), metadata: { configuration, ...await metadata(client) } };
}
function doc(i: number) { return { _id: `id-${String(i).padStart(9, '0')}`, indexed: i, unindexed: i, counter: 0, payload: 'repeatable payload '.repeat(4) }; }
const TABLE = '"_berth_documents"';
const INSERT = `INSERT INTO ${TABLE} (collection, id, data) VALUES (?, ?, ?)`;
const COL = 'benchmark';
function quantile(values: number[], q: number) { return values[Math.max(0, Math.ceil(values.length * q) - 1)] ?? 0; }

async function measure(backend: Backend, size: number, mode: string, operation: string, count: number, parallel: number, fn: (i: number) => Promise<unknown>) {
  const latencies: number[] = []; let next = 0, failed = 0;
  const start = performance.now();
  await Promise.all(Array.from({ length: parallel }, async () => {
    while (next < count) {
      const i = next++, before = performance.now();
      try { await fn(i); } catch { failed++; }
      latencies.push(performance.now() - before);
    }
  }));
  const elapsed = performance.now() - start;
  latencies.sort((a, b) => a - b);
  const record = { backend: backend.name, size, mode, operation, count, concurrency: parallel, errors: failed, elapsedMs: elapsed, opsPerSecond: (count - failed) / (elapsed / 1000), p50Ms: quantile(latencies, .5), p95Ms: quantile(latencies, .95) };
  results.push(record);
  console.error(JSON.stringify(record));
  if (failed) throw new Error(`${operation} failed ${failed} times`);
}

async function suite(backend: Backend, size: number, mode: 'rawSQL' | 'documentSDK') {
  const client = backend.client, store = createDocumentStore(client), collection = store.collection(COL);
  await store.ready();
  await client.execute({ sql: `DELETE FROM ${TABLE}`, args: [] });
  for (let start = 0; start < size; start += 500) {
    const batch: Statement[] = [];
    for (let i = start; i < Math.min(size, start + 500); i++) { const d = doc(i); batch.push({ sql: INSERT, args: [COL, d._id, JSON.stringify(d)] }); }
    await backend.seed(batch);
  }
  const index = await collection.createIndex({ indexed: 1 });
  // Capture SDK-generated SQL once, outside timing. Raw SQL replays identical
  // statement shapes and bindings, isolating validation/compiler/decoding cost.
  const captured: Statement[] = [];
  const capture = createDocumentStore({ async execute(statement) {
    if (!statement.sql.startsWith('CREATE TABLE')) captured.push(statement);
    return { rows: [] };
  } }).collection(COL);
  await capture.findOne({ _id: doc(0)._id }); const read = captured.pop()!;
  await capture.find({ indexed: 0 }).limit(20).toArray(); const indexed = captured.pop()!;
  await capture.find({ unindexed: 0 }).limit(20).toArray(); const scan = captured.pop()!;
  await capture.updateOne({ _id: doc(0)._id }, { $inc: { counter: 1 } }); const increment = captured.pop()!;
  await capture.deleteOne({ _id: doc(0)._id }); const deletion = captured.pop()!;
  const plan = await client.execute({ sql: 'EXPLAIN QUERY PLAN ' + indexed.sql, args: indexed.args });
  results.push({ backend: backend.name, size, mode, operation: 'queryPlan', index, details: plan.rows });
  const raw = async (template: Statement, last: SQLValue, readJSON = false) => {
    const args = [...template.args];
    // Every template's varying predicate is the last non-pagination binding.
    args[template === indexed || template === scan || template === read ? 1 : args.length - 1] = last;
    const rows = (await client.execute({ sql: template.sql, args })).rows;
    return readJSON ? rows.map(row => JSON.parse(String(row.data))) : rows;
  };
  const isSDK = mode === 'documentSDK';
  // Warm up prepared statements and JIT without changing measured data.
  for (let i = 0; i < 20; i++) await (isSDK ? collection.findOne({ _id: doc(i)._id }) : raw(read, doc(i)._id, true));
  const record = (operation: string, count: number, parallel: number, fn: (i: number) => Promise<unknown>) => measure(backend, size, mode, operation, count, parallel, fn);
  await record('readById', samples, 1, i => isSDK ? collection.findOne({ _id: doc((i * 7919) % size)._id }) : raw(read, doc((i * 7919) % size)._id, true));
  await record('indexedEquality', samples, 1, i => isSDK ? collection.find({ indexed: (i * 7919) % size }).limit(20).toArray() : raw(indexed, (i * 7919) % size, true));
  await record('unindexedEquality', Math.min(samples, 60), 1, i => isSDK ? collection.find({ unindexed: (i * 7919) % size }).limit(20).toArray() : raw(scan, (i * 7919) % size, true));
  await record('insert', samples, 1, i => { const d = doc(size + i); return isSDK ? collection.insertOne(d) : client.execute({ sql: INSERT, args: [COL, d._id, JSON.stringify(d)] }); });
  await record('updateIncrement', samples, 1, i => isSDK ? collection.updateOne({ _id: doc(i % size)._id }, { $inc: { counter: 1 } }) : raw(increment, doc(i % size)._id));
  await record('delete', samples, 1, i => isSDK ? collection.deleteOne({ _id: doc(size + i)._id }) : raw(deletion, doc(size + i)._id));
  await collection.insertOne({ _id: 'shared-counter', counter: 0 });
  await record('concurrentIncrement', samples * 2, concurrency, () => isSDK ? collection.updateOne({ _id: 'shared-counter' }, { $inc: { counter: 1 } }) : raw(increment, 'shared-counter'));
  const counter = (await collection.findOne({ _id: 'shared-counter' }))?.counter;
  if (counter !== samples * 2) throw new Error(`Lost update: ${counter}`);
  results.push({ backend: backend.name, size, mode, operation: 'correctness', counter, expectedCounter: samples * 2, remainingCount: await collection.countDocuments(), expectedCount: size + 1 });
  if (await collection.countDocuments() !== size + 1) throw new Error('Unexpected remaining count');
}

try {
  const db = new Database(join(temporary, 'bun.sqlite'));
  db.exec(`PRAGMA journal_mode=WAL; PRAGMA synchronous=${synchronous}; PRAGMA busy_timeout=100;`);
  const bunClient: DocumentClient = { async execute({ sql, args }) { return { rows: db.query(sql).all(...args) as Record<string, unknown>[] }; } };
  backends.push({ name: 'bun-sqlite', path: 'Bun -> bun:sqlite local file (synchronous same event loop)', client: bunClient,
    async seed(statements) { db.transaction(() => { const insert = db.query(INSERT); for (const stmt of statements) insert.run(...stmt.args); })(); }, close: () => db.close(), metadata: await metadata(bunClient) });
  backends.push(await libsqlBackend('libsql-file', `file:${join(temporary, 'libsql.sqlite')}`));
  if (httpURL) backends.push(await libsqlBackend('libsql-http-loopback', httpURL));
  for (const backend of backends) {
    const actual = (backend.metadata.synchronous as { synchronous?: number })?.synchronous;
    if (actual !== (synchronous === 'FULL' ? 2 : 1)) throw new Error(`Durability mismatch for ${backend.name}: expected ${synchronous}, got ${actual}`);
  }
  for (const backend of backends) for (const size of sizes) for (const mode of ['rawSQL', 'documentSDK'] as const) {
    try { await suite(backend, size, mode); } catch (error) { errors.push({ backend: backend.name, size, mode, message: String(error) }); }
  }
} catch (error) {
  errors.push({ stage: 'setup', message: String(error) });
} finally {
  for (const backend of backends) backend.close();
  await writeFile(output, JSON.stringify({ started, finished: new Date().toISOString(), runtime: { bun: Bun.version, libsqlClient: libsqlVersion, nodeCompatibility: process.version, platform: platform(), arch: arch(), cpu: cpus()[0]?.model, logicalCPUs: cpus().length }, configuration: { sizes, samples, concurrency, durabilityRequested: `WAL + synchronous ${synchronous}`, remoteImage: httpURL ? 'ghcr.io/tursodatabase/libsql-server:v0.24.33' : null, seedTransactionSize: 500, remoteIncluded: Boolean(httpURL) }, backends: backends.map(({ name, path, metadata }) => ({ name, path, metadata })), results, errors }, null, 2) + '\n');
  await rm(temporary, { recursive: true, force: true });
}
console.error(`Saved ${output}; ${errors.length} suite errors.`);
if (errors.length) process.exitCode = 1;

import { mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { Worker } from 'node:worker_threads';
import { createClient, type Client } from '@libsql/client';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { createDocumentStore, DocumentError, type DocumentStore } from '../src/documents.js';
import { openLibSQLDocumentStore } from '../src/documents/libsql.js';

let folder: string, clients: Client[], store: DocumentStore;
function connect(): Client {
  const client = createClient({ url: `file:${join(folder, 'documents.sqlite')}` });
  clients.push(client); return client;
}
beforeEach(async () => {
  folder = mkdtempSync(join(tmpdir(), 'berth-documents-')); clients = [];
  const client = connect();
  await client.execute('PRAGMA journal_mode=WAL'); await client.execute('PRAGMA synchronous=FULL');
  store = createDocumentStore(client); await store.ready();
});
afterEach(() => { for (const client of clients) client.close(); rmSync(folder, { recursive: true, force: true }); });

it('round trips JSON without a business schema and keeps collections scoped', async () => {
  const a = store.collection('a'), b = store.collection("b' OR 1=1 --");
  await a.insertOne({ _id: 'same', name: "O'Reilly", nested: { flags: [true, null, 3] } });
  await b.insertOne({ _id: 'same', name: 'private' });
  expect(await a.findOne({ name: "O'Reilly" })).toEqual({ _id: 'same', name: "O'Reilly", nested: { flags: [true, null, 3] } });
  expect(await a.findOne({ name: "' OR 1=1 --" })).toBeNull();
  expect(await a.updateOne({}, { $set: { name: 'updated' } })).toEqual({ matchedCount: 1 });
  expect(await b.findOne()).toEqual({ _id: 'same', name: 'private' });
  expect(await a.deleteOne({})).toEqual({ deletedCount: 1 });
  expect(await a.countDocuments()).toBe(0); expect(await b.countDocuments()).toBe(1);
});

it('distinguishes null, missing, booleans, strings and numbers in filters', async () => {
  const c = store.collection('types');
  for (const d of [{ _id: 'missing' }, { _id: 'null', v: null }, { _id: 'boolean', v: true }, { _id: 'number', v: 1 }, { _id: 'string', v: '1' }]) await c.insertOne(d);
  const ids = async (f: object) => (await c.find(f).toArray()).map(d => d._id);
  expect(await ids({ v: null })).toEqual(['null']);
  expect(await ids({ v: true })).toEqual(['boolean']);
  expect(await ids({ v: 1 })).toEqual(['number']);
  expect(await ids({ v: '1' })).toEqual(['string']);
  expect(await ids({ v: { $exists: false } })).toEqual(['missing']);
  expect(await ids({ v: { $ne: null } })).toEqual(['boolean', 'missing', 'number', 'string']);
  expect(await ids({ v: { $in: [null, true, '1'] } })).toEqual(['boolean', 'null', 'string']);
  expect(await ids({ v: { $gte: 1, $lt: 2 } })).toEqual(['number']);
  expect(await ids({ $and: [{ v: { $exists: true } }, { $or: [{ v: null }, { v: 1 }] }] })).toEqual(['null', 'number']);
});

it('rejects unsafe query shapes, bounds scans and snapshots cursor filters', async () => {
  const c = store.collection('query');
  for (const filter of [{ "x') OR 1=1 --": 1 }, { 'a.0': 1 }, { x: { $where: 'evil' } }, { x: [1] }, { x: { $gt: null } }, { $or: [] }, { x: { $in: Array(101).fill(1) } }]) expect(() => c.find(filter)).toThrow(DocumentError);
  expect(() => c.find().limit(1001)).toThrow(); expect(() => c.find().skip(-1)).toThrow();
  for (let i = 0; i < 105; i++) await c.insertOne({ _id: String(i).padStart(3, '0'), score: i % 2 });
  expect((await c.find().toArray()).length).toBe(100);
  expect(await c.find().limit(0).toArray()).toEqual([]);
  expect((await c.find().sort({ score: -1 }).skip(1).limit(2).toArray()).map(d => d._id)).toEqual(['003', '005']);
  const filter = { score: 0 }; const cursor = c.find(filter); filter.score = 1;
  expect((await cursor.limit(1).toArray())[0]._id).toBe('000');
});

it('updates nested JSON atomically and reports matches rather than modifications', async () => {
  const c = store.collection('update');
  await c.insertOne({ _id: 'b', n: 3 }); await c.insertOne({ _id: 'a', n: 0, stale: 'x' });
  expect(await c.updateOne({}, { $inc: { n: 2, 'new.counter': 4 }, $set: { 'profile.active': true, payload: [1, null] }, $unset: { stale: true } })).toEqual({ matchedCount: 1 });
  expect(await c.findOne({ _id: 'a' })).toEqual({ _id: 'a', n: 2, new: { counter: 4 }, profile: { active: true }, payload: [1, null] });
  expect(await c.findOne({ _id: 'b' })).toEqual({ _id: 'b', n: 3 });
  expect(await c.updateOne({ _id: 'a' }, { $set: { n: 2 } })).toEqual({ matchedCount: 1 });
  expect(await c.updateOne({ _id: 'none' }, { $inc: { n: 1 } })).toEqual({ matchedCount: 0 });
  for (const update of [{ $set: { _id: 'other' } }, { $set: { '_id.x': 'other' } }, { $set: { a: 1 }, $inc: { 'a.b': 2 } }, {}]) await expect(c.updateOne({}, update)).rejects.toThrow(DocumentError);
});

it('rolls back all fields for nonnumeric increments, scalar parents, overflow and oversize', async () => {
  const c = store.collection('invalid');
  for (const v of [null, true, '2', {}, []]) {
    await c.insertOne({ _id: 'bad', v, marker: 'original' });
    await expect(c.updateOne({ _id: 'bad' }, { $set: { marker: 'changed' }, $inc: { v: 1 } })).rejects.toThrow(DocumentError);
    expect((await c.findOne({ _id: 'bad' }))?.marker).toBe('original');
    await c.deleteOne({ _id: 'bad' });
  }
  await c.insertOne({ _id: 'bad', parent: [], n: Number.MAX_VALUE });
  await expect(c.updateOne({}, { $set: { 'parent.child': 1 } })).rejects.toThrow();
  await expect(c.updateOne({}, { $inc: { n: Number.MAX_VALUE } })).rejects.toThrow();
  await expect(c.updateOne({}, { $set: { huge: 'x'.repeat(1024 * 1024 - 10) } })).rejects.toThrow();
  expect((await c.findOne())?.n).toBe(Number.MAX_VALUE);
});

it('rejects non-JSON, getters, holes, cycles and oversized documents before writes', async () => {
  const c = store.collection('bad'); const cyclic: any = {}; cyclic.self = cyclic;
  const getter = { get x() { throw new Error('must not run'); } };
  for (const doc of [{ v: undefined }, { v: NaN }, { v: Infinity }, { v: new Date() }, { v: BigInt(1) }, { v: new Map() }, { v: Array(1) }, cyclic, getter, { huge: 'x'.repeat(1024 * 1024) }, { _id: undefined }]) await expect(c.insertOne(doc as any)).rejects.toThrow(DocumentError);
  expect(await c.countDocuments()).toBe(0);
});

it('keeps the data id constraint true even for direct malformed inserts', async () => {
  for (const data of ['{}', '{"_id":null}', '{"_id":"other"}']) await expect(clients[0].execute({ sql: 'INSERT INTO _berth_documents VALUES (?,?,?)', args: ['x', 'id', data] })).rejects.toThrow();
});

it('uses a real expression index and shares its spec without sharing collection data', async () => {
  const c = store.collection('indexed');
  await c.insertOne({ _id: 'one', profile: { score: 7 } });
  const index = await c.createIndex({ 'profile.score': 1 });
  expect(await store.collection('other').createIndex({ 'profile.score': 1 })).toBe(index);
  const plans: string[] = [];
  const recording = createDocumentStore({ async execute(stmt) {
    if (stmt.sql.startsWith('SELECT id')) {
      const plan = await clients[0].execute({ ...stmt, sql: 'EXPLAIN QUERY PLAN ' + stmt.sql });
      plans.push(...plan.rows.map(r => String(r.detail)));
    }
    return clients[0].execute(stmt);
  } });
  expect((await recording.collection('indexed').findOne({ 'profile.score': 7 }))?._id).toBe('one');
  expect(plans.join(' ')).toContain(index);
  expect(plans.join(' ')).toContain('<expr>=?');
});

it('increments concurrently in four independent worker threads without losing updates', async () => {
  const c = store.collection('counter'); await c.insertOne({ _id: 'one', n: 0 });
  const source = `
    import { workerData, parentPort } from 'node:worker_threads';
    import { createRequire } from 'node:module';
    const require = createRequire(workerData.moduleURL);
    const { createClient } = require('@libsql/client');
    const { createDocumentStore } = await import(workerData.sdkURL);
    const client = createClient({url: workerData.url});
    try {
      await client.execute('PRAGMA busy_timeout=5000');
      const collection = createDocumentStore(client).collection('counter');
      for (let i=0; i<100; i++) await collection.updateOne({_id:'one'}, {$inc:{n:1}});
      parentPort.postMessage('done');
    } finally { client.close(); }
  `;
  await Promise.all(Array.from({ length: 4 }, () => new Promise<void>((resolve, reject) => {
    const worker = new Worker(new URL('data:text/javascript,' + encodeURIComponent(source)), { workerData: {
      moduleURL: import.meta.url, sdkURL: new URL('../dist/esm/documents.js', import.meta.url).href,
      url: `file:${join(folder, 'documents.sqlite')}`,
    } });
    worker.on('error', reject); worker.on('exit', code => code === 0 ? resolve() : reject(new Error(`worker exited ${code}`)));
  })));
  expect((await c.findOne({ _id: 'one' }))?.n).toBe(400);
}, 10000);

it('never retries an ambiguous driver error', async () => {
  let calls = 0;
  const unreliable = createDocumentStore({ async execute({ sql }) {
    if (sql.startsWith('CREATE')) return { rows: [] };
    calls++; throw new Error('connection lost after commit');
  } });
  await expect(unreliable.collection('c').insertOne({ _id: 'id' })).rejects.toThrow('outcome may be unknown');
  expect(calls).toBe(1);
});

it('opens the optional local libSQL adapter with FULL durability', async () => {
  const owned = await openLibSQLDocumentStore({ url: `file:${join(folder, 'adapter.sqlite')}` });
  try { await owned.collection('c').insertOne({ _id: 'one' }); expect(await owned.collection('c').countDocuments()).toBe(1); }
  finally { await owned.close(); }
});

it('supports insertMany, updateMany, deleteMany, bulkWrite and grouped $in queries', async () => {
  const c = store.collection<{ tag?: string | null; n?: number; flag?: boolean }>('batch');
  const ins = await c.insertMany([
    { _id: 'd1', tag: 'a', n: 1, flag: true },
    { _id: 'd2', tag: 'b', n: 2, flag: false },
    { _id: 'd3', tag: 'a', n: 3, flag: true },
    { _id: 'd4', tag: null, n: 4 },
  ]);
  expect(ins).toEqual({ insertedIds: ['d1', 'd2', 'd3', 'd4'], insertedCount: 4 });

  // Mixed-type grouped $in preserves strict type separation (string '1' != number 1, bool true != number 1)
  const matchedIn = (await c.find({ n: { $in: [1, 3, '2', true, null] } }).toArray()).map(d => d._id);
  expect(matchedIn).toEqual(['d1', 'd3']);
  const matchedTags = (await c.find({ tag: { $in: ['a', 'b', null] } }).toArray()).map(d => d._id);
  expect(matchedTags).toEqual(['d1', 'd2', 'd3', 'd4']);

  expect(await c.updateMany({ tag: 'a' }, { $inc: { n: 10 } })).toEqual({ matchedCount: 2 });
  expect((await c.findOne({ _id: 'd1' }))?.n).toBe(11);
  expect((await c.findOne({ _id: 'd3' }))?.n).toBe(13);

  expect(await c.deleteMany({ tag: 'a' })).toEqual({ deletedCount: 2 });
  expect(await c.countDocuments()).toBe(2);

  const bulk = await c.bulkWrite([
    { insertOne: { document: { _id: 'd5', tag: 'c', n: 5 } } },
    { insertOne: { document: { _id: 'd6', tag: 'c', n: 6 } } },
    { updateMany: { filter: { tag: 'c' }, update: { $set: { flag: true } } } },
    { deleteOne: { filter: { tag: 'c' } } },
  ]);
  expect(bulk).toEqual({ insertedCount: 2, insertedIds: ['d5', 'd6'], matchedCount: 2, deletedCount: 1 });
  expect(await c.findOne({ _id: 'd6' })).toEqual({ _id: 'd6', tag: 'c', n: 6, flag: true });
  expect(await c.findOne({ _id: 'd5' })).toBeNull();
});

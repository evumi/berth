// Actual OS processes, not Promise.all over one synchronous SQLite connection.
import { Database } from 'bun:sqlite';
import { mkdtemp, writeFile, rm, access } from 'node:fs/promises';
import { join } from 'node:path';
import { tmpdir } from 'node:os';
import { createDocumentStore, type DocumentClient } from '../src/documents.js';
import { openBunDocumentStore } from '../src/documents/bun.js';

const WRITERS = 4, READERS = 2, INCREMENTS = 250;
async function exists(path: string) { try { await access(path); return true; } catch { return false; } }
async function waitFor(path: string) {
  const deadline = Date.now() + 15000;
  while (!await exists(path)) { if (Date.now() > deadline) throw new Error('Process barrier timed out'); await Bun.sleep(5); }
}

if (process.argv[2] === 'child') {
  const [directory, role, identity] = process.argv.slice(3);
  const db = new Database(join(directory, 'shared.sqlite'));
  const stats = { pid: process.pid, role, identity: Number(identity), attempts: 0, successes: 0, reads: 0, failures: 0, busyErrors: 0, invalidReads: 0, elapsedMs: 0 };
  try {
    db.exec('PRAGMA busy_timeout=15000; PRAGMA journal_mode=WAL; PRAGMA synchronous=FULL;');
    const client: DocumentClient = { async execute({ sql, args }) {
      try { return { rows: db.query(sql).all(...args) as Record<string, unknown>[] }; }
      catch (error) {
        if (/SQLITE_BUSY|SQLITE_LOCKED|database is (locked|busy)/i.test(String(error))) stats.busyErrors++;
        throw error;
      }
    } };
    const collection = createDocumentStore(client).collection('concurrency');
    await collection.findOne({ _id: 'shared' });
    await writeFile(join(directory, `ready-${role}-${identity}`), 'ready');
    await waitFor(join(directory, 'start'));
    const started = performance.now();
    if (role === 'writer') {
      for (let i = 0; i < INCREMENTS; i++) {
        stats.attempts++;
        try {
          const result = await collection.updateOne({ _id: 'shared' }, {
            $inc: { counter: 1 },
            $set: { snapshot: { writer: Number(identity), sequence: i, value: `${identity}:${i}`, payload: [true, null, { n: i }] } },
          });
          if (result.matchedCount !== 1) throw new Error('counter disappeared');
          stats.successes++;
        } catch { stats.failures++; }
        if (i % 5 === 0) await Bun.sleep(1);
      }
    } else {
      let previous = 0;
      const deadline = Date.now() + 20000;
      while (!await exists(join(directory, 'stop'))) {
        if (Date.now() > deadline) throw new Error('Reader timed out');
        stats.attempts++;
        try {
          const doc = await collection.findOne({ _id: 'shared' });
          const snapshot = doc?.snapshot as { writer: number; sequence: number; value: string; payload: unknown[] };
          if (!doc || !Number.isInteger(doc.counter) || Number(doc.counter) < previous || Number(doc.counter) > WRITERS * INCREMENTS || !snapshot || snapshot.value !== `${snapshot.writer}:${snapshot.sequence}` || snapshot.payload[0] !== true || snapshot.payload[1] !== null || (snapshot.payload[2] as { n: number }).n !== snapshot.sequence) {
            stats.invalidReads++; throw new Error('Invalid or torn document');
          }
          previous = Number(doc.counter); stats.reads++;
        } catch { stats.failures++; }
        await Bun.sleep(1);
      }
    }
    stats.elapsedMs = performance.now() - started;
  } finally { db.close(); }
  console.log(JSON.stringify(stats));
  if (stats.failures || stats.invalidReads || stats.busyErrors) process.exitCode = 1;
} else {
  const directory = await mkdtemp(join(tmpdir(), 'berth-bun-multiprocess-'));
  const children: ReturnType<typeof Bun.spawn>[] = [];
  const started = new Date().toISOString();
  let report: Record<string, unknown> = {};
  try {
    const initial = await openBunDocumentStore(join(directory, 'shared.sqlite'));
    await initial.collection('concurrency').insertOne({ _id: 'shared', counter: 0, snapshot: { writer: -1, sequence: -1, value: '-1:-1', payload: [true, null, { n: -1 }] } });
    await initial.close();
    const spawn = (role: string, i: number) => {
      const child = Bun.spawn([process.execPath, import.meta.path, 'child', directory, role, String(i)], { stdout: 'pipe', stderr: 'pipe' });
      children.push(child); return child;
    };
    const writers = Array.from({ length: WRITERS }, (_, i) => spawn('writer', i));
    const readers = Array.from({ length: READERS }, (_, i) => spawn('reader', i));
    const output = new Map(children.map((child) => [child, { stdout: new Response(child.stdout).text(), stderr: new Response(child.stderr).text() }]));
    const ready = (child: ReturnType<typeof spawn>, marker: string) => Promise.race([
      waitFor(join(directory, marker)),
      child.exited.then(async (status) => { throw new Error(`Child ${child.pid} exited before ready (${status}): ${await output.get(child)!.stderr}`); }),
    ]);
    await Promise.all([...writers.map((child, i) => ready(child, `ready-writer-${i}`)), ...readers.map((child, i) => ready(child, `ready-reader-${i}`))]);
    await writeFile(join(directory, 'start'), 'start');
    const collect = async (child: ReturnType<typeof spawn>) => {
      const [status, stdout, stderr] = await Promise.all([child.exited, output.get(child)!.stdout, output.get(child)!.stderr]);
      if (!stdout.trim()) throw new Error(`Child ${child.pid} exited ${status}: ${stderr}`);
      return { ...JSON.parse(stdout), exitCode: status, stderr };
    };
    const writerResults = await Promise.all(writers.map(collect));
    await writeFile(join(directory, 'stop'), 'stop');
    const readerResults = await Promise.all(readers.map(collect));
    const reopened = await openBunDocumentStore(join(directory, 'shared.sqlite'));
    const final = await reopened.collection('concurrency').findOne({ _id: 'shared' });
    await reopened.close();
    const all = [...writerResults, ...readerResults];
    const successfulWrites = writerResults.reduce((n, r) => n + r.successes, 0);
    report = { started, finished: new Date().toISOString(), bun: Bun.version, platform: process.platform, arch: process.arch, writers: WRITERS, readers: READERS, incrementsPerWriter: INCREMENTS, durability: 'WAL/FULL', busyTimeoutMs: 15000, retries: 0, processes: all, successfulWrites, expectedWrites: WRITERS * INCREMENTS, finalCounter: final?.counter, readChecks: readerResults.reduce((n, r) => n + r.reads, 0), failures: all.reduce((n, r) => n + r.failures, 0), busyErrors: all.reduce((n, r) => n + r.busyErrors, 0), invalidReads: all.reduce((n, r) => n + r.invalidReads, 0) };
    if (process.env.BUN_CONCURRENCY_OUTPUT) await writeFile(process.env.BUN_CONCURRENCY_OUTPUT, JSON.stringify(report, null, 2) + '\n');
    console.log(JSON.stringify(report, null, 2));
    if (successfulWrites !== WRITERS * INCREMENTS || final?.counter !== successfulWrites || all.some(r => r.exitCode !== 0 || r.failures || r.busyErrors || r.invalidReads) || readerResults.some(r => r.reads === 0)) throw new Error('Bun multiprocess correctness failed; see explicit counts above');
  } finally {
    for (const child of children) { try { child.kill(); } catch {} }
    await Promise.allSettled(children.map(child => child.exited));
    await rm(directory, { recursive: true, force: true });
  }
}

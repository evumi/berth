// Bun-specific native adapter smoke test (separate from the Node Vitest suite).
import { openBunDocumentStore } from '../src/documents/bun.js';
import { mkdtemp, rm } from 'node:fs/promises';
import { join } from 'node:path';
import { tmpdir } from 'node:os';
const directory = await mkdtemp(join(tmpdir(), 'berth-bun-docs-'));
const filename = join(directory, 'test.sqlite');
try {
  let store = await openBunDocumentStore(filename);
  await store.collection('test').insertOne({ _id: 'one', n: 0 });
  await Promise.all(Array.from({ length: 20 }, () => store.collection('test').updateOne({ _id: 'one' }, { $inc: { n: 1 } })));
  await store.close(); store = await openBunDocumentStore(filename);
  if ((await store.collection('test').findOne({ _id: 'one' }))?.n !== 20) throw new Error('Bun persistence/increment mismatch');
  await store.close();
  console.log('Bun document adapter: persistence + 20 atomic increments passed');
} finally { await rm(directory, { recursive: true, force: true }); }

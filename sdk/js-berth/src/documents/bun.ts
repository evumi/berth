import { createDocumentStore, type DocumentClient, type OwnedDocumentStore, type SQLValue } from '../documents.js';
type BunDatabase = { exec(sql: string): unknown; query(sql: string): { all(...args: SQLValue[]): Record<string, unknown>[] }; close(): void };
/** Local durable SQLite. Native Bun code is loaded only from this optional entry. */
export async function openBunDocumentStore(filename: string): Promise<OwnedDocumentStore> {
  const moduleName = 'bun:sqlite';
  const { Database } = await import(moduleName) as { Database: new (path: string) => BunDatabase };
  const db = new Database(filename);
  try {
    db.exec('PRAGMA journal_mode=WAL; PRAGMA synchronous=FULL; PRAGMA busy_timeout=5000;');
    const client: DocumentClient = { async execute({ sql, args }) { return { rows: db.query(sql).all(...args) }; } };
    const store = createDocumentStore(client); await store.ready();
    return { ...store, close: () => db.close() };
  } catch (error) { db.close(); throw error; }
}

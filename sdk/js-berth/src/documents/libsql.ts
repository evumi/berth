import { createDocumentStore, type OwnedDocumentStore } from '../documents.js';
export interface LibSQLDocumentConfig { url: string; authToken?: string }
/** Install @libsql/client separately. Remote durability is a server setting. */
export async function openLibSQLDocumentStore(config: LibSQLDocumentConfig): Promise<OwnedDocumentStore> {
  const { createClient } = await import('@libsql/client');
  const client = createClient(config);
  try {
    if (config.url.startsWith('file:')) {
      await client.execute('PRAGMA journal_mode=WAL'); await client.execute('PRAGMA synchronous=FULL'); await client.execute('PRAGMA busy_timeout=5000');
    }
    const store = createDocumentStore(client); await store.ready();
    return { ...store, close: () => client.close() };
  } catch (error) { client.close(); throw error; }
}

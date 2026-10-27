import { sha256 } from './sha256.js';
import { DocumentError, entries, invalid, jsonText, MAX_DOCUMENT_BYTES, validateJSON, type JSONValue } from './documents/json.js';
import { compileFilter, compileSort, path, sortFields, typeSQL, valueSQL, type Filter, type Sort, type SQLValue, type Fragment } from './documents/query.js';
export { DocumentError, MAX_DOCUMENT_BYTES };
export type { JSONValue, Filter, Sort, SQLValue };
export type Document<T extends object = Record<string, JSONValue>> = T & { _id: string };
export type Update = { $set?: Record<string, JSONValue>; $unset?: Record<string, true | 1>; $inc?: Record<string, number> };
export interface DocumentClient {
  execute(statement: { sql: string; args: SQLValue[] }): PromiseLike<{ rows: readonly Record<string, unknown>[] }>;
}
export interface DocumentStore {
  ready(): Promise<void>;
  collection<T extends object = Record<string, JSONValue>>(name: string): DocumentCollection<T>;
}
export interface OwnedDocumentStore extends DocumentStore { close(): void | Promise<void> }
const TABLE = '"_berth_documents"';
const SCHEMA = `CREATE TABLE IF NOT EXISTS ${TABLE} (
  collection TEXT NOT NULL, id TEXT NOT NULL,
  data TEXT NOT NULL CHECK (
    json_valid(data) AND json_type(data) = 'object' AND
    json_type(data, '$._id') IS 'text' AND json_extract(data, '$._id') = id AND
    length(CAST(data AS BLOB)) <= ${MAX_DOCUMENT_BYTES}
  ), PRIMARY KEY (collection, id)
)`;
type Execute = (sql: string, args?: SQLValue[]) => Promise<readonly Record<string, unknown>[]>;

/** A collection is a query namespace, not an authorization boundary. Give each
 * project/environment its own database credential or local file. No retry occurs. */
export function createDocumentStore(client: DocumentClient): DocumentStore {
  const execute: Execute = async (sql, args = []) => {
    try { return (await client.execute({ sql, args })).rows; }
    catch { throw new DocumentError('database_error', 'Document database operation failed; a write outcome may be unknown. No retry was attempted.'); }
  };
  let initialization: Promise<void> | undefined;
  const ready = () => initialization ??= execute(SCHEMA).then(() => {});
  const run: Execute = async (sql, args = []) => { await ready(); return execute(sql, args); };
  return { ready, collection<T extends object>(name: string) {
    if (typeof name !== 'string' || !name.length || name.length > 128 || name.includes('\0')) invalid('Collection name must contain 1 to 128 characters and no NUL');
    return new DocumentCollection<T>(name, run);
  } };
}
function filterSQL(filter: Filter): Fragment { validateJSON(filter); return compileFilter(filter); }
function decode<T extends object>(row: Record<string, unknown>): Document<T> {
  try {
    if (typeof row.data !== 'string' || typeof row.id !== 'string') throw new Error();
    const doc: unknown = JSON.parse(row.data);
    validateJSON(doc);
    if (doc === null || Array.isArray(doc) || typeof doc !== 'object' || doc._id !== row.id) throw new Error();
    return doc as Document<T>;
  } catch { throw new DocumentError('invalid_data', 'Stored document is invalid'); }
}
export class DocumentCursor<T extends object> {
  constructor(private readonly collection: string, private readonly execute: Execute,
    private readonly filter: Fragment, private readonly order = 'id ASC', private readonly take = 100, private readonly offset = 0) {}
  sort(sort: Sort): DocumentCursor<T> {
    return new DocumentCursor(this.collection, this.execute, this.filter, compileSort(sort), this.take, this.offset);
  }
  limit(n: number): DocumentCursor<T> {
    if (!Number.isInteger(n) || n < 0 || n > 1000) invalid('Limit must be an integer from 0 to 1000');
    return new DocumentCursor(this.collection, this.execute, this.filter, this.order, n, this.offset);
  }
  skip(n: number): DocumentCursor<T> {
    if (!Number.isSafeInteger(n) || n < 0 || n > 1_000_000) invalid('Skip must be an integer from 0 to 1000000');
    return new DocumentCursor(this.collection, this.execute, this.filter, this.order, this.take, n);
  }
  async toArray(): Promise<Document<T>[]> {
    const rows = await this.execute(`SELECT id, data FROM ${TABLE} WHERE collection = ? AND (${this.filter.sql}) ORDER BY ${this.order} LIMIT ? OFFSET ?`, [this.collection, ...this.filter.args, this.take, this.offset]);
    return rows.map(row => decode<T>(row));
  }
}
export class DocumentCollection<T extends object> {
  constructor(private readonly name: string, private readonly execute: Execute) {}
  async insertOne(document: Omit<T, '_id'> & { _id?: string }): Promise<{ insertedId: string }> {
    const input = entries(document, 'document');
    validateJSON(document);
    const supplied = input.find(([key]) => key === '_id');
    const id = supplied ? supplied[1] : globalThis.crypto.randomUUID();
    if (typeof id !== 'string' || !id.length || id.length > 256 || id.includes('\0')) invalid('_id must contain 1 to 256 characters and no NUL');
    const data = Object.fromEntries(input); data._id = id;
    await this.execute(`INSERT INTO ${TABLE} (collection, id, data) VALUES (?, ?, ?)`, [this.name, id, jsonText(data)]);
    return { insertedId: id };
  }
  find(filter: Filter = {}): DocumentCursor<T> { return new DocumentCursor<T>(this.name, this.execute, filterSQL(filter)); }
  async findOne(filter: Filter = {}): Promise<Document<T> | null> { return (await this.find(filter).limit(1).toArray())[0] ?? null; }
  async countDocuments(filter: Filter = {}): Promise<number> {
    const f = filterSQL(filter);
    const rows = await this.execute(`SELECT count(*) AS count FROM ${TABLE} WHERE collection = ? AND (${f.sql})`, [this.name, ...f.args]);
    const n = Number(rows[0]?.count);
    if (!Number.isSafeInteger(n) || n < 0) throw new DocumentError('invalid_data', 'Document count exceeds the supported range');
    return n;
  }
  async deleteOne(filter: Filter): Promise<{ deletedCount: number }> {
    const f = filterSQL(filter);
    const rows = await this.execute(`DELETE FROM ${TABLE} WHERE collection = ? AND id = (SELECT id FROM ${TABLE} WHERE collection = ? AND (${f.sql}) ORDER BY id LIMIT 1) RETURNING id`, [this.name, this.name, ...f.args]);
    return { deletedCount: rows.length };
  }
  async updateOne(filter: Filter, update: Update): Promise<{ matchedCount: number }> {
    const f = filterSQL(filter), u = compileUpdate(update);
    const rows = await this.execute(`UPDATE ${TABLE} SET data = ${u.sql} WHERE collection = ? AND id = (SELECT id FROM ${TABLE} WHERE collection = ? AND (${f.sql}) ORDER BY id LIMIT 1) RETURNING id`, [...u.args, this.name, this.name, ...f.args]);
    return { matchedCount: rows.length };
  }
  /** Indexes cover all collections, with collection as the leading key.
   * Identical specs share one index. Queries still bind the collection. */
  async createIndex(spec: Sort): Promise<string> {
    const fields = sortFields(spec);
    if (!fields.some(([field]) => field === '_id')) fields.push(['_id', 1]);
    const digest = Array.from(sha256(new TextEncoder().encode(JSON.stringify(fields))), b => b.toString(16).padStart(2, '0')).join('').slice(0, 32);
    const name = `_berth_docs_idx_${digest}`;
    const expressions = fields.map(([field, order]) => `${valueSQL(field)} ${order === 1 ? 'ASC' : 'DESC'}`);
    await this.execute(`CREATE INDEX IF NOT EXISTS "${name}" ON ${TABLE} (collection, ${expressions.join(', ')})`);
    return name;
  }
}
function compileUpdate(update: Update): Fragment {
  validateJSON(update);
  const paths: string[] = [], guards: string[] = [], guardArgs: SQLValue[] = [], args: SQLValue[] = [];
  let expression = 'data';
  for (const [operator, value] of entries(update, 'update')) {
    if (!['$set', '$unset', '$inc'].includes(operator)) invalid('Unsupported update operator');
    for (const [field, operand] of entries(value, 'update fields')) {
      const jsonPath = path(field);
      if (field === '_id' || field.startsWith('_id.')) invalid('_id is immutable');
      if (paths.some(p => p === field || p.startsWith(field + '.') || field.startsWith(p + '.'))) invalid('Update paths must not overlap');
      paths.push(field);
      if (paths.length > 32) invalid('Update exceeds 32 fields');
      const segments = field.split('.');
      for (let i = 1; i < segments.length; i++) {
        const parent = typeSQL(segments.slice(0, i).join('.'));
        guards.push(`(${parent} IS NULL OR ${parent} = 'object')`);
      }
      if (operator === '$set') {
        expression = `json_set(${expression}, '${jsonPath}', json(?))`; args.push(jsonText(operand));
      } else if (operator === '$unset') {
        if (operand !== true && operand !== 1) invalid('$unset values must be true or 1');
        expression = `json_remove(${expression}, '${jsonPath}')`;
      } else {
        if (typeof operand !== 'number' || !Number.isFinite(operand)) invalid('$inc requires a finite number');
        const type = typeSQL(field), current = valueSQL(field);
        guards.push(`(${type} IS NULL OR ${type} IN ('integer', 'real'))`);
        guards.push(`(coalesce(${current}, 0) + ? BETWEEN ? AND ?)`);
        guardArgs.push(operand, -Number.MAX_VALUE, Number.MAX_VALUE);
        expression = `json_set(${expression}, '${jsonPath}', coalesce(${current}, 0) + ?)`; args.push(operand);
      }
    }
  }
  if (!paths.length) invalid('Update must change at least one field');
  // A bad selected target aborts this one statement, including all other fields.
  return { sql: guards.length ? `CASE WHEN ${guards.join(' AND ')} THEN ${expression} ELSE json('invalid document update') END` : expression, args: [...guardArgs, ...args] };
}

import { sha256 } from './sha256.js';
import { DocumentError, entries, invalid, jsonText, MAX_DOCUMENT_BYTES, serializeValidatedJSON, validateJSON, type JSONValue } from './documents/json.js';
import { compileFilter, compileSort, path, sortFields, typeSQL, valueSQL, type Filter, type Sort, type SQLValue, type Fragment } from './documents/query.js';
export { DocumentError, MAX_DOCUMENT_BYTES };
export type { JSONValue, Filter, Sort, SQLValue };
export type Document<T extends object = Record<string, JSONValue>> = T & { _id: string };
export type Update = { $set?: Record<string, JSONValue>; $unset?: Record<string, true | 1>; $inc?: Record<string, number> };
export type BulkWriteOperation<T extends object = Record<string, JSONValue>> =
  | { insertOne: { document: Omit<T, '_id'> & { _id?: string } } }
  | { updateOne: { filter: Filter; update: Update } }
  | { updateMany: { filter: Filter; update: Update } }
  | { deleteOne: { filter: Filter } }
  | { deleteMany: { filter: Filter } };
export interface BulkWriteResult {
  insertedCount: number;
  insertedIds: string[];
  matchedCount: number;
  deletedCount: number;
}
export interface DocumentClient {
  execute(statement: { sql: string; args: SQLValue[] }): PromiseLike<{ rows: readonly Record<string, unknown>[] }>;
}
export interface DocumentStore {
  ready(): Promise<void>;
  collection<T extends object = Record<string, JSONValue>>(name: string): DocumentCollection<T>;
}
export interface OwnedDocumentStore extends DocumentStore { close(): void | Promise<void> }
const TABLE = '"_berth_documents"';
const INSERT_BATCH_SIZE = 200; // 200 * 3 = 600 params, well below SQLite's 999 bind limit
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
    // JSON.parse guarantees plain JSON data with no getters, cycles, or non-finite numbers;
    // verify object shape and _id invariant without a redundant recursive Reflect.ownKeys walk.
    if (doc === null || Array.isArray(doc) || typeof doc !== 'object' || (doc as Record<string, unknown>)._id !== row.id) throw new Error();
    return doc as Document<T>;
  } catch { throw new DocumentError('invalid_data', 'Stored document is invalid'); }
}
function prepareInsert<T extends object>(document: Omit<T, '_id'> & { _id?: string }): { id: string; text: string } {
  const input = entries(document, 'document');
  validateJSON(document);
  const supplied = input.find(([key]) => key === '_id');
  const id = supplied ? supplied[1] : globalThis.crypto.randomUUID();
  if (typeof id !== 'string' || !id.length || id.length > 256 || id.includes('\0')) invalid('_id must contain 1 to 256 characters and no NUL');
  const data = Object.fromEntries(input);
  data._id = id;
  return { id, text: serializeValidatedJSON(data) };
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
    const { id, text } = prepareInsert(document);
    await this.execute(`INSERT INTO ${TABLE} (collection, id, data) VALUES (?, ?, ?)`, [this.name, id, text]);
    return { insertedId: id };
  }
  /**
   * Inserts up to 1000 documents in statements of 200. Each statement is atomic, the call is not:
   * when a later one fails (a duplicate _id, a lost connection), the earlier documents stay. Up to
   * 200 documents are therefore inserted all or nothing.
   */
  async insertMany(documents: readonly (Omit<T, '_id'> & { _id?: string })[]): Promise<{ insertedIds: string[]; insertedCount: number }> {
    if (!Array.isArray(documents)) invalid('documents must be an array');
    if (documents.length === 0) return { insertedIds: [], insertedCount: 0 };
    if (documents.length > 1000) invalid('insertMany is limited to 1000 documents');
    const prepared = documents.map(doc => prepareInsert(doc));
    await this.insertPreparedBatch(prepared);
    const insertedIds = prepared.map(p => p.id);
    return { insertedIds, insertedCount: insertedIds.length };
  }
  private async insertPreparedBatch(prepared: { id: string; text: string }[]): Promise<void> {
    for (let off = 0; off < prepared.length; off += INSERT_BATCH_SIZE) {
      const slice = prepared.slice(off, off + INSERT_BATCH_SIZE);
      const placeholders = slice.map(() => '(?, ?, ?)').join(', ');
      const args: SQLValue[] = [];
      for (const item of slice) args.push(this.name, item.id, item.text);
      await this.execute(`INSERT INTO ${TABLE} (collection, id, data) VALUES ${placeholders}`, args);
    }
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
  async deleteMany(filter: Filter): Promise<{ deletedCount: number }> {
    const f = filterSQL(filter);
    const rows = await this.execute(`DELETE FROM ${TABLE} WHERE collection = ? AND (${f.sql}) RETURNING id`, [this.name, ...f.args]);
    return { deletedCount: rows.length };
  }
  async updateOne(filter: Filter, update: Update): Promise<{ matchedCount: number }> {
    const f = filterSQL(filter), u = compileUpdate(update);
    const rows = await this.execute(`UPDATE ${TABLE} SET data = ${u.sql} WHERE collection = ? AND id = (SELECT id FROM ${TABLE} WHERE collection = ? AND (${f.sql}) ORDER BY id LIMIT 1) RETURNING id`, [...u.args, this.name, this.name, ...f.args]);
    return { matchedCount: rows.length };
  }
  async updateMany(filter: Filter, update: Update): Promise<{ matchedCount: number }> {
    const f = filterSQL(filter), u = compileUpdate(update);
    const rows = await this.execute(`UPDATE ${TABLE} SET data = ${u.sql} WHERE collection = ? AND (${f.sql}) RETURNING id`, [...u.args, this.name, ...f.args]);
    return { matchedCount: rows.length };
  }
  /**
   * Runs up to 1000 operations in order, consecutive inserts in statements of 200. All operations
   * are validated before the first one runs, but there is no surrounding transaction: when one
   * fails, those before it stay applied and the later ones do not run.
   */
  async bulkWrite(operations: readonly BulkWriteOperation<T>[]): Promise<BulkWriteResult> {
    if (!Array.isArray(operations)) invalid('operations must be an array');
    if (operations.length > 1000) invalid('bulkWrite is limited to 1000 operations');
    type CompiledOp =
      | { kind: 'insert'; item: { id: string; text: string } }
      | { kind: 'updateOne'; f: Fragment; u: Fragment }
      | { kind: 'updateMany'; f: Fragment; u: Fragment }
      | { kind: 'deleteOne'; f: Fragment }
      | { kind: 'deleteMany'; f: Fragment };
    // Validate and compile all operations before running any SQL statement.
    const compiled: CompiledOp[] = [];
    for (const op of operations) {
      const opEntries = entries(op, 'bulkWrite operation');
      if (opEntries.length !== 1) invalid('Each bulkWrite operation must have exactly one operator key');
      const [kind, spec] = opEntries[0]!;
      if (kind === 'insertOne') {
        const specEntries = entries(spec, 'insertOne');
        const docEntry = specEntries.find(([k]) => k === 'document');
        if (!docEntry || specEntries.length !== 1) invalid('insertOne requires { document }');
        compiled.push({ kind: 'insert', item: prepareInsert(docEntry[1] as Omit<T, '_id'> & { _id?: string }) });
      } else if (kind === 'updateOne' || kind === 'updateMany') {
        const s = Object.fromEntries(entries(spec, kind));
        if (!('filter' in s) || !('update' in s)) invalid(`${kind} requires { filter, update }`);
        compiled.push({ kind, f: filterSQL(s.filter as Filter), u: compileUpdate(s.update as Update) });
      } else if (kind === 'deleteOne' || kind === 'deleteMany') {
        const s = Object.fromEntries(entries(spec, kind));
        if (!('filter' in s)) invalid(`${kind} requires { filter }`);
        compiled.push({ kind, f: filterSQL(s.filter as Filter) });
      } else {
        invalid(`Unsupported bulkWrite operation ${kind}`);
      }
    }

    const insertedIds: string[] = [];
    let matchedCount = 0;
    let deletedCount = 0;
    let i = 0;
    while (i < compiled.length) {
      const cur = compiled[i]!;
      if (cur.kind === 'insert') {
        const batch: { id: string; text: string }[] = [];
        while (i < compiled.length && compiled[i]!.kind === 'insert') {
          batch.push((compiled[i] as { kind: 'insert'; item: { id: string; text: string } }).item);
          i++;
        }
        await this.insertPreparedBatch(batch);
        for (const item of batch) insertedIds.push(item.id);
        continue;
      }
      if (cur.kind === 'updateOne') {
        const rows = await this.execute(`UPDATE ${TABLE} SET data = ${cur.u.sql} WHERE collection = ? AND id = (SELECT id FROM ${TABLE} WHERE collection = ? AND (${cur.f.sql}) ORDER BY id LIMIT 1) RETURNING id`, [...cur.u.args, this.name, this.name, ...cur.f.args]);
        matchedCount += rows.length;
      } else if (cur.kind === 'updateMany') {
        const rows = await this.execute(`UPDATE ${TABLE} SET data = ${cur.u.sql} WHERE collection = ? AND (${cur.f.sql}) RETURNING id`, [...cur.u.args, this.name, ...cur.f.args]);
        matchedCount += rows.length;
      } else if (cur.kind === 'deleteOne') {
        const rows = await this.execute(`DELETE FROM ${TABLE} WHERE collection = ? AND id = (SELECT id FROM ${TABLE} WHERE collection = ? AND (${cur.f.sql}) ORDER BY id LIMIT 1) RETURNING id`, [this.name, this.name, ...cur.f.args]);
        deletedCount += rows.length;
      } else {
        const rows = await this.execute(`DELETE FROM ${TABLE} WHERE collection = ? AND (${cur.f.sql}) RETURNING id`, [this.name, ...cur.f.args]);
        deletedCount += rows.length;
      }
      i++;
    }
    return { insertedCount: insertedIds.length, insertedIds, matchedCount, deletedCount };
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

import { decodeBody, type ContentType } from './body.js';
import { checkSignature } from './signature.js';
import { env as readEnv } from './util.js';

export type Env = Record<string, string | undefined>;

/** One message of a pushed batch, like a Workers Queue Message. */
export interface Message<T = unknown> {
  readonly id: string;
  /** Send time. */
  readonly timestamp: Date;
  /** JSON value (json), string (text) or Uint8Array (bytes). */
  readonly body: T;
  readonly contentType: ContentType;
  /** Starts at 1. */
  readonly attempts: number;
  /** Acknowledge this message even if the batch is retried. */
  ack(): void;
  /** Retry this message (after delaySeconds, else with the backoff). */
  retry(opts?: { delaySeconds?: number }): void;
}

/** A pushed batch, like a Workers MessageBatch. Messages not acked or retried are acknowledged when the handler returns. */
export interface MessageBatch<T = unknown> {
  readonly queue: string;
  readonly messages: readonly Message<T>[];
  ackAll(): void;
  retryAll(opts?: { delaySeconds?: number }): void;
}

export interface AlarmInfo<T = unknown> {
  key: string;
  /** Unix milliseconds. */
  scheduledTime: number;
  data: T;
  retryCount: number;
  isRetry: boolean;
}

/** A Cron HTTP target call, like a Workers ScheduledController. */
export interface ScheduledController {
  cron: string;
  /** Unix milliseconds. */
  scheduledTime: number;
  name: string;
  /** Accepted for Workers compatibility; does nothing. */
  noRetry(): void;
}

export interface ExecutionContext {
  /** The response waits for these (failures are ignored). */
  waitUntil(p: Promise<unknown>): void;
}

export interface Handlers {
  // any: lets handlers annotate their own body type.
  queue?(batch: MessageBatch<any>, env: Env, ctx: ExecutionContext): unknown | Promise<unknown>;
  alarm?(alarm: AlarmInfo<any>, env: Env, ctx: ExecutionContext): unknown | Promise<unknown>;
  scheduled?(controller: ScheduledController, env: Env, ctx: ExecutionContext): unknown | Promise<unknown>;
  /** Default: env BERTH_SIGNING_SECRET, read at each request. */
  secret?: string;
  /** Default 300. */
  toleranceSeconds?: number;
}

export type FetchHandler = (request: Request) => Promise<Response>;

function snapshotEnv(): Env {
  const g = globalThis as { process?: { env?: Env } };
  return { ...(g.process?.env ?? {}) };
}

const json = (status: number, v: unknown) => new Response(JSON.stringify(v), { status, headers: { 'content-type': 'application/json' } });
const text = (status: number, s: string) => new Response(s, { status, headers: { 'content-type': 'text/plain; charset=utf-8' } });

interface Settle {
  acks: string[];
  retries: { id: string; delaySeconds?: number }[];
  ackAll?: true;
  retryAll?: { delaySeconds?: number };
  failed?: true;
}

function makeBatch(raw: { queue?: unknown; messages?: unknown }): { batch: MessageBatch; settle: Settle } {
  const settle: Settle = { acks: [], retries: [] };
  const decided = new Set<string>();
  const delay = (o?: { delaySeconds?: number }) => (o?.delaySeconds === undefined ? {} : { delaySeconds: o.delaySeconds });
  const list = Array.isArray(raw.messages) ? (raw.messages as Record<string, unknown>[]) : [];
  const messages = list.map((m): Message => {
    const id = String(m.id);
    const contentType = ((m.contentType as string) || 'json') as ContentType;
    return {
      id,
      timestamp: new Date(Number(m.timestamp)),
      body: decodeBody(m.body, contentType),
      contentType,
      attempts: Number(m.attempts ?? 1),
      // The first call on a message wins, as in Workers.
      ack() {
        if (decided.has(id)) return;
        decided.add(id);
        settle.acks.push(id);
      },
      retry(o) {
        if (decided.has(id)) return;
        decided.add(id);
        settle.retries.push({ id, ...delay(o) });
      },
    };
  });
  const batch: MessageBatch = {
    queue: String(raw.queue ?? ''),
    messages,
    ackAll() {
      settle.ackAll = true;
      delete settle.retryAll;
    },
    retryAll(o) {
      settle.retryAll = delay(o);
      delete settle.ackAll;
    },
  };
  return { batch, settle };
}

/** Maximum webhook delivery body buffered before signature verification (64 MiB, matching Go SDK). */
export const MAX_DELIVERY_BODY = 64 * 1024 * 1024;

class BodyTooLargeError extends Error {
  constructor() {
    super('request body exceeds maximum size');
  }
}

async function readRequestBody(request: Request, maxBytes = MAX_DELIVERY_BODY): Promise<Uint8Array<ArrayBuffer>> {
  const cl = request.headers.get('content-length');
  if (cl !== null) {
    const n = Number(cl);
    if (Number.isFinite(n) && n > maxBytes) throw new BodyTooLargeError();
  }
  if (!request.body) {
    const raw = new Uint8Array(await request.arrayBuffer());
    if (raw.byteLength > maxBytes) throw new BodyTooLargeError();
    return raw;
  }
  const reader = request.body.getReader();
  const chunks: Uint8Array[] = [];
  let total = 0;
  try {
    while (true) {
      const { done, value } = await reader.read();
      if (done) break;
      total += value.byteLength;
      if (total > maxBytes) {
        await reader.cancel().catch(() => {});
        throw new BodyTooLargeError();
      }
      chunks.push(value);
    }
  } finally {
    reader.releaseLock();
  }
  const out = new Uint8Array(total);
  let off = 0;
  for (const c of chunks) {
    out.set(c, off);
    off += c.byteLength;
  }
  return out;
}

/**
 * A Fetch API handler for everything the platform pushes: queue batches, alarms and Cron HTTP
 * targets, told apart by Berth-Source. It verifies Berth-Signature (401 when it fails), calls the
 * matching handler and answers the platform: 200 with the batch settlement, 204 for an alarm or
 * cron call, 500 when the handler throws (the platform retries), 404 when there is no handler. A
 * queue handler that throws after acknowledging messages answers 200: only the others are retried,
 * and the error goes to the console.
 */
export function createHandler(handlers: Handlers): FetchHandler {
  return async (request) => {
    const secret = handlers.secret ?? readEnv('BERTH_SIGNING_SECRET') ?? '';
    if (!secret) return text(401, 'BERTH_SIGNING_SECRET is not set');
    let raw: Uint8Array<ArrayBuffer>;
    try {
      raw = await readRequestBody(request);
    } catch (e) {
      if (e instanceof BodyTooLargeError) return text(413, 'request body too large');
      throw e;
    }
    const bad = checkSignature(secret, request.headers.get('Berth-Signature'), raw, { toleranceSeconds: handlers.toleranceSeconds });
    if (bad) return text(401, `invalid signature: ${bad}`);

    let payload: Record<string, unknown>;
    try {
      payload = JSON.parse(new TextDecoder().decode(raw)) ?? {};
    } catch {
      return text(400, 'body is not JSON');
    }
    const env = snapshotEnv();
    const pending: Promise<unknown>[] = [];
    const ctx: ExecutionContext = { waitUntil: (p) => void pending.push(Promise.resolve(p).catch(() => {})) };
    const source = request.headers.get('Berth-Source');

    try {
      switch (source) {
        case 'queue': {
          if (!handlers.queue) return text(404, 'no queue handler');
          const { batch, settle } = makeBatch(payload);
          try {
            await handlers.queue(batch, env, ctx);
          } catch (e) {
            // What was acknowledged stays so, as in Workers: a 500 would bring the whole batch back.
            if (!settle.ackAll && settle.acks.length === 0) throw e;
            if (!settle.ackAll) settle.retryAll ??= {};
            settle.failed = true;
            // The answer is a 200, so nothing else reports the error.
            console.error('berth: queue handler failed after acknowledging messages', e);
          }
          await Promise.all(pending);
          return json(200, settle);
        }
        case 'alarm': {
          if (!handlers.alarm) return text(404, 'no alarm handler');
          await handlers.alarm(
            {
              key: String(payload.key ?? ''),
              scheduledTime: Number(payload.scheduledTime),
              data: payload.data,
              retryCount: Number(payload.retryCount ?? 0),
              isRetry: Boolean(payload.isRetry),
            },
            env,
            ctx,
          );
          break;
        }
        case 'cron': {
          if (!handlers.scheduled) return text(404, 'no scheduled handler');
          await handlers.scheduled(
            { cron: String(payload.cron ?? ''), scheduledTime: Number(payload.scheduledTime), name: String(payload.name ?? ''), noRetry() {} },
            env,
            ctx,
          );
          break;
        }
        default:
          return text(404, `unknown Berth-Source ${JSON.stringify(source)}`);
      }
      await Promise.all(pending);
      return new Response(null, { status: 204 });
    } catch (e) {
      await Promise.all(pending);
      return text(500, `handler failed: ${(e as Error)?.message ?? e}`);
    }
  };
}

/** The parts of node:http's IncomingMessage (or an Express request) toNodeHandler uses. */
export interface NodeRequest extends AsyncIterable<unknown> {
  method?: string;
  url?: string;
  headers: Record<string, string | string[] | undefined>;
  /** Set by body parsers. A Buffer or string is used as the raw body; anything else is ignored. */
  body?: unknown;
  readableEnded?: boolean;
}

/** The parts of node:http's ServerResponse used. */
export interface NodeResponse {
  statusCode: number;
  setHeader(name: string, value: string): unknown;
  end(chunk?: Uint8Array | string): unknown;
}

async function readNodeBody(req: NodeRequest, maxBytes = MAX_DELIVERY_BODY): Promise<Uint8Array<ArrayBuffer>> {
  if (req.body instanceof Uint8Array) {
    if (req.body.byteLength > maxBytes) throw new BodyTooLargeError();
    return new Uint8Array(req.body); // Buffer, e.g. express.raw()
  }
  if (typeof req.body === 'string') {
    const encoded = new TextEncoder().encode(req.body);
    if (encoded.byteLength > maxBytes) throw new BodyTooLargeError();
    return encoded;
  }
  if (req.readableEnded) {
    throw new Error('the request body was already read by a parser; mount this handler before express.json() or use express.raw()');
  }
  const chunks: Uint8Array[] = [];
  let len = 0;
  for await (const c of req) {
    const chunk = typeof c === 'string' ? new TextEncoder().encode(c) : (c as Uint8Array);
    len += chunk.length;
    if (len > maxBytes) throw new BodyTooLargeError();
    chunks.push(chunk);
  }
  const out = new Uint8Array(len);
  let off = 0;
  for (const c of chunks) {
    out.set(c, off);
    off += c.length;
  }
  return out;
}

/** Adapts a Fetch handler to node:http / Express: `app.post('/berth', toNodeHandler(handler))`. */
export function toNodeHandler(handler: FetchHandler): (req: NodeRequest, res: NodeResponse) => Promise<void> {
  return async (req, res) => {
    let response: Response;
    try {
      const body = await readNodeBody(req);
      const headers = new Headers();
      for (const [k, v] of Object.entries(req.headers)) {
        if (v === undefined) continue;
        headers.set(k, Array.isArray(v) ? v.join(', ') : v);
      }
      const host = headers.get('host') ?? 'localhost';
      const method = req.method ?? 'POST';
      response = await handler(
        new Request(new URL(req.url ?? '/', `http://${host}`), { method, headers, body: method === 'GET' || method === 'HEAD' ? undefined : body }),
      );
    } catch (e) {
      response = e instanceof BodyTooLargeError ? text(413, 'request body too large') : text(400, (e as Error)?.message ?? String(e));
    }
    res.statusCode = response.status;
    response.headers.forEach((v, k) => void res.setHeader(k, v));
    res.end(new Uint8Array(await response.arrayBuffer()));
  };
}

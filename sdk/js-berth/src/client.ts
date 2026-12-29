import { BerthError, responseError } from './errors.js';
import { decodeBody, encodeBody, type ContentType } from './body.js';
import { env } from './util.js';

export type { ContentType } from './body.js';

/** What one message carries. */
export interface MessageOptions {
  /** json (default; any JSON value), text (a string) or bytes (Uint8Array/ArrayBuffer). Bytes bodies pick bytes themselves. */
  contentType?: ContentType;
  /** Delay before the first delivery, 0–604800. */
  delaySeconds?: number;
  /** The same dedupId on the same queue within 24 h in the same region stores nothing and returns the first id. */
  dedupId?: string;
}

/** Where a send goes, for a project whose KV store is regional (one Valkey per region). */
export interface RegionOptions {
  /**
   * Store the message in this region's cell instead of the region this instance runs in. Only the
   * regions of the project's KV store are accepted ("invalid_region" otherwise). Its consumers
   * are the ones running in that region.
   */
  region?: string;
  /**
   * When the instance's own region cannot take the message (its Valkey does not answer), store it
   * in the next region instead. Off by default: the message leaves its region. Ignored when
   * region is given. A message may then be delivered twice; consumers must be idempotent.
   */
  spill?: boolean;
}

export interface SendOptions extends MessageOptions, RegionOptions {}

export interface SendResult {
  id: string;
  /** The dedupId was seen within 24 h in this region: id is the first message's and nothing was stored. */
  deduplicated: boolean;
  /** The region the message was stored in (regional projects only). */
  region?: string;
  /** Set when spill stored the message in region because this instance's own region could not. */
  spilledFrom?: string;
}

export interface BatchMessage extends MessageOptions {
  body: unknown;
}

export interface BatchOptions extends RegionOptions {
  /** For messages without their own delaySeconds. */
  delaySeconds?: number;
}

export interface PullOptions {
  /** Take messages from this region's cell instead of the instance's own (regional projects only). Ack as usual: the leaseId remembers the region. */
  region?: string;
  /** 1–100, default 10. */
  batchSize?: number;
  /** A message not acknowledged within this is handed out again with a new leaseId. 1000–43200000, default 30000. */
  visibilityTimeoutMs?: number;
}

export interface PulledMessage<T = unknown> {
  id: string;
  /** Pass it to ack(). */
  leaseId: string;
  /** JSON value (json), string (text) or Uint8Array (bytes). */
  body: T;
  contentType: ContentType;
  /** Starts at 1. */
  attempts: number;
  /** Send time, Unix milliseconds. */
  timestamp: number;
}

export interface AckRequest {
  acks?: string[];
  /** Without delaySeconds the queue's backoff applies. */
  retries?: { leaseId: string; delaySeconds?: number }[];
}

export interface AckResult {
  acked: number;
  retried: number;
  /** Out of attempts: moved to the dead-letter list. */
  dead: number;
}

/** A queue producer (and pull consumer), like a Workers Queue binding. */
export interface Queue {
  readonly name: string;
  send(body: unknown, opts?: SendOptions): Promise<SendResult>;
  /** Up to 100 messages to one region; validation is all or nothing. opts.delaySeconds applies to messages without their own. */
  sendBatch(messages: BatchMessage[], opts?: BatchOptions): Promise<{ ids: string[]; items: SendResult[] }>;
  /** Pull queues only. Maybe empty. */
  pull<T = unknown>(opts?: PullOptions): Promise<{ messages: PulledMessage<T>[] }>;
  ack(req: AckRequest): Promise<AckResult>;
}

/** A named alarm of the environment, like a Durable Object's storage alarm. */
export interface Alarm {
  readonly key: string;
  /** Sets (or moves) the alarm. scheduledTime: a Date or Unix milliseconds; a past time fires at once. */
  setAlarm(scheduledTime: number | Date, opts?: { data?: unknown }): Promise<void>;
  /** The scheduled time in Unix milliseconds, or null when none is pending. */
  getAlarm(): Promise<number | null>;
  /** The pending alarm with its data, or null. */
  get<T = unknown>(): Promise<{ key: string; scheduledTime: number; data: T } | null>;
  /** Cancels the alarm; fine when there is none. */
  deleteAlarm(): Promise<void>;
}

export type FetchLike = (url: string, init: { method: string; headers: Record<string, string>; body?: string | Uint8Array; signal: AbortSignal }) => Promise<Response>;

export interface ClientOptions {
  /** Base URL without /v1. Default: env BERTH_CONFIG_URL, read at each request. */
  url?: string;
  /** Bearer token. Default: env BERTH_CONFIG_TOKEN, read at each request. */
  token?: string;
  /** Per request. Default 10000. */
  timeoutMs?: number;
  /** Max retries for idempotent GET/PUT/DELETE on 429/502/503/504. Default 3. */
  maxRetries?: number;
  /** Base retry delay in ms. Default 150. */
  retryBaseMs?: number;
  /** Custom fetch. Default: globalThis.fetch. */
  fetch?: FetchLike;
}

export interface Client {
  queue(name: string): Queue;
  alarm(key: string): Alarm;
}

function wireMessage(body: unknown, o: MessageOptions): Record<string, unknown> {
  const out: Record<string, unknown> = encodeBody(body, o.contentType);
  if (o.delaySeconds !== undefined) out.delay_seconds = o.delaySeconds;
  if (o.dedupId !== undefined) out.dedup_id = o.dedupId;
  return out;
}

function wireRegion(out: Record<string, unknown>, o: RegionOptions): Record<string, unknown> {
  if (o.region !== undefined && o.region !== '') out.region = o.region;
  if (o.spill) out.spill = true;
  return out;
}

/** Scheduled time from the wire: Unix ms, or an RFC 3339 string. */
function toMs(v: unknown): number {
  if (typeof v === 'number') return v;
  const t = typeof v === 'string' ? Date.parse(v) : Number.NaN;
  if (Number.isNaN(t)) throw new BerthError('invalid_response', 'scheduled_time is neither Unix ms nor RFC 3339');
  return t;
}

const seg = (s: string) => encodeURIComponent(s);

/** A send answer from the wire: region and spilledFrom only when the project is regional. */
function sendResult(r: Record<string, unknown>): SendResult {
  const out: SendResult = { id: String(r.id), deduplicated: r.deduplicated === true };
  if (typeof r.region === 'string' && r.region !== '') out.region = r.region;
  if (typeof r.spilled_from === 'string' && r.spilled_from !== '') out.spilledFrom = r.spilled_from;
  return out;
}

const IDEMPOTENT_METHODS = new Set(['GET', 'PUT', 'DELETE']);
const RETRYABLE_STATUSES = new Set([429, 502, 503, 504]);

function computeRetryDelayMs(attempt: number, baseMs: number, retryAfter: string | null): number {
  if (retryAfter) {
    const secs = Number(retryAfter.trim());
    if (Number.isFinite(secs) && secs > 0) return Math.min(secs * 1000, 5000);
  }
  const delay = Math.min(baseMs * (1 << Math.min(attempt, 4)), 5000);
  return Math.max(1, Math.round(delay * (0.5 + Math.random() * 0.5)));
}

// Not unref'd: the caller awaits this wait, and with nothing else pending Node would exit
// in the middle of the request.
function sleepMs(ms: number): Promise<void> {
  return new Promise((resolve) => void setTimeout(resolve, ms));
}

function normalizeConfigBase(url: string): string {
  return url.replace(/\/+$/, '').replace(/\/v1$/, '') + '/v1';
}

/** A client for queues and alarms. URL and token default to the environment, read lazily. */
export function createClient(opts: ClientOptions = {}): Client {
  const timeoutMs = opts.timeoutMs ?? 10_000;
  const maxRetries = Math.max(0, opts.maxRetries ?? 3);
  const retryBaseMs = Math.max(1, opts.retryBaseMs ?? 150);
  const fixedBase = opts.url ? normalizeConfigBase(opts.url) : undefined;
  let cachedRawUrl: string | undefined;
  let cachedNormBase: string | undefined;

  async function request<T>(method: string, path: string, body?: unknown): Promise<T> {
    let base = fixedBase;
    if (!base) {
      const url = env('BERTH_CONFIG_URL');
      if (!url) throw new BerthError('missing_env', 'BERTH_CONFIG_URL and BERTH_CONFIG_TOKEN are not set');
      if (url !== cachedRawUrl) {
        cachedRawUrl = url;
        cachedNormBase = normalizeConfigBase(url);
      }
      base = cachedNormBase!;
    }
    const token = opts.token ?? env('BERTH_CONFIG_TOKEN');
    if (!token) throw new BerthError('missing_env', 'BERTH_CONFIG_URL and BERTH_CONFIG_TOKEN are not set');
    const f: FetchLike | undefined = opts.fetch ?? (globalThis.fetch as FetchLike | undefined);
    if (!f) throw new BerthError('network', 'no fetch available: pass one in createClient({ fetch })');
    const headers: Record<string, string> = { authorization: `Bearer ${token}`, accept: 'application/json' };
    const encodedBody = body === undefined ? undefined : JSON.stringify(body);
    if (encodedBody !== undefined) headers['content-type'] = 'application/json';

    const canRetry = IDEMPOTENT_METHODS.has(method);
    const maxAttempts = 1 + (canRetry ? maxRetries : 0);
    let maybeDone = false; // an earlier attempt may have gone through, only its answer was lost

    for (let attempt = 0; attempt < maxAttempts; attempt++) {
      const ctrl = new AbortController();
      let timedOut = false;
      const timer = setTimeout(() => ((timedOut = true), ctrl.abort()), timeoutMs);
      (timer as { unref?: () => void }).unref?.();
      let status: number;
      let text: string;
      let retryAfter: string | null;
      try {
        const res = await f(base + path, { method, headers, body: encodedBody, signal: ctrl.signal });
        status = res.status;
        retryAfter = res.headers.get('retry-after');
        text = await res.text();
      } catch (e) {
        if (timedOut) throw new BerthError('timeout', `request timed out after ${timeoutMs} ms`);
        throw new BerthError('network', `request failed: ${(e as Error)?.message ?? e}`, { cause: e });
      } finally {
        clearTimeout(timer);
      }
      if (method === 'DELETE' && maybeDone && status === 404) return undefined as T;
      if (status < 200 || status > 299) {
        if (canRetry && RETRYABLE_STATUSES.has(status) && attempt + 1 < maxAttempts) {
          maybeDone ||= status !== 429;
          await sleepMs(computeRetryDelayMs(attempt, retryBaseMs, retryAfter));
          continue;
        }
        throw responseError(status, text, retryAfter);
      }
      if (status === 204 || text === '') return undefined as T;
      try {
        return JSON.parse(text) as T;
      } catch (e) {
        throw new BerthError('invalid_response', 'response is not JSON', { status, cause: e });
      }
    }
    throw new BerthError('network', 'request failed');
  }

  function queue(name: string): Queue {
    const p = `/queues/${seg(name)}/messages`;
    return {
      name,
      async send(body, o = {}) {
        const r = await request<Record<string, unknown>>('POST', p, wireRegion(wireMessage(body, o), o));
        return sendResult(r);
      },
      async sendBatch(messages, o = {}) {
        const req: Record<string, unknown> = {
          messages: messages.map((m) => {
            if (m === null || typeof m !== 'object' || !('body' in m)) throw new BerthError('bad_request', 'a batch message is { body, contentType?, delaySeconds?, dedupId? }');
            return wireMessage(m.body, m);
          }),
        };
        if (o.delaySeconds !== undefined) req.delay_seconds = o.delaySeconds;
        wireRegion(req, o);
        const r = await request<{ items?: Record<string, unknown>[] }>('POST', `${p}/batch`, req);
        const items = (r?.items ?? []).map(sendResult);
        return { ids: items.map((i) => i.id), items };
      },
      async pull<T>(o: PullOptions = {}) {
        const req: Record<string, unknown> = {};
        if (o.batchSize !== undefined) req.batch_size = o.batchSize;
        if (o.visibilityTimeoutMs !== undefined) req.visibility_timeout_ms = o.visibilityTimeoutMs;
        if (o.region !== undefined && o.region !== '') req.region = o.region;
        const r = await request<{ messages?: Record<string, unknown>[] }>('POST', `${p}/pull`, req);
        return {
          messages: (r?.messages ?? []).map((m): PulledMessage<T> => {
            const contentType = ((m.content_type as string) || 'json') as ContentType;
            return {
              id: String(m.id),
              leaseId: String(m.lease_id),
              body: decodeBody(m.body, contentType) as T,
              contentType,
              attempts: Number(m.attempts ?? 0),
              timestamp: Number(m.timestamp_ms ?? 0),
            };
          }),
        };
      },
      async ack(req) {
        const body = {
          acks: (req.acks ?? []).map((lease_id) => ({ lease_id })),
          retries: (req.retries ?? []).map((r) => (r.delaySeconds === undefined ? { lease_id: r.leaseId } : { lease_id: r.leaseId, delay_seconds: r.delaySeconds })),
        };
        return request<AckResult>('POST', `${p}/ack`, body);
      },
    };
  }

  function alarm(key: string): Alarm {
    const p = `/alarms/${seg(key)}`;
    const get = async <T>() => {
      try {
        const a = await request<{ key: string; scheduled_time: unknown; data?: T }>('GET', p);
        return { key: a.key, scheduledTime: toMs(a.scheduled_time), data: a.data as T };
      } catch (e) {
        if (e instanceof BerthError && e.status === 404 && e.code === 'not_found') return null;
        throw e;
      }
    };
    return {
      key,
      async setAlarm(scheduledTime, o = {}) {
        const ms = scheduledTime instanceof Date ? scheduledTime.getTime() : scheduledTime;
        if (typeof ms !== 'number' || !Number.isFinite(ms)) throw new BerthError('bad_request', 'scheduledTime must be a Date or Unix milliseconds');
        const body: Record<string, unknown> = { scheduled_time: Math.round(ms) };
        if (o.data !== undefined) body.data = o.data;
        await request('PUT', p, body);
      },
      async getAlarm() {
        return (await get())?.scheduledTime ?? null;
      },
      get,
      async deleteAlarm() {
        await request('DELETE', p);
      },
    };
  }

  return { queue, alarm };
}

const defaultClient = /*#__PURE__*/ createClient();

/** A queue of this environment, using BERTH_CONFIG_URL / BERTH_CONFIG_TOKEN (read at each request). */
export const queue = (name: string): Queue => defaultClient.queue(name);

/** A named alarm of this environment, using BERTH_CONFIG_URL / BERTH_CONFIG_TOKEN (read at each request). */
export const alarm = (key: string): Alarm => defaultClient.alarm(key);

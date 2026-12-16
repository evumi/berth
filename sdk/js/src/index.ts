import { BerthConfigError, responseError } from './errors.js';
import { type FetchLike, type HttpResponse, isNode, unref, viaFetch, viaNodeHttp } from './transport.js';

export { BerthConfigError, type ErrorCode } from './errors.js';
export {
  bucket10000,
  createFlagsClient,
  evaluateAllFlags,
  evaluateFlag,
  flags,
  type EvalContext,
  type Flag,
  type FlagCondition,
  type FlagReason,
  type FlagResult,
  type FlagRule,
  type FlagsClient,
  type FlagsClientOptions,
  type FlagsDocument,
  type FlagStatus,
  type RuleOperator,
} from './flags.js';

export type ConfigDocument = Record<string, unknown>;

export interface ClientOptions {
  /** Base URL without /v1. Default: env BERTH_CONFIG_URL. */
  url?: string;
  /** Bearer token (bcfg_...). Default: env BERTH_CONFIG_TOKEN. */
  token?: string;
  /** Local JSON file path or object, used when env vars are absent or the server is unreachable at startup. */
  fallback?: string | ConfigDocument;
  /** Timeout for a normal request; a long poll gets waitSeconds on top. Default 5000. */
  timeoutMs?: number;
  /** Long-poll wait sent as ?wait= (1..60). Default 55. */
  waitSeconds?: number;
  /** Keep the cache fresh with a background long poll. Default true. */
  poll?: boolean;
  /** Retry delays for the poll loop. baseMs is also the minimum gap between polls. Default 1000 / 30000. */
  backoff?: { baseMs?: number; maxMs?: number };
  /** Called with background errors (poll failures, fallback use, subscriber throws). Nothing is logged by default. */
  onError?: (err: BerthConfigError) => void;
  /** Custom fetch. When set it is used for every request, including long polls. */
  fetch?: FetchLike;
}

export interface ConfigClient {
  /** Value of one top-level key, or undefined when absent. */
  get<T = unknown>(key: string): Promise<T | undefined>;
  /** Whole document, or only the given keys. */
  getAll<T extends ConfigDocument = ConfigDocument>(keys?: string[]): Promise<T>;
  has(key: string): Promise<boolean>;
  /** ETag digest without quotes; "" when served from fallback. */
  digest(): Promise<string>;
  /** Berth-Config-Version; 0 when there is no document yet or served from fallback. */
  version(): Promise<number>;
  /** Called with the new document after each change. Returns an unsubscribe function. */
  subscribe(cb: (doc: ConfigDocument) => void): () => void;
  /** Stops the poll loop and aborts the in-flight request. */
  close(): void;
}

function env(name: string): string | undefined {
  const g = globalThis as { process?: { env?: Record<string, string | undefined> }; Deno?: { env: { get(n: string): string | undefined } } };
  try {
    return g.process?.env?.[name] ?? g.Deno?.env.get(name) ?? undefined;
  } catch {
    return undefined; // Deno without --allow-env
  }
}

const clone = <T>(v: T): T => (v === undefined ? v : structuredClone(v));

const isObject = (v: unknown): v is ConfigDocument => typeof v === 'object' && v !== null && !Array.isArray(v);

async function readFallback(fb: string | ConfigDocument): Promise<ConfigDocument> {
  if (typeof fb !== 'string') return clone(fb);
  const fsName = 'node:fs/promises';
  const fs: typeof import('node:fs/promises') = await import(/* webpackIgnore: true */ fsName);
  let doc: unknown;
  try {
    doc = JSON.parse(await fs.readFile(fb, 'utf8'));
  } catch (e) {
    throw new BerthConfigError('fallback', `cannot read fallback file ${fb}: ${(e as Error).message}`, { cause: e });
  }
  if (!isObject(doc)) throw new BerthConfigError('fallback', `fallback file ${fb} must contain a JSON object`);
  return doc;
}

/** Errors that mean "server unreachable", where falling back is right. Auth and request errors are not. */
const transient = (e: unknown) =>
  e instanceof BerthConfigError && ['network', 'timeout', 'unavailable', 'rate_limited', 'invalid_response'].includes(e.code);

class Client implements ConfigClient {
  private readonly endpoint?: string;
  private readonly token?: string;
  private readonly timeoutMs: number;
  private readonly wait: number;
  private readonly baseMs: number;
  private readonly maxMs: number;
  private doc?: ConfigDocument;
  private etag = '';
  private ver = 0;
  private ready?: Promise<void>;
  private polling = false;
  private closed = false;
  private readonly abort = new AbortController();
  private wake?: () => void;
  private readonly subs = new Set<(doc: ConfigDocument) => void>();

  constructor(private readonly opts: ClientOptions = {}) {
    const url = opts.url ?? env('BERTH_CONFIG_URL');
    this.token = opts.token ?? env('BERTH_CONFIG_TOKEN');
    if (url) this.endpoint = url.replace(/\/+$/, '').replace(/\/v1$/, '') + '/v1/config';
    this.timeoutMs = opts.timeoutMs ?? 5000;
    this.wait = Math.min(60, Math.max(1, Math.round(opts.waitSeconds ?? 55)));
    this.baseMs = opts.backoff?.baseMs ?? 1000;
    this.maxMs = opts.backoff?.maxMs ?? 30_000;
  }

  async get<T = unknown>(key: string): Promise<T | undefined> {
    return clone((await this.load())[key]) as T | undefined;
  }

  async getAll<T extends ConfigDocument = ConfigDocument>(keys?: string[]): Promise<T> {
    const doc = await this.load();
    if (!keys) return clone(doc) as T;
    const out: ConfigDocument = {};
    for (const k of keys) if (Object.hasOwn(doc, k)) out[k] = clone(doc[k]);
    return out as T;
  }

  async has(key: string): Promise<boolean> {
    return Object.hasOwn(await this.load(), key);
  }

  async digest(): Promise<string> {
    await this.load();
    return this.etag.replace(/^W\//, '').replace(/^"|"$/g, '');
  }

  async version(): Promise<number> {
    await this.load();
    return this.ver;
  }

  subscribe(cb: (doc: ConfigDocument) => void): () => void {
    this.subs.add(cb);
    this.load().catch((e) => this.report(e));
    return () => void this.subs.delete(cb);
  }

  close(): void {
    this.closed = true;
    this.subs.clear();
    this.abort.abort();
    this.wake?.();
  }

  /** First call fetches the document once; concurrent callers share it; a failed load is retried next call. */
  private async load(): Promise<ConfigDocument> {
    if (!this.doc) {
      if (this.closed) throw new BerthConfigError('closed', 'client closed');
      this.ready ??= this.init().catch((e) => {
        this.ready = undefined;
        throw e;
      });
      await this.ready;
    }
    return this.doc!;
  }

  private async init(): Promise<void> {
    const { fallback } = this.opts;
    if (!this.endpoint || !this.token) {
      if (fallback === undefined) {
        throw new BerthConfigError('missing_env', 'BERTH_CONFIG_URL and BERTH_CONFIG_TOKEN are not set and no fallback was given');
      }
      this.doc = await readFallback(fallback);
      return;
    }
    try {
      const res = await this.request(false);
      if (res.status !== 200) throw responseError(res.status, res.body, res.header('retry-after'));
      this.apply(res);
    } catch (e) {
      if (fallback === undefined || !transient(e)) throw e;
      this.doc = await readFallback(fallback);
      this.report(e);
    }
    if (this.opts.poll !== false) void this.pollLoop();
  }

  private request(longPoll: boolean): Promise<HttpResponse> {
    const headers: Record<string, string> = { authorization: `Bearer ${this.token}`, accept: 'application/json' };
    let url = this.endpoint!;
    let timeout = this.timeoutMs;
    if (longPoll) {
      url += `?wait=${this.wait}`;
      timeout += this.wait * 1000;
      if (this.etag) headers['if-none-match'] = this.etag;
    }
    if (this.opts.fetch) return viaFetch(this.opts.fetch, url, headers, timeout, this.abort.signal);
    if (longPoll && isNode) return viaNodeHttp(url, headers, timeout, this.abort.signal);
    return viaFetch((u, i) => fetch(u, i), url, headers, timeout, this.abort.signal);
  }

  /** Applies a 200 response. Returns true when the document changed. */
  private apply(res: HttpResponse): boolean {
    let doc: unknown;
    try {
      doc = JSON.parse(res.body);
    } catch {
      throw new BerthConfigError('invalid_response', 'config response is not JSON', { status: res.status });
    }
    if (!isObject(doc)) throw new BerthConfigError('invalid_response', 'config document is not a JSON object', { status: res.status });
    const etag = res.header('etag') ?? '';
    if (this.doc && etag && etag === this.etag) return false;
    this.doc = doc;
    this.etag = etag;
    this.ver = Number.parseInt(res.header('berth-config-version') ?? '0', 10) || 0;
    return true;
  }

  /** The single background loop. `polling` guarantees at most one per client. */
  private async pollLoop(): Promise<void> {
    if (this.polling) return;
    this.polling = true;
    let failures = 0;
    try {
      while (!this.closed) {
        const started = Date.now();
        let delay: number;
        try {
          const res = await this.request(true);
          if (res.status === 200) {
            if (this.apply(res)) this.notify();
          } else if (res.status !== 304) {
            throw responseError(res.status, res.body, res.header('retry-after'));
          }
          failures = 0;
          delay = this.baseMs - (Date.now() - started); // never poll faster than baseMs
        } catch (e) {
          if (this.closed) break;
          this.report(e);
          failures++;
          const backoff = Math.min(this.maxMs, this.baseMs * 2 ** (failures - 1)) * (0.5 + Math.random() / 2);
          const ra = e instanceof BerthConfigError ? e.retryAfterMs : undefined;
          delay = ra === undefined ? backoff : Math.min(ra, 300_000);
        }
        if (delay > 0 && !this.closed) await this.sleep(delay);
      }
    } finally {
      this.polling = false;
    }
  }

  private sleep(ms: number): Promise<void> {
    return new Promise((resolve) => {
      const done = () => {
        clearTimeout(t);
        this.wake = undefined;
        resolve();
      };
      const t = setTimeout(done, ms);
      unref(t);
      this.wake = done;
    });
  }

  private notify(): void {
    for (const cb of [...this.subs]) {
      try {
        cb(clone(this.doc!));
      } catch (e) {
        this.report(e);
      }
    }
  }

  private report(e: unknown): void {
    if (!this.opts.onError) return;
    const err = e instanceof BerthConfigError ? e : new BerthConfigError('subscriber', String((e as Error)?.message ?? e), { cause: e });
    try {
      this.opts.onError(err);
    } catch {
      // An onError that throws must not break the loop.
    }
  }
}

export function createClient(opts?: ClientOptions): ConfigClient {
  return new Client(opts);
}

let shared: ConfigClient | undefined;
const def = () => (shared ??= createClient());

/** Client built from BERTH_CONFIG_URL / BERTH_CONFIG_TOKEN on first use. */
export const config: ConfigClient = {
  get: <T>(key: string) => def().get<T>(key),
  getAll: <T extends ConfigDocument>(keys?: string[]) => def().getAll<T>(keys),
  has: (key) => def().has(key),
  digest: () => def().digest(),
  version: () => def().version(),
  subscribe: (cb) => def().subscribe(cb),
  close: () => {
    shared?.close();
    shared = undefined;
  },
};

import { BerthConfigError, responseError } from './errors.js';
import { type FetchLike, type HttpResponse, isNode, unref, viaFetch, viaNodeHttp } from './transport.js';

export type FlagStatus = 'off' | 'running' | 'completed';
export type FlagReason = 'off' | 'completed' | 'override' | 'internal' | 'rule' | 'rollout' | 'default' | 'not_found';
export type RuleOperator = 'eq' | 'neq' | 'in' | 'not_in' | 'contains' | 'prefix' | 'suffix';

export interface FlagCondition {
  attribute: string;
  op: RuleOperator;
  values: string[];
}

export interface FlagRule {
  id: string;
  description?: string;
  conditions: FlagCondition[];
  variant?: string;
  percentage?: number;
}

export interface Flag {
  key: string;
  name?: string;
  description?: string;
  status: FlagStatus;
  percentage: number;
  variants?: Record<string, number>;
  payloads?: Record<string, unknown>;
  salt: string;
  overrides?: Record<string, string>;
  internal_variant?: string;
  rules?: FlagRule[];
  holdout_required?: boolean;
  client_exposed?: boolean;
}

export interface FlagsDocument {
  flags: Flag[];
}

export interface EvalContext {
  subject?: string;
  subjects?: string[];
  internal?: boolean;
  attributes?: Record<string, string>;
}

export interface FlagResult<T = unknown> {
  key: string;
  enabled: boolean;
  variant: string;
  value: T;
  reason: FlagReason;
  rule_id?: string;
}

export interface FlagsClientOptions {
  url?: string;
  token?: string;
  fallback?: FlagsDocument;
  timeoutMs?: number;
  waitSeconds?: number;
  poll?: boolean;
  backoff?: { baseMs?: number; maxMs?: number };
  onError?: (err: BerthConfigError) => void;
  fetch?: FetchLike;
}

export interface FlagsClient {
  evaluate<T = unknown>(key: string, ctx?: EvalContext): Promise<FlagResult<T>>;
  evaluateAll(ctx?: EvalContext, keys?: string[]): Promise<Record<string, FlagResult>>;
  isEnabled(key: string, ctx?: EvalContext): Promise<boolean>;
  getVariant(key: string, ctx?: EvalContext): Promise<string>;
  getValue<T = unknown>(key: string, ctx: EvalContext | undefined, defaultValue: T): Promise<T>;
  digest(): Promise<string>;
  version(): Promise<number>;
  subscribe(cb: (doc: FlagsDocument) => void): () => void;
  close(): void;
}

// Compact pure-JS SHA-256 (FIPS 180-4) so flag bucketing is synchronous and zero-dependency
// across Node, Bun, Deno, Edge Workers, and browsers.
const K = new Uint32Array([
  0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
  0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
  0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
  0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
  0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
  0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
  0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
  0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2,
]);

const textEncoder = new TextEncoder();

function sha256Bytes(input: string): Uint8Array {
  const bytes = textEncoder.encode(input);
  const len = bytes.length;
  const bitLenHi = Math.floor((len * 8) / 0x100000000);
  const bitLenLo = (len * 8) >>> 0;
  const paddedLen = (((len + 9 + 63) >> 6) << 6);
  const msg = new Uint8Array(paddedLen);
  msg.set(bytes);
  msg[len] = 0x80;
  const view = new DataView(msg.buffer);
  view.setUint32(paddedLen - 8, bitLenHi, false);
  view.setUint32(paddedLen - 4, bitLenLo, false);

  let h0 = 0x6a09e667, h1 = 0xbb67ae85, h2 = 0x3c6ef372, h3 = 0xa54ff53a;
  let h4 = 0x510e527f, h5 = 0x9b05688c, h6 = 0x1f83d9ab, h7 = 0x5be0cd19;
  const w = new Uint32Array(64);

  for (let off = 0; off < paddedLen; off += 64) {
    for (let i = 0; i < 16; i++) w[i] = view.getUint32(off + i * 4, false);
    for (let i = 16; i < 64; i++) {
      const s0 = ((w[i - 15]! >>> 7) | (w[i - 15]! << 25)) ^ ((w[i - 15]! >>> 18) | (w[i - 15]! << 14)) ^ (w[i - 15]! >>> 3);
      const s1 = ((w[i - 2]! >>> 17) | (w[i - 2]! << 15)) ^ ((w[i - 2]! >>> 19) | (w[i - 2]! << 13)) ^ (w[i - 2]! >>> 10);
      w[i] = (w[i - 16]! + s0 + w[i - 7]! + s1) >>> 0;
    }
    let a = h0, b = h1, c = h2, d = h3, e = h4, f = h5, g = h6, h = h7;
    for (let i = 0; i < 64; i++) {
      const S1 = ((e >>> 6) | (e << 26)) ^ ((e >>> 11) | (e << 21)) ^ ((e >>> 25) | (e << 7));
      const ch = (e & f) ^ (~e & g);
      const t1 = (h + S1 + ch + K[i]! + w[i]!) >>> 0;
      const S0 = ((a >>> 2) | (a << 30)) ^ ((a >>> 13) | (a << 19)) ^ ((a >>> 22) | (a << 10));
      const maj = (a & b) ^ (a & c) ^ (b & c);
      const t2 = (S0 + maj) >>> 0;
      h = g; g = f; f = e; e = (d + t1) >>> 0; d = c; c = b; b = a; a = (t1 + t2) >>> 0;
    }
    h0 = (h0 + a) >>> 0; h1 = (h1 + b) >>> 0; h2 = (h2 + c) >>> 0; h3 = (h3 + d) >>> 0;
    h4 = (h4 + e) >>> 0; h5 = (h5 + f) >>> 0; h6 = (h6 + g) >>> 0; h7 = (h7 + h) >>> 0;
  }

  const out = new Uint8Array(32);
  const outView = new DataView(out.buffer);
  outView.setUint32(0, h0, false); outView.setUint32(4, h1, false);
  outView.setUint32(8, h2, false); outView.setUint32(12, h3, false);
  outView.setUint32(16, h4, false); outView.setUint32(20, h5, false);
  outView.setUint32(24, h6, false); outView.setUint32(28, h7, false);
  return out;
}

/** Deterministic SHA-256 big-endian mod 10000 matching Berth Go and platform-api Python. */
export function bucket10000(input: string): number {
  const sum = sha256Bytes(input);
  let rem = 0;
  for (let i = 0; i < sum.length; i++) {
    rem = (rem * 256 + sum[i]!) % 10000;
  }
  return rem;
}

function roundPercentage(p: number): number {
  return Math.round(p * 100) / 100;
}

function winnerVariant(f: Flag): string {
  const entries = f.variants ? Object.entries(f.variants) : [];
  if (entries.length === 0) return 'treatment';
  entries.sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0));
  let best = entries[0]![0];
  let bestW = entries[0]![1];
  for (let i = 1; i < entries.length; i++) {
    if (entries[i]![1] > bestW) {
      best = entries[i]![0];
      bestW = entries[i]![1];
    }
  }
  return best;
}

function pickArm(salt: string, key: string, subject: string, variants?: Record<string, number>): string {
  const entries = variants ? Object.entries(variants) : [];
  if (entries.length === 0) return 'treatment';
  let total = 0;
  for (const [, w] of entries) {
    if (w > 0) total += w;
  }
  if (total <= 0) return 'treatment';
  entries.sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0));
  const armVal = bucket10000(`${salt}:${key}:${subject}:arm`);
  let cumulative = 0;
  for (let i = 0; i < entries.length - 1; i++) {
    cumulative += entries[i]![1];
    if (armVal < Math.floor((cumulative * 10000) / total)) {
      return entries[i]![0];
    }
  }
  return entries[entries.length - 1]![0];
}

function resolveValue(f: Flag, variant: string, enabled: boolean): unknown {
  if (f.payloads && Object.prototype.hasOwnProperty.call(f.payloads, variant)) {
    return structuredClone(f.payloads[variant]);
  }
  if (!f.variants || Object.keys(f.variants).length === 0) return enabled;
  return variant;
}

function makeResult(f: Flag, variant: string, reason: FlagReason, ruleId?: string): FlagResult {
  const enabled = variant !== 'control' && variant !== '';
  const res: FlagResult = {
    key: f.key,
    enabled,
    variant,
    value: resolveValue(f, variant, enabled),
    reason,
  };
  if (ruleId) res.rule_id = ruleId;
  return res;
}

function matchRule(r: FlagRule, attrs?: Record<string, string>): boolean {
  if (!r.conditions || r.conditions.length === 0) return false;
  for (const c of r.conditions) {
    const exists = attrs !== undefined && Object.prototype.hasOwnProperty.call(attrs, c.attribute);
    const val = exists ? attrs![c.attribute]! : '';
    switch (c.op) {
      case 'eq':
        if (!exists || c.values.length === 0 || val !== c.values[0]) return false;
        break;
      case 'neq':
        if (exists && c.values.length > 0 && val === c.values[0]) return false;
        break;
      case 'in':
        if (!exists || !c.values.includes(val)) return false;
        break;
      case 'not_in':
        if (exists && c.values.includes(val)) return false;
        break;
      case 'contains':
        if (!exists || !c.values.some((sub) => val.includes(sub))) return false;
        break;
      case 'prefix':
        if (!exists || !c.values.some((p) => val.startsWith(p))) return false;
        break;
      case 'suffix':
        if (!exists || !c.values.some((s) => val.endsWith(s))) return false;
        break;
      default:
        return false;
    }
  }
  return true;
}

/** Locally and deterministically evaluates one Flag for ctx. */
export function evaluateFlag<T = unknown>(flag: Flag, ctx: EvalContext = {}): FlagResult<T> {
  if (!flag.status || flag.status === 'off') return makeResult(flag, 'control', 'off') as FlagResult<T>;
  if (flag.status === 'completed') return makeResult(flag, winnerVariant(flag), 'completed') as FlagResult<T>;

  const subject = ctx.subject ?? '';
  if (flag.overrides) {
    if (subject && Object.prototype.hasOwnProperty.call(flag.overrides, subject)) {
      return makeResult(flag, flag.overrides[subject]!, 'override') as FlagResult<T>;
    }
    for (const sub of ctx.subjects ?? []) {
      if (sub && Object.prototype.hasOwnProperty.call(flag.overrides, sub)) {
        return makeResult(flag, flag.overrides[sub]!, 'override') as FlagResult<T>;
      }
    }
  }

  if (ctx.internal && flag.internal_variant) {
    return makeResult(flag, flag.internal_variant, 'internal') as FlagResult<T>;
  }

  for (const r of flag.rules ?? []) {
    if (!matchRule(r, ctx.attributes)) continue;
    if (typeof r.percentage === 'number') {
      const pct = Number.isFinite(r.percentage) ? r.percentage : 0;
      const threshold = Math.round(roundPercentage(pct) * 100);
      if (threshold <= 0) return makeResult(flag, 'control', 'rule', r.id) as FlagResult<T>;
      if (threshold < 10000) {
        if (!subject) return makeResult(flag, 'control', 'default', r.id) as FlagResult<T>;
        const b = bucket10000(`${flag.salt}:${flag.key}:rule:${r.id}:${subject}`);
        if (b >= threshold) return makeResult(flag, 'control', 'rule', r.id) as FlagResult<T>;
      }
    }
    if (r.variant) return makeResult(flag, r.variant, 'rule', r.id) as FlagResult<T>;
    if (!flag.variants || Object.keys(flag.variants).length === 0) {
      return makeResult(flag, 'treatment', 'rule', r.id) as FlagResult<T>;
    }
    if (!subject) return makeResult(flag, 'control', 'default', r.id) as FlagResult<T>;
    return makeResult(flag, pickArm(flag.salt, flag.key, subject, flag.variants), 'rule', r.id) as FlagResult<T>;
  }

  const rawPct = flag.percentage ?? 0;
  const pct = Number.isFinite(rawPct) ? rawPct : 0;
  const threshold = Math.round(roundPercentage(pct) * 100);
  if (threshold <= 0) return makeResult(flag, 'control', 'rollout') as FlagResult<T>;
  const hasVariants = Boolean(flag.variants && Object.keys(flag.variants).length > 0);
  if (threshold >= 10000 && !hasVariants) return makeResult(flag, 'treatment', 'rollout') as FlagResult<T>;
  if (!subject) return makeResult(flag, 'control', 'default') as FlagResult<T>;
  if (threshold < 10000) {
    const b = bucket10000(`${flag.salt}:${flag.key}:${subject}`);
    if (b >= threshold) return makeResult(flag, 'control', 'rollout') as FlagResult<T>;
  }
  return makeResult(flag, pickArm(flag.salt, flag.key, subject, flag.variants), 'rollout') as FlagResult<T>;
}

/** Locally evaluates all flags in doc (or only the requested keys). */
export function evaluateAllFlags(doc: FlagsDocument, ctx: EvalContext = {}, keys?: string[]): Record<string, FlagResult> {
  const out: Record<string, FlagResult> = {};
  if (!keys || keys.length === 0) {
    for (const f of doc.flags ?? []) out[f.key] = evaluateFlag(f, ctx);
    return out;
  }
  const byKey = new Map<string, Flag>();
  for (const f of doc.flags ?? []) byKey.set(f.key, f);
  for (const raw of keys) {
    const k = raw.trim();
    if (!k) continue;
    const f = byKey.get(k);
    out[k] = f
      ? evaluateFlag(f, ctx)
      : { key: k, enabled: false, variant: 'control', value: false, reason: 'not_found' };
  }
  return out;
}

function readEnv(name: string): string | undefined {
  const g = globalThis as { process?: { env?: Record<string, string | undefined> }; Deno?: { env: { get(n: string): string | undefined } } };
  try {
    return g.process?.env?.[name] ?? g.Deno?.env.get(name) ?? undefined;
  } catch {
    return undefined;
  }
}

const transientErr = (e: unknown) =>
  e instanceof BerthConfigError && ['network', 'timeout', 'unavailable', 'rate_limited', 'invalid_response'].includes(e.code);

class FlagsClientImpl implements FlagsClient {
  private readonly endpoint?: string;
  private readonly token?: string;
  private readonly timeoutMs: number;
  private readonly wait: number;
  private readonly baseMs: number;
  private readonly maxMs: number;
  private doc?: FlagsDocument;
  private rawBody = '';
  private etag = '';
  private ver = 0;
  private ready?: Promise<void>;
  private polling = false;
  private closed = false;
  private readonly abort = new AbortController();
  private wake?: () => void;
  private readonly subs = new Set<(doc: FlagsDocument) => void>();

  constructor(private readonly opts: FlagsClientOptions) {
    const url = opts.url ?? readEnv('BERTH_CONFIG_URL');
    this.token = opts.token ?? readEnv('BERTH_CONFIG_TOKEN');
    if (url && this.token) {
      const trimmed = url.replace(/\/+$/, '');
      this.endpoint = trimmed.endsWith('/v1') ? `${trimmed}/flags` : `${trimmed}/v1/flags`;
    }
    this.timeoutMs = opts.timeoutMs ?? 5_000;
    this.wait = Math.max(1, Math.min(60, Math.floor(opts.waitSeconds ?? 55)));
    this.baseMs = opts.backoff?.baseMs ?? 1_000;
    this.maxMs = opts.backoff?.maxMs ?? 30_000;
  }

  private report(err: BerthConfigError) {
    try {
      this.opts.onError?.(err);
    } catch {
      // ignore user handler errors
    }
  }

  private async req(url: string, headers: Record<string, string>, timeoutMs: number, longPoll: boolean): Promise<HttpResponse> {
    if (this.opts.fetch || !isNode || !longPoll) {
      return viaFetch(this.opts.fetch ?? ((u, i) => fetch(u, i)), url, headers, timeoutMs, this.abort.signal);
    }
    return viaNodeHttp(url, headers, timeoutMs, this.abort.signal);
  }

  private async fetchOnce(longPoll: boolean): Promise<boolean> {
    const url = longPoll ? `${this.endpoint}?wait=${this.wait}` : this.endpoint!;
    const headers: Record<string, string> = { authorization: `Bearer ${this.token}`, accept: 'application/json' };
    if (longPoll && this.etag) headers['if-none-match'] = this.etag;
    const timeout = longPoll ? this.wait * 1000 + this.timeoutMs : this.timeoutMs;
    const res = await this.req(url, headers, timeout, longPoll);
    if (res.status === 304) return false;
    if (res.status !== 200) throw responseError(res.status, res.body, res.header('retry-after'));
    let parsed: unknown;
    try {
      parsed = JSON.parse(res.body);
    } catch (e) {
      throw new BerthConfigError('invalid_response', 'server returned malformed JSON', { status: 200, cause: e });
    }
    if (!parsed || typeof parsed !== 'object' || !Array.isArray((parsed as FlagsDocument).flags)) {
      throw new BerthConfigError('invalid_response', 'flags response must contain a flags array', { status: 200 });
    }
    const nextEtag = res.header('etag') ?? '';
    const changed = this.doc === undefined || (nextEtag !== '' ? nextEtag !== this.etag : res.body !== this.rawBody);
    this.doc = parsed as FlagsDocument;
    this.rawBody = res.body;
    this.etag = nextEtag;
    const v = Number(res.header('berth-flags-version'));
    this.ver = Number.isFinite(v) ? v : 0;
    return changed;
  }

  private async ensure(): Promise<FlagsDocument> {
    if (this.closed) throw new BerthConfigError('closed', 'berth flags: client is closed');
    if (this.doc !== undefined) return this.doc;
    if (!this.ready) {
      this.ready = this.load().catch((e) => {
        this.ready = undefined;
        throw e;
      });
    }
    await this.ready;
    if (this.closed) throw new BerthConfigError('closed', 'berth flags: client is closed');
    return this.doc!;
  }

  private async load(): Promise<void> {
    if (!this.endpoint || !this.token) {
      if (this.opts.fallback !== undefined) {
        this.doc = structuredClone(this.opts.fallback);
        return;
      }
      throw new BerthConfigError('missing_env', 'BERTH_CONFIG_URL and BERTH_CONFIG_TOKEN are not set and no fallback was given');
    }
    try {
      await this.fetchOnce(false);
    } catch (e) {
      if (this.opts.fallback !== undefined && transientErr(e)) {
        this.doc = structuredClone(this.opts.fallback);
        this.report(e as BerthConfigError);
      } else {
        throw e;
      }
    }
    if (this.opts.poll !== false && !this.polling && !this.closed) {
      this.polling = true;
      void this.pollLoop();
    }
  }

  private sleep(ms: number): Promise<void> {
    return new Promise((resolve) => {
      if (this.closed) return resolve();
      const finish = () => {
        this.wake = undefined;
        resolve();
      };
      const t = setTimeout(finish, ms);
      unref(t);
      this.wake = () => {
        clearTimeout(t);
        finish();
      };
    });
  }

  private async pollLoop(): Promise<void> {
    let delay = this.baseMs;
    while (!this.closed) {
      try {
        const changed = await this.fetchOnce(true);
        delay = this.baseMs;
        if (changed && this.doc) {
          for (const cb of [...this.subs]) {
            try {
              cb(structuredClone(this.doc));
            } catch (e) {
              this.report(new BerthConfigError('subscriber', (e as Error)?.message ?? String(e), { cause: e }));
            }
          }
        }
        await this.sleep(this.baseMs);
      } catch (e) {
        if (this.closed) return;
        const err = e instanceof BerthConfigError ? e : new BerthConfigError('network', String(e), { cause: e });
        this.report(err);
        const waitMs =
          err.retryAfterMs !== undefined ? Math.min(err.retryAfterMs, 300_000) : Math.round(delay * (0.5 + Math.random()));
        delay = Math.min(this.maxMs, delay * 2);
        await this.sleep(waitMs);
      }
    }
  }

  async evaluate<T = unknown>(key: string, ctx?: EvalContext): Promise<FlagResult<T>> {
    const doc = await this.ensure();
    const f = doc.flags.find((item) => item.key === key);
    if (!f) return { key, enabled: false, variant: 'control', value: false as T, reason: 'not_found' };
    return evaluateFlag<T>(f, ctx);
  }

  async evaluateAll(ctx?: EvalContext, keys?: string[]): Promise<Record<string, FlagResult>> {
    return evaluateAllFlags(await this.ensure(), ctx, keys);
  }

  async isEnabled(key: string, ctx?: EvalContext): Promise<boolean> {
    return (await this.evaluate(key, ctx)).enabled;
  }

  async getVariant(key: string, ctx?: EvalContext): Promise<string> {
    return (await this.evaluate(key, ctx)).variant;
  }

  async getValue<T = unknown>(key: string, ctx: EvalContext | undefined, defaultValue: T): Promise<T> {
    const res = await this.evaluate<T>(key, ctx);
    if (res.reason === 'not_found') return defaultValue;
    return res.value;
  }

  async digest(): Promise<string> {
    await this.ensure();
    return this.etag.replace(/^W\//, '').replace(/^"|"$/g, '');
  }

  async version(): Promise<number> {
    await this.ensure();
    return this.ver;
  }

  subscribe(cb: (doc: FlagsDocument) => void): () => void {
    this.subs.add(cb);
    if (!this.ready && !this.closed) void this.ensure().catch((e) => this.report(e as BerthConfigError));
    return () => {
      this.subs.delete(cb);
    };
  }

  close(): void {
    this.closed = true;
    this.abort.abort();
    this.wake?.();
    this.subs.clear();
  }
}

export function createFlagsClient(options: FlagsClientOptions = {}): FlagsClient {
  return new FlagsClientImpl(options);
}

let sharedFlags: FlagsClient | undefined;
const defFlags = () => (sharedFlags ??= createFlagsClient());

export const flags: FlagsClient = {
  evaluate: <T = unknown>(k: string, ctx?: EvalContext) => defFlags().evaluate<T>(k, ctx),
  evaluateAll: (ctx?: EvalContext, keys?: string[]) => defFlags().evaluateAll(ctx, keys),
  isEnabled: (k: string, ctx?: EvalContext) => defFlags().isEnabled(k, ctx),
  getVariant: (k: string, ctx?: EvalContext) => defFlags().getVariant(k, ctx),
  getValue: <T = unknown>(k: string, ctx: EvalContext | undefined, d: T) => defFlags().getValue<T>(k, ctx, d),
  digest: () => defFlags().digest(),
  version: () => defFlags().version(),
  subscribe: (cb) => defFlags().subscribe(cb),
  close: () => {
    sharedFlags?.close();
    sharedFlags = undefined;
  },
};

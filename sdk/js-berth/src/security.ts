import { BerthError, responseError } from './errors.js';
import type { FetchLike } from './client.js';
import { hmacSha256, toHex } from './sha256.js';
import { env } from './util.js';

export type SecurityEventType = 'captcha_abuse' | 'login_failure' | 'signup_abuse' | 'invite_limit' | 'account_anomaly' | 'plan_violation';

/** What the application knows about a visitor and the firewall cannot see. Never account data. */
export interface SecurityEvent {
  type: SecurityEventType;
  /** The visitor's address: CF-Connecting-IP behind Cloudflare, otherwise the last one in X-Forwarded-For. */
  clientIp: string;
  /** low counts 1, medium 3, high 6. Default medium. */
  severity?: 'low' | 'medium' | 'high';
  /** How many times it happened, 1–100. Default 1. */
  count?: number;
  /** Unique for the event, up to 64 letters, digits and ._:- characters; the same id counts once. Default: random. */
  id?: string;
  /** Default: now. Events more than 5 minutes old are ignored. */
  at?: Date | number;
}

export interface SecurityEventOptions {
  /** Default: BERTH_SECURITY_EVENTS_KEY. */
  key?: string;
  /** The application's own public URL. Default: BERTH_PUBLIC_URL. */
  url?: string;
  fetch?: FetchLike;
  /** Of one attempt. Default 5000. */
  timeoutMs?: number;
}

export interface SecurityEventResult {
  accepted: number;
  /** Too old, of a type that is off, or about an address that is never judged. */
  ignored: number;
}

const PATH = '/_berth/security-events';
const utf8 = new TextEncoder();

/**
 * Tells the firewall about up to 50 suspicious events, as one more signal for attack detection.
 * Server side only: the key must not reach a browser. A lost answer is safe to send again with
 * the same ids.
 */
export async function reportSecurityEvents(events: SecurityEvent | SecurityEvent[], opts: SecurityEventOptions = {}): Promise<SecurityEventResult> {
  const key = opts.key ?? env('BERTH_SECURITY_EVENTS_KEY');
  const url = opts.url ?? env('BERTH_PUBLIC_URL');
  if (!key) throw new BerthError('missing_env', 'BERTH_SECURITY_EVENTS_KEY is not set');
  if (!url) throw new BerthError('missing_env', 'BERTH_PUBLIC_URL is not set: pass the public URL of the application');
  const dot = key.indexOf('.');
  if (dot < 1 || dot === key.length - 1) throw new BerthError('bad_request', 'the security events key is not complete');
  const f: FetchLike | undefined = opts.fetch ?? (globalThis.fetch as FetchLike | undefined);
  if (!f) throw new BerthError('network', 'no fetch available: pass one in the options');

  const list = Array.isArray(events) ? events : [events];
  const body = JSON.stringify(
    list.map((e) => ({
      id: e.id ?? globalThis.crypto.randomUUID(),
      at: new Date(e.at ?? Date.now()).toISOString(),
      type: e.type,
      client_ip: e.clientIp,
      severity: e.severity ?? 'medium',
      count: e.count ?? 1,
    })),
  );
  const t = Math.floor(Date.now() / 1000);
  const v1 = toHex(hmacSha256(utf8.encode(key.slice(dot + 1)), utf8.encode(`${t}.`), utf8.encode(body)));
  const timeoutMs = opts.timeoutMs ?? 5000;
  const ctrl = new AbortController();
  let timedOut = false;
  const timer = setTimeout(() => ((timedOut = true), ctrl.abort()), timeoutMs);
  (timer as { unref?: () => void }).unref?.();
  let status: number;
  let text: string;
  let retryAfter: string | null;
  try {
    const res = await f(new URL(PATH, url).href, {
      method: 'POST',
      headers: { 'content-type': 'application/json', 'berth-signature': `t=${t},k=${key.slice(0, dot)},v1=${v1}` },
      body,
      signal: ctrl.signal,
    });
    status = res.status;
    retryAfter = res.headers.get('retry-after');
    text = await res.text();
  } catch (e) {
    if (timedOut) throw new BerthError('timeout', `request timed out after ${timeoutMs} ms`);
    throw new BerthError('network', `request failed: ${(e as Error)?.message ?? e}`, { cause: e });
  } finally {
    clearTimeout(timer);
  }
  if (status !== 202) throw responseError(status, text, retryAfter);
  try {
    return JSON.parse(text) as SecurityEventResult;
  } catch (e) {
    throw new BerthError('invalid_response', 'response is not JSON', { status, cause: e });
  }
}

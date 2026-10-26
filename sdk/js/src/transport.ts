import { BerthConfigError } from './errors.js';

export interface HttpResponse {
  status: number;
  header(name: string): string | null;
  body: string;
}

export type FetchLike = (url: string, init: { headers: Record<string, string>; signal: AbortSignal }) => Promise<Response>;

/** Lets a timer not hold a Node/Bun process open. No-op elsewhere. */
export function unref(t: unknown): void {
  (t as { unref?: () => void } | undefined)?.unref?.();
}

const g = globalThis as { process?: { versions?: Record<string, string | undefined> }; Deno?: unknown };

/** Real Node.js (not Bun/Deno compatibility layers). */
export const isNode = !!g.process?.versions?.node && !g.process.versions.bun && !g.Deno;

function timeoutError(ms: number): BerthConfigError {
  return new BerthConfigError('timeout', `config request timed out after ${ms} ms`);
}

/** One request through fetch, with a timeout and an outer abort signal (close()). */
export async function viaFetch(f: FetchLike, url: string, headers: Record<string, string>, timeoutMs: number, signal: AbortSignal): Promise<HttpResponse> {
  const ctrl = new AbortController();
  const abort = () => ctrl.abort();
  signal.addEventListener('abort', abort, { once: true });
  let timedOut = false;
  const timer = setTimeout(() => ((timedOut = true), ctrl.abort()), timeoutMs);
  unref(timer);
  try {
    const res = await f(url, { headers, signal: ctrl.signal });
    const body = await res.text();
    return { status: res.status, header: (n) => res.headers.get(n), body };
  } catch (e) {
    if (timedOut) throw timeoutError(timeoutMs);
    if (signal.aborted) throw new BerthConfigError('closed', 'client closed');
    throw new BerthConfigError('network', `config request failed: ${(e as Error)?.message ?? e}`, { cause: e });
  } finally {
    clearTimeout(timer);
    signal.removeEventListener('abort', abort);
  }
}

// Kept in variables so bundlers for edge runtimes do not try to resolve them.
const HTTP = 'node:http';
const HTTPS = 'node:https';

/**
 * Background long polls in Node go through node:http with an unref'd socket:
 * an in-flight fetch() would keep the process alive for up to a minute.
 */
export async function viaNodeHttp(url: string, headers: Record<string, string>, timeoutMs: number, signal: AbortSignal): Promise<HttpResponse> {
  const u = new URL(url);
  const mod: typeof import('node:http') = await import(/* webpackIgnore: true */ u.protocol === 'https:' ? HTTPS : HTTP);
  return new Promise((resolve, reject) => {
    const req = mod.request(u, { headers, signal }, (res) => {
      let body = '';
      res.setEncoding('utf8');
      res.on('data', (c: string) => (body += c));
      res.on('error', (e) => reject(new BerthConfigError('network', `config request failed: ${e.message}`, { cause: e })));
      res.on('end', () => {
        const header = (n: string) => {
          const v = res.headers[n.toLowerCase()];
          return v === undefined ? null : Array.isArray(v) ? v.join(', ') : v;
        };
        resolve({ status: res.statusCode ?? 0, header, body });
      });
    });
    req.on('socket', (s) => s.unref());
    req.setTimeout(timeoutMs, () => req.destroy(timeoutError(timeoutMs)));
    req.on('error', (e) => {
      if (e instanceof BerthConfigError) reject(e);
      else if (signal.aborted) reject(new BerthConfigError('closed', 'client closed'));
      else reject(new BerthConfigError('network', `config request failed: ${e.message}`, { cause: e }));
    });
    req.end();
  });
}

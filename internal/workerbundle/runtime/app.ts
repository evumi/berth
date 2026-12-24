import { lstatSync, readdirSync } from 'node:fs';
import { basename, join, relative, resolve, sep } from 'node:path';
import type { FunctionContext, WorkerLifecycle, WorkerRuntime } from '@evumi/berth/worker';
import { dispatch, type WorkerRequest } from './router';

type Env = Record<string, string | undefined>;
export interface ExecutionContext { waitUntil(promise: Promise<unknown>): void; passThroughOnException(): void }
export type AppFetch = (request: Request, env: Env, ctx: ExecutionContext) => Response | Promise<Response>;

// Accepts the shapes frameworks emit: `export default { fetch }` (TanStack Start, Hono,
// Cloudflare-style servers), `export default fetch`, or a named `fetch` export.
export function resolveAppFetch(mod: unknown): AppFetch {
  const m = mod as { default?: unknown; fetch?: unknown };
  const d = m?.default as { fetch?: unknown } | ((...args: never[]) => unknown) | undefined;
  if (typeof d === 'function') return d as AppFetch;
  if (d && typeof d.fetch === 'function') return (d.fetch as AppFetch).bind(d);
  if (typeof m?.fetch === 'function') return m.fetch as AppFetch;
  throw new TypeError('worker entry must export default { fetch }, a default fetch function, or fetch');
}

/** Static files by decoded URL path. Symlinks are skipped; /__berth stays the platform's. */
export function scanAssets(dir: string): Map<string, string> {
  dir = resolve(dir);
  if (!lstatSync(dir).isDirectory()) throw new TypeError('worker assets must be a directory, not a symlink');
  const files = new Map<string, string>();
  const walk = (d: string) => {
    for (const e of readdirSync(d, { withFileTypes: true })) {
      const p = join(d, e.name);
      if (e.isDirectory()) walk(p);
      else if (e.isFile()) {
        const url = '/' + relative(dir, p).split(sep).join('/');
        if (url !== '/__berth' && !url.startsWith('/__berth/')) files.set(url, p);
      }
    }
  };
  walk(dir);
  return files;
}

// Conservatively recognize fingerprints in file names: a wrong guess pins an old file in browsers
// for a year, a missed one only costs a 304. A directory name alone (including /assets/) says
// nothing about whether a URL changes with the file's contents.
// - hexadecimal, 8 to 64 digits with at least one letter: digits alone are dates and versions;
// - Vite's and Rollup's default, 8 base64url characters, on scripts and styles only: mixed case
//   that does not read as words (`UserList`, `Summer24`). Hashes with a `-` are not recognized,
//   because the token could not be told from the name before it.
function isFingerprinted(name: string): boolean {
  if (/[.-](?=\d*[a-f])[a-f0-9]{8,64}\./i.test(name)) return true;
  const token = /[.-](\w{8})\.(?:m?js|css)(?:\.map)?$/.exec(name)?.[1];
  return token !== undefined && /[a-z]/.test(token) && /[A-Z]/.test(token) && !/^[A-Z]?[a-z]+(?:[A-Z][a-z]+)*\d*$/.test(token);
}

export function assetCacheControl(pathname: string): string {
  return isFingerprinted(basename(pathname)) ? 'public, max-age=31536000, immutable' : 'public, max-age=0, must-revalidate';
}

// Unfingerprinted files revalidate on every load, so give browsers a cheap 304 path.
function assetHeaders(file: { size: number; lastModified: number }, pathname: string): Headers {
  return new Headers({
    'cache-control': assetCacheControl(pathname),
    etag: `W/"${file.size.toString(16)}-${Math.floor(file.lastModified).toString(16)}"`,
    'last-modified': new Date(file.lastModified).toUTCString(),
  });
}

export function notModified(request: Request, headers: Headers): boolean {
  const match = request.headers.get('if-none-match');
  if (match !== null) {
    // Weak comparison (RFC 9110 13.1.2): W/ prefixes are ignored.
    const tag = headers.get('etag')!.replace(/^W\//, '');
    return match.split(',').some(t => { t = t.trim(); return t === '*' || t.replace(/^W\//, '') === tag; });
  }
  const since = Date.parse(request.headers.get('if-modified-since') ?? '');
  return !Number.isNaN(since) && Date.parse(headers.get('last-modified')!) <= since;
}

export function createAppFallback(mod: unknown, assetsDir: string | null, lifecycle: WorkerLifecycle, runtime: WorkerRuntime, env: Env = process.env) {
  const fetchApp = resolveAppFetch(mod);
  const files = assetsDir ? scanAssets(assetsDir) : new Map<string, string>();
  const pending = new Set<Promise<unknown>>();
  const ctx: ExecutionContext = {
    waitUntil(promise) {
      const tracked = Promise.resolve(promise).catch(error => console.error('Worker waitUntil failed', error));
      pending.add(tracked);
      void tracked.finally(() => pending.delete(tracked));
    },
    passThroughOnException() {},
  };
  const handler = dispatch(async ({ request }: FunctionContext) => {
    if (files.size > 0 && (request.method === 'GET' || request.method === 'HEAD')) {
      let pathname: string | undefined;
      try { pathname = decodeURIComponent(new URL(request.url).pathname); } catch { /* not a file name */ }
      const file = pathname === undefined ? undefined : files.get(pathname);
      if (file && pathname) {
        const body = Bun.file(file);
        const headers = assetHeaders(body, pathname);
        if (notModified(request, headers)) return new Response(null, { status: 304, headers });
        headers.set('content-type', body.type);
        return new Response(body, { headers });
      }
    }
    return fetchApp(request, env, ctx);
  }, lifecycle, runtime, '<app>');
  return Object.assign((request: WorkerRequest) => handler(request), {
    async drain() {
      // Tasks may register more work while settling. Called only after HTTP requests drain.
      while (pending.size) await Promise.allSettled([...pending]);
    },
  });
}

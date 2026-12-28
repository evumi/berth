import { lstatSync, readdirSync } from 'node:fs';
import { basename, join, relative, resolve, sep } from 'node:path';
import type { FunctionContext, UpgradeWebSocket, WorkerLifecycle, WorkerRuntime } from '@evumi/berth/worker';
import { createHost, type WorkerHost } from './host';
import { dispatch, requestURL, type WorkerRequest } from './router';

type Env = Record<string, string | undefined>;
export interface ExecutionContext { waitUntil(promise: Promise<unknown>): void; passThroughOnException(): void; upgradeWebSocket: UpgradeWebSocket }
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

interface CachedAsset {
  path: string;
  cacheControl: string;
  etag: string;
  etagValue: string;
  lastModified: string;
  lastModifiedMs: number;
  contentType: string;
}

function buildAssetCache(files: Map<string, string>): Map<string, CachedAsset> {
  const cache = new Map<string, CachedAsset>();
  for (const [pathname, filePath] of files) {
    const file = Bun.file(filePath);
    const etag = `W/"${file.size.toString(16)}-${Math.floor(file.lastModified).toString(16)}"`;
    const lastModified = new Date(file.lastModified).toUTCString();
    cache.set(pathname, {
      path: filePath,
      cacheControl: assetCacheControl(pathname),
      etag,
      etagValue: etag.slice(2),
      lastModified,
      lastModifiedMs: Date.parse(lastModified),
      contentType: file.type,
    });
  }
  return cache;
}

function assetNotModified(request: Request, asset: CachedAsset): boolean {
  const match = request.headers.get('if-none-match');
  if (match !== null) {
    // Weak comparison (RFC 9110 13.1.2): W/ prefixes are ignored.
    return match.split(',').some(t => { t = t.trim(); return t === '*' || t.replace(/^W\//, '') === asset.etagValue; });
  }
  const ifMod = request.headers.get('if-modified-since');
  if (ifMod === null) return false;
  const since = Date.parse(ifMod);
  return !Number.isNaN(since) && asset.lastModifiedMs <= since;
}

export function createAppFallback(mod: unknown, assetsDir: string | null, lifecycle: WorkerLifecycle, runtime: WorkerRuntime, env: Env = process.env, host: WorkerHost = createHost()) {
  const fetchApp = resolveAppFetch(mod);
  const assets = assetsDir ? buildAssetCache(scanAssets(assetsDir)) : new Map<string, CachedAsset>();
  const handler = dispatch(async ({ request, waitUntil, upgradeWebSocket }: FunctionContext) => {
    if (assets.size > 0 && (request.method === 'GET' || request.method === 'HEAD')) {
      const rawPath = requestURL(request).pathname;
      let pathname: string | undefined = rawPath;
      if (rawPath.includes('%')) {
        try { pathname = decodeURIComponent(rawPath); } catch { pathname = undefined; }
      }
      const asset = pathname === undefined ? undefined : assets.get(pathname);
      if (asset) {
        if (assetNotModified(request, asset)) {
          return new Response(null, {
            status: 304,
            headers: {
              'cache-control': asset.cacheControl,
              etag: asset.etag,
              'last-modified': asset.lastModified,
            },
          });
        }
        return new Response(Bun.file(asset.path), {
          headers: {
            'cache-control': asset.cacheControl,
            etag: asset.etag,
            'last-modified': asset.lastModified,
            'content-type': asset.contentType,
          },
        });
      }
    }
    return fetchApp(request, env, { waitUntil, passThroughOnException() {}, upgradeWebSocket });
  }, lifecycle, runtime, '<app>', host);
  return Object.assign((request: WorkerRequest) => handler(request), { drain: host.drain });
}

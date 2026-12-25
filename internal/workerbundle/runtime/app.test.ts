import { afterEach, describe, expect, test } from 'bun:test';
import { copyFileSync, mkdirSync, mkdtempSync, readFileSync, rmSync, symlinkSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import type { FunctionContext } from '../../../sdk/js-berth/src/worker';
import { assetCacheControl, createAppFallback, resolveAppFetch, scanAssets } from './app';
import type { WorkerRequest } from './router';

const req = (method: string, path: string) => Object.assign(new Request('http://worker.test' + path, { method }), { params: {} }) as WorkerRequest;
const runtime = () => ({ state: new Map(), startedAt: new Date() });

const temporaryDirs: string[] = [];
afterEach(() => { for (const dir of temporaryDirs.splice(0)) rmSync(dir, { recursive: true, force: true }); });

function assetsDir() {
  const dir = mkdtempSync(join(tmpdir(), 'berth-assets-'));
  temporaryDirs.push(dir);
  mkdirSync(join(dir, 'assets'));
  mkdirSync(join(dir, '__berth'));
  writeFileSync(join(dir, 'assets', 'app-1a2b3c4d.js'), 'console.log(1)');
  writeFileSync(join(dir, 'favicon.ico'), 'icon');
  writeFileSync(join(dir, 'a b.txt'), 'spaced');
  writeFileSync(join(dir, '__berth', 'events'), 'shadow');
  symlinkSync(join(dir, 'favicon.ico'), join(dir, 'leak.txt'));
  symlinkSync(join(dir, 'assets'), join(dir, 'linked-assets'));
  return dir;
}

describe('Git Worker app mode', () => {
  test('entry shapes', async () => {
    const r = new Request('http://x/');
    const ok = () => new Response('ok');
    for (const mod of [{ default: { fetch: ok } }, { default: ok }, { fetch: ok }]) {
      expect(await (await resolveAppFetch(mod)(r, {}, { waitUntil() {}, passThroughOnException() {} })).text()).toBe('ok');
    }
    const self = { name: 'bound', fetch(this: { name: string }) { return new Response(this.name); } };
    expect(await (await resolveAppFetch({ default: self })(r, {}, { waitUntil() {}, passThroughOnException() {} })).text()).toBe('bound');
    for (const mod of [{}, { default: {} }, { default: 'x' }]) expect(() => resolveAppFetch(mod)).toThrow('worker entry must export');
  });

  test('asset scan skips symlinks and the platform namespace', () => {
    expect([...scanAssets(assetsDir()).keys()].sort()).toEqual(['/a b.txt', '/assets/app-1a2b3c4d.js', '/favicon.ico']);
  });

  test('asset root symlinks fail closed, including trailing slash', () => {
    const dir = assetsDir();
    const link = join(dir, 'linked-root');
    symlinkSync(join(dir, 'assets'), link);
    for (const path of [link, link + '/']) expect(() => scanAssets(path)).toThrow('not a symlink');
  });

  test('immutable caching requires a fingerprint in the filename', () => {
    for (const path of ['/assets/app.js', '/assets/config.json', '/assets/app-1a2b.js', '/assets/deadbeef/app.js', '/index.html',
      '/files/report-20261224.pdf', '/backup.1735000000.json', '/assets/theme-20261224.css', '/assets/page-UserList.js', '/assets/theme-Summer24.css',
      '/assets/theme-summer24.css', '/assets/vendor-iPhone15.js', '/fonts/Inter-SemiBold.woff2', '/img/photo-IMG_2041.jpg', '/assets/index-BkQ2xY9.js']) {
      expect(assetCacheControl(path)).toBe('public, max-age=0, must-revalidate');
    }
    for (const path of ['/assets/app-1a2b3c4d.js', '/static/app.deadbeef.css', '/app.0123456789abcdef.js.map', '/img/logo-1234567a.svg',
      '/assets/index-BkQ2xY9z.js', '/assets/index-D_8sKx1Q.css', '/assets/index-BkQ2xY9z.js.map', '/_astro/page.DvXqTGhW.js']) {
      expect(assetCacheControl(path)).toBe('public, max-age=31536000, immutable');
    }
  });

  test('unfingerprinted assets revalidate with a 304', async () => {
    const handle = createAppFallback({ default: () => new Response('app') }, assetsDir(), {}, runtime(), {});
    const first = await handle(req('GET', '/favicon.ico'));
    const etag = first.headers.get('etag')!;
    const lastModified = first.headers.get('last-modified')!;
    expect(etag).toMatch(/^W\/"[0-9a-f]+-[0-9a-f]+"$/);
    const conditional = (headers: Record<string, string>) =>
      handle(Object.assign(new Request('http://worker.test/favicon.ico', { headers }), { params: {} }) as WorkerRequest);
    for (const headers of [{ 'if-none-match': etag }, { 'if-none-match': `"other", ${etag.slice(2)}` }, { 'if-none-match': '*' }, { 'if-modified-since': lastModified }]) {
      const res = await conditional(headers);
      expect(res.status).toBe(304);
      expect(await res.text()).toBe('');
      expect(res.headers.get('etag')).toBe(etag);
    }
    // If-None-Match wins over If-Modified-Since.
    for (const headers of [{ 'if-none-match': '"other"', 'if-modified-since': lastModified }, { 'if-modified-since': 'Thu, 01 Jan 1970 00:00:00 GMT' }]) {
      const res = await conditional(headers);
      expect(res.status).toBe(200);
      expect(await res.text()).toBe('icon');
    }
  });

  test('reserved paths bypass the app and lifecycle hooks', async () => {
    let calls = 0;
    const handle = createAppFallback({ default: () => { calls++; return new Response('app'); } }, assetsDir(), {
      default: () => { calls++; return new Response('intercepted'); },
    }, runtime(), {});
    for (const path of ['/__berth', '/__berth/events', '/%5f%5fberth/events', '/__berth%2fevents', '/%255f%255fberth/events']) {
      for (const method of ['GET', 'POST', 'HEAD']) {
        const res = await handle(req(method, path));
        expect(res.status).toBe(404);
        if (method === 'HEAD') expect(await res.text()).toBe('');
      }
    }
    expect(calls).toBe(0);
  });

  test('assets first, then the app; both inside the interceptor', async () => {
    const seen: string[] = [];
    const app = { default: { fetch: (request: Request, env: Record<string, string | undefined>) => {
      seen.push(`${request.method} ${new URL(request.url).pathname}`);
      return new Response(`app ${env.APP_NAME}`, { headers: { 'x-app': '1' } });
    } } };
    const lifecycle = { default: async (_ctx: FunctionContext, next: () => Promise<Response>) => {
      const res = await next();
      const out = new Response(res.body, res);
      out.headers.set('x-intercepted', 'yes');
      return out;
    } };
    const handle = createAppFallback(app, assetsDir(), lifecycle, runtime(), { APP_NAME: 'blog' });

    const hashed = await handle(req('GET', '/assets/app-1a2b3c4d.js'));
    expect(await hashed.text()).toBe('console.log(1)');
    expect(hashed.headers.get('cache-control')).toBe('public, max-age=31536000, immutable');
    expect(hashed.headers.get('content-type')).toContain('javascript');
    expect(hashed.headers.get('x-intercepted')).toBe('yes');

    const plain = await handle(req('GET', '/favicon.ico'));
    expect(plain.headers.get('cache-control')).toBe('public, max-age=0, must-revalidate');
    expect(await (await handle(req('GET', '/a%20b.txt'))).text()).toBe('spaced');

    const head = await handle(req('HEAD', '/favicon.ico'));
    expect(head.status).toBe(200);
    expect(await head.text()).toBe('');

    for (const path of ['/', '/blog/hello', '/leak.txt', '/%E0%A4%A']) {
      const res = await handle(req('GET', path));
      expect(await res.text()).toBe('app blog');
      expect(res.headers.get('x-intercepted')).toBe('yes');
    }
    // Writes never hit a file, even at a file's path.
    expect(await (await handle(req('POST', '/favicon.ico'))).text()).toBe('app blog');
    expect(seen).toEqual(['GET /', 'GET /blog/hello', 'GET /leak.txt', 'GET /%E0%A4%A', 'POST /favicon.ico']);
  });

  test('app errors use the Worker error hook and never leak', async () => {
    const handle = createAppFallback({ default: () => { throw new Error('db password in stack'); } }, null, {}, runtime(), {});
    const res = await handle(req('GET', '/'));
    expect(res.status).toBe(500);
    expect(await res.text()).toBe('{"error":"Internal Server Error"}');
  });

  test('waitUntil does not delay the response and swallows rejections', async () => {
    let resolveLater!: () => void;
    const later = new Promise<void>(r => { resolveLater = r; });
    const handle = createAppFallback({ default: (_r: Request, _e: unknown, ctx: { waitUntil(p: Promise<unknown>): void }) => {
      ctx.waitUntil(later);
      ctx.waitUntil(Promise.reject(new Error('background failure')));
      return new Response('fast');
    } }, null, {}, runtime(), {});
    expect(await (await handle(req('GET', '/'))).text()).toBe('fast');
    let drained = false;
    const drain = handle.drain().then(() => { drained = true; });
    await Promise.resolve();
    expect(drained).toBe(false);
    resolveLater();
    await drain;
    expect(drained).toBe(true);
  });
  test('waitUntil works behind an interceptor that builds its own context', async () => {
    const lifecycle = { default: (ctx: any, next: any) => next({ request: ctx.request, params: ctx.params, query: ctx.query, state: ctx.state, runtime: ctx.runtime }) };
    const handle = createAppFallback({ default: (_r: Request, _e: unknown, ctx: { waitUntil(p: Promise<unknown>): void }) => {
      ctx.waitUntil(Promise.resolve());
      return new Response('ok');
    } }, null, lifecycle, runtime(), {});
    expect(await (await handle(req('GET', '/'))).text()).toBe('ok');
  });
  test('draining includes work registered by another background task', async () => {
    let finish!: () => void;
    let finishNested!: () => void;
    const first = new Promise<void>(resolve => { finish = resolve; });
    const nested = new Promise<void>(resolve => { finishNested = resolve; });
    const handle = createAppFallback({ default: (_r: Request, _e: unknown, ctx: { waitUntil(p: Promise<unknown>): void }) => {
      ctx.waitUntil(first.then(() => { ctx.waitUntil(nested); }));
      return new Response('ok');
    } }, null, {}, runtime(), {});
    await handle(req('GET', '/'));
    let drained = false;
    const drain = handle.drain().then(() => { drained = true; });
    finish();
    await new Promise(resolve => setTimeout(resolve, 0));
    expect(drained).toBe(false);
    finishNested();
    await drain;
    expect(drained).toBe(true);
  });

  test('runner drains background work before onStop on SIGTERM', async () => {
    const dir = mkdtempSync(join(tmpdir(), 'berth-runner-'));
    temporaryDirs.push(dir);
    for (const file of ['runner.ts', 'router.ts', 'app.ts', 'host.ts', 'settings.ts']) copyFileSync(join(import.meta.dir, file), join(dir, file));
    // Resolve the real SDK source without requiring a package build or install in this fixture.
    writeFileSync(join(dir, 'tsconfig.json'), JSON.stringify({ compilerOptions: { paths: {
      '@evumi/berth': [join(import.meta.dir, '../../../sdk/js-berth/src/index.ts')],
    } } }));
    writeFileSync(join(dir, 'manifest.ts'), `
      export const entries = [];
      export const events = {};
      export const assets = null;
      let completed = false;
      export const lifecycle = {
        onStart(runtime) { runtime.state.set('ready', true); },
        default(ctx, next) { if (!ctx.runtime.state.get('ready')) throw Error('not started'); return next(); },
        async onStop() { await Bun.write(Bun.env.RESULT_FILE, completed ? 'drained' : 'lost'); },
      };
      export const app = { default: { fetch(request, env, ctx) {
        ctx.waitUntil(Bun.sleep(250).then(() => { completed = true; }));
        return new Response('accepted');
      } } };
    `);
    const probe = Bun.listen({ hostname: '127.0.0.1', port: 0, socket: { data() {} } });
    const port = probe.port;
    probe.stop(true);
    const resultFile = join(dir, 'result');
    const child = Bun.spawn([process.execPath, join(dir, 'runner.ts')], {
      env: { ...process.env, PORT: String(port), RESULT_FILE: resultFile }, stdout: 'pipe', stderr: 'pipe',
    });
    try {
      const output = child.stdout.getReader();
      const started = await output.read();
      expect(new TextDecoder().decode(started.value)).toContain('Berth Worker listening');
      output.releaseLock();
      const res = await fetch(`http://127.0.0.1:${port}/`);
      expect(await res.text()).toBe('accepted');
      child.kill('SIGTERM');
      expect(await child.exited).toBe(0);
      expect(readFileSync(resultFile, 'utf8')).toBe('drained');
    } finally {
      child.kill('SIGKILL');
      await child.exited;
    }
  });
});

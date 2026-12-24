import { describe, expect, test } from 'bun:test';
import { createRoutes, createFallback, isReservedPath, type WorkerRequest } from './router';
import type { FunctionContext } from '../../../sdk/js-berth/src/worker';

const req = (method = 'GET', url = 'http://worker.test/a') => Object.assign(new Request(url, { method }), { params: { id: '42' } }) as WorkerRequest;

describe('Worker HTTP contract', () => {
  test('method dispatch, object conversion, Allow and explicit OPTIONS', async () => {
    const routes = createRoutes([{ path: '/a', file: 'functions/a.ts', handlers: { GET: ({ params, query }: FunctionContext) => ({ id: params.id, q: query.get('q') }), POST: () => new Response('created', { status: 201 }) } }]);
    expect(await (await routes['/a'](req('GET', 'http://worker.test/a?q=hello'))).json()).toEqual({ id: '42', q: 'hello' });
    expect((await routes['/a'](req('POST'))).status).toBe(201);
    const bad = await routes['/a'](req('DELETE'));
    expect(bad.status).toBe(405);
    expect(bad.headers.get('Allow')).toBe('GET, POST, HEAD, OPTIONS');
    expect((await routes['/a'](req('OPTIONS'))).status).toBe(204);
    const custom = createRoutes([{ path: '/a', file: 'a', handlers: { OPTIONS: () => new Response(null, { status: 202 }) } }]);
    expect((await custom['/a'](req('OPTIONS'))).status).toBe(202);
  });

  test('HEAD cancels a stream without consuming it and explicit HEAD wins', async () => {
    let canceled = false;
    const routes = createRoutes([{ path: '/a', file: 'a', handlers: { GET: () => new Response(new ReadableStream({ cancel() { canceled = true; } }), { status: 202, headers: { 'x-stream': 'yes' } }) } }]);
    const head = await routes['/a'](req('HEAD'));
    expect(head.status).toBe(202); expect(head.headers.get('x-stream')).toBe('yes');
    expect(await head.text()).toBe(''); expect(canceled).toBe(true);
    const explicit = createRoutes([{ path: '/a', file: 'a', handlers: { GET: () => { throw Error('must not call'); }, HEAD: () => new Response('discard', { status: 203 }) } }]);
    expect((await explicit['/a'](req('HEAD'))).status).toBe(203);
  });

  test('normal streaming responses are passed through intact', async () => {
    const original = new Response(new ReadableStream({ start(c) { c.enqueue(new TextEncoder().encode('first')); c.close(); } }));
    const routes = createRoutes([{ path: '/a', file: 'a', handlers: { GET: () => original } }]);
    const result = await routes['/a'](req());
    expect(result).toBe(original); expect(await result.text()).toBe('first');
  });

  test('interceptor surrounds handler, request state is isolated, runtime state is shared', async () => {
    const calls: string[] = [];
    const routes = createRoutes([{ path: '/a', file: 'a', handlers: { GET: async (ctx: FunctionContext) => { calls.push('handler'); expect(ctx.state.get('before')).toBe(true); ctx.runtime.state.set('count', Number(ctx.runtime.state.get('count') ?? 0) + 1); return { n: ctx.runtime.state.get('count') }; } } }], {
      default: async (ctx, next) => { expect(ctx.state.size).toBe(0); calls.push('before'); ctx.state.set('before', true); const result = await next(ctx); calls.push('after'); result.headers.set('x-intercepted', 'yes'); return result; },
    });
    expect(await (await routes['/a'](req())).json()).toEqual({ n: 1 });
    expect(await (await routes['/a'](req())).json()).toEqual({ n: 2 });
    expect(calls).toEqual(['before', 'handler', 'after', 'before', 'handler', 'after']);
  });

  test('next cannot duplicate side effects; short circuits and error recovery work', async () => {
    let count = 0;
    const entry = { path: '/a', file: 'a', handlers: { GET: () => ({ count: ++count }) } };
    const routes = createRoutes([entry], { default: async (ctx, next) => { await next(ctx); return next(ctx); }, onError: error => new Response((error as Error).message, { status: 409 }) });
    expect((await routes['/a'](req())).status).toBe(409); expect(count).toBe(1);
    const short = createRoutes([entry], { default: () => new Response('stopped', { status: 401 }) });
    expect((await short['/a'](req())).status).toBe(401); expect(count).toBe(1);
    const crash = createRoutes([entry], { default: () => { throw Error('secret diagnostic'); }, onError: () => { throw Error('secondary diagnostic'); } });
    const res = await crash['/a'](req());
    expect(res.status).toBe(500); expect(await res.text()).toBe('{"error":"Internal Server Error"}');
  });

  test('invalid exports fail before serving', () => {
    expect(() => createRoutes([{ path: '/', file: 'a', handlers: { GET: 'bad' } }])).toThrow('must be a function');
    expect(() => createRoutes([{ path: '/', file: 'a', handlers: { default: () => 'bad' } }])).toThrow('export at least one HTTP method');
  });

  test('404, 405 and automatic OPTIONS all pass through interception', async () => {
    const lifecycle = { default: async (_ctx: FunctionContext, next: () => Promise<Response>) => { const res = await next(); res.headers.set('x-intercepted', 'yes'); return res; } };
    const runtime = { state: new Map(), startedAt: new Date() };
    const routes = createRoutes([{ path: '/a', file: 'a', handlers: { GET: () => 'ok' } }], lifecycle, runtime);
    for (const method of ['POST', 'OPTIONS']) {
      const res = await routes['/a'](req(method));
      expect(res.status).toBe(method === 'OPTIONS' ? 204 : 405);
      expect(res.headers.get('x-intercepted')).toBe('yes');
    }
    const res = await createFallback(lifecycle, runtime)(req('GET', 'http://worker.test/missing'));
    expect(res.status).toBe(404); expect(res.headers.get('x-intercepted')).toBe('yes');
  });

  test('reserved namespace cannot enter catch-all, parameter routes or fallback', async () => {
    let calls = 0;
    const lifecycle = { default: () => { calls++; return new Response('intercepted'); } };
    const runtime = { state: new Map(), startedAt: new Date() };
    const routes = createRoutes([
      { path: '/*', file: 'rest', rest: 'path', handlers: { GET: () => { calls++; return 'tenant'; } } },
      { path: '/:name', file: 'param', handlers: { GET: () => { calls++; return 'tenant'; } } },
    ], lifecycle, runtime);
    routes['/__berth/health'] = async () => new Response('OK');
    const server = Bun.serve({ port: 0, routes, fetch: createFallback(lifecycle, runtime) });
    try {
      for (const path of ['/__berth', '/__berth/events', '/__berth/unknown', '/%5f%5fberth/events', '/__berth%2fevents', '/%255f%255fberth/events', '//__berth/events', '/public%2f..%2f__berth/events']) {
        const res = await fetch(server.url.origin + path);
        expect(res.status).toBe(404);
      }
      expect(await (await fetch(new URL('/__berth/health', server.url))).text()).toBe('OK');
      expect(calls).toBe(0);
      expect(await (await fetch(new URL('/__berth-public', server.url))).text()).toBe('intercepted');
      expect(calls).toBe(1);
    } finally { await server.stop(true); }
  });

  test('the reserved path check does a bounded number of decodes', () => {
    const nested = (layers: number, path: string) => { for (let i = 0; i < layers; i++) path = encodeURIComponent(path); return '/' + path; };
    expect(isReservedPath(nested(8, '__berth/events'))).toBe(true);
    expect(isReservedPath(nested(3, 'blog/a b'))).toBe(false);
    expect(isReservedPath(nested(8, 'blog/a b'))).toBe(false);
    // Undecodable or not, deeper nesting is refused instead of decoded on.
    expect(isReservedPath('/%' + '25'.repeat(7_500) + '41')).toBe(true);

    const decode = globalThis.decodeURIComponent;
    let calls = 0;
    globalThis.decodeURIComponent = value => { calls++; return decode(value); };
    try { isReservedPath('/%' + '25'.repeat(7_500) + '41'); } finally { globalThis.decodeURIComponent = decode; }
    expect(calls).toBeLessThan(10);
  });

  test('catch-all receives the decoded remainder and loses to more specific routes in Bun', async () => {
    const echo = (name: string) => ({ params }: FunctionContext) => ({ name, params });
    const routes = createRoutes([
      { path: '/api/auth/*', file: 'functions/api/auth/[...path].ts', rest: 'path', handlers: { GET: echo('rest'), POST: echo('rest') } },
      { path: '/api/auth/session', file: 'functions/api/auth/session.ts', handlers: { GET: echo('exact') } },
      { path: '/t/:id/*', file: 'functions/t/[id]/[...rest].ts', rest: 'rest', handlers: { GET: echo('nested') } },
      { path: '/t/:id/x', file: 'functions/t/[id]/x.ts', handlers: { GET: echo('param') } },
    ]);
    const server = Bun.serve({ port: 0, routes, fetch: () => new Response('fallback', { status: 404 }) });
    try {
      const get = async (path: string, method = 'GET') => {
        const res = await fetch(new URL(path, server.url), { method });
        return res.status === 404 ? 404 : res.json();
      };
      expect(await get('/api/auth/sign-in/email')).toEqual({ name: 'rest', params: { path: 'sign-in/email' } });
      expect(await get('/api/auth/sign-in/email', 'POST')).toEqual({ name: 'rest', params: { path: 'sign-in/email' } });
      expect(await get('/api/auth/session')).toEqual({ name: 'exact', params: {} });
      expect(await get('/api/auth/a%20b%2Fc')).toEqual({ name: 'rest', params: { path: 'a b/c' } });
      expect(await get('/api/auth/%E0%A4%A')).toEqual({ name: 'rest', params: { path: '%E0%A4%A' } });
      expect(await get('/t/7/deep/er')).toEqual({ name: 'nested', params: { id: '7', rest: 'deep/er' } });
      expect(await get('/t/7/x')).toEqual({ name: 'param', params: { id: '7' } });
      // Like Next.js [...slug]: one or more segments; the bare prefix needs its own index route.
      expect(await get('/api/auth')).toBe(404);
      expect(await get('/api/auth/')).toEqual({ name: 'rest', params: { path: '' } });
      expect(await get('/api/other')).toBe(404);
    } finally {
      server.stop(true);
    }
  });
});

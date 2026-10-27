import { describe, expect, test } from 'bun:test';
import { createRoutes, createFallback, type WorkerRequest } from './router';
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
});

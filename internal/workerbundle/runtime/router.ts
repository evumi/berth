import { posix } from 'node:path';
import type { FunctionContext, FunctionHandler, WorkerLifecycle, WorkerRuntime } from '@evumi/berth/worker';
import { createHost, type WorkerHost } from './host';

export const METHODS = ['GET', 'POST', 'PUT', 'DELETE', 'PATCH', 'HEAD', 'OPTIONS'] as const;
type Method = typeof METHODS[number];
export type WorkerRequest = Request & { params: Record<string, string> };
export interface RouteEntry { path: string; file: string; rest?: string; handlers: Record<string, unknown> }

// Bun's `/prefix/*` does not name the wildcard, so the catch-all value is the pathname after the
// prefix's segments, percent-decoded once (an undecodable remainder is passed through as sent).
function restParam(pattern: string, pathname: string): string {
  const depth = pattern.split('/').length - 1;
  const remainder = pathname.split('/').slice(depth).join('/');
  try { return decodeURIComponent(remainder); } catch { return remainder; }
}

// Apply the reservation before tenant interception, including encoded paths that a framework
// may decode or normalize again. Exact system endpoints are installed separately by runner.
// Every pass costs time in proportion to the path, and `%252525...` needs one per nested
// layer, so a path still encoded after MAX_DECODES counts as reserved: no real URL nests that deep.
const MAX_DECODES = 8;
export function isReservedPath(pathname: string): boolean {
  for (let pass = 0; pass <= MAX_DECODES; pass++) {
    const normalized = posix.normalize(pathname.replaceAll('\\', '/'));
    if (normalized === '/__berth' || normalized.startsWith('/__berth/')) return true;
    try {
      const decoded = decodeURIComponent(pathname);
      if (decoded === pathname) return false;
      pathname = decoded;
    } catch { return false; }
  }
  return true;
}

const PARSED_URL = Symbol('berth.url');

// Parse request.url at most once per request and share it across router dispatch and app asset lookup.
export function requestURL(request: Request): URL {
  const holder = request as Request & { [PARSED_URL]?: URL };
  let parsed = holder[PARSED_URL];
  if (!parsed) {
    parsed = new URL(request.url);
    holder[PARSED_URL] = parsed;
  }
  return parsed;
}

export function dispatch(terminal: FunctionHandler, lifecycle: WorkerLifecycle, runtime: WorkerRuntime, file: string, host: WorkerHost, rest?: { name: string; pattern: string }) {
  return async (request: WorkerRequest): Promise<Response> => {
    const url = requestURL(request);
    if (isReservedPath(url.pathname)) {
      return new Response(request.method === 'HEAD' ? null : '{"error":"Not Found"}', {
        status: 404, headers: { 'content-type': 'application/json' },
      });
    }
    const params = rest ? { ...(request.params ?? {}) } : request.params ?? {};
    if (rest) params[rest.name] = restParam(rest.pattern, url.pathname);
    if (!('params' in request) || rest) Object.defineProperty(request, 'params', { value: params, configurable: true });
    const context: FunctionContext = { request, params, query: url.searchParams, state: new Map(), runtime,
      waitUntil: host.waitUntil,
      upgradeWebSocket: (handlers, options) => host.upgradeWebSocket(request, handlers, options?.headers),
    };
    const head = (result: Response): Response => {
      if (request.method !== 'HEAD') return result;
      // Never consume a streaming GET just to answer HEAD.
      if (result.body) void result.body.cancel().catch(() => {});
      return new Response(null, { status: result.status, statusText: result.statusText, headers: result.headers });
    };
    try {
      let called = false;
      const next = async (ctx: FunctionContext = context): Promise<Response> => {
        if (called) throw new Error('next() may only be called once');
        called = true;
        // An interceptor may build its own context, also one written before these two existed.
        // upgradeWebSocket stays bound to Bun's own Request, the only one it can upgrade.
        const complete = typeof ctx.waitUntil === 'function' && typeof ctx.upgradeWebSocket === 'function' ? ctx : {
          ...ctx, waitUntil: ctx.waitUntil ?? context.waitUntil, upgradeWebSocket: ctx.upgradeWebSocket ?? context.upgradeWebSocket,
        };
        return response(await terminal(complete));
      };
      return head(response(await (lifecycle.default ? lifecycle.default(context, next) : next(context))));
    } catch (error) {
      console.error(`Worker handler failed (${file})`, error);
      if (lifecycle.onError) {
        try {
          const recovered = await lifecycle.onError(error, context);
          if (recovered !== undefined) return head(response(recovered));
        } catch (hookError) { console.error('Worker error hook failed', hookError); }
      }
      return head(Response.json({ error: 'Internal Server Error' }, { status: 500 }));
    }
  };
}

export function createFallback(lifecycle: WorkerLifecycle, runtime: WorkerRuntime, host: WorkerHost = createHost()) {
  return dispatch(() => Response.json({ error: 'Not Found' }, { status: 404 }), lifecycle, runtime, '<unmatched>', host);
}

export function response(value: unknown): Response {
  if (value instanceof Response) return value;
  if (value === undefined) return new Response(null, { status: 204 });
  if (value instanceof ReadableStream || value instanceof Blob) return new Response(value);
  if (typeof value === 'string') return new Response(value, { headers: { 'content-type': 'text/plain; charset=utf-8' } });
  return Response.json(value);
}

// A path is selected before its method, so a missing method cannot fall through to a less
// specific parameter route. The platform owns these semantics independently of Bun versions.
export function createRoutes(entries: readonly RouteEntry[], lifecycle: WorkerLifecycle = {}, runtime: WorkerRuntime = { state: new Map(), startedAt: new Date() }, host: WorkerHost = createHost()) {
  for (const name of ['default', 'onStart', 'onStop', 'onError'] as const) {
    if (lifecycle[name] !== undefined && typeof lifecycle[name] !== 'function') throw new TypeError(`__interceptor__: ${name} must be a function`);
  }
  const routes: Record<string, (request: WorkerRequest) => Promise<Response>> = {};
  for (const entry of entries) {
    const handlers: Partial<Record<Method, FunctionHandler>> = Object.create(null);
    for (const method of METHODS) {
      const candidate = entry.handlers[method];
      if (candidate !== undefined) {
        if (typeof candidate !== 'function') throw new TypeError(`${entry.file}: ${method} must be a function`);
        handlers[method] = candidate as FunctionHandler;
      }
    }
    if (!Object.keys(handlers).length) throw new TypeError(`${entry.file}: export at least one HTTP method`);
    const allowed = METHODS.filter(method => handlers[method] || method === 'OPTIONS' || (method === 'HEAD' && handlers.GET)).join(', ');
    routes[entry.path] = dispatch(async context => {
      const method = context.request.method as Method;
      const handler = handlers[method] ?? (method === 'HEAD' ? handlers.GET : undefined);
      if (!handler) {
        return new Response(null, { status: method === 'OPTIONS' ? 204 : 405, headers: { Allow: allowed } });
      }
      return handler(context);
    }, lifecycle, runtime, entry.file, host, entry.rest ? { name: entry.rest, pattern: entry.path } : undefined);
  }
  return routes;
}

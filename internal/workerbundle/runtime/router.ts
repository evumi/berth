import type { FunctionContext, FunctionHandler, WorkerLifecycle, WorkerRuntime } from '@evumi/berth/worker';

export const METHODS = ['GET', 'POST', 'PUT', 'DELETE', 'PATCH', 'HEAD', 'OPTIONS'] as const;
type Method = typeof METHODS[number];
export type WorkerRequest = Request & { params: Record<string, string> };
export interface RouteEntry { path: string; file: string; handlers: Record<string, unknown> }

function dispatch(terminal: FunctionHandler, lifecycle: WorkerLifecycle, runtime: WorkerRuntime, file: string) {
  return async (request: WorkerRequest): Promise<Response> => {
    const params = request.params ?? {};
    if (!('params' in request)) Object.defineProperty(request, 'params', { value: params });
    const context: FunctionContext = { request, params, query: new URL(request.url).searchParams, state: new Map(), runtime };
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
        return response(await terminal(ctx));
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

export function createFallback(lifecycle: WorkerLifecycle, runtime: WorkerRuntime) {
  return dispatch(() => Response.json({ error: 'Not Found' }, { status: 404 }), lifecycle, runtime, '<unmatched>');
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
export function createRoutes(entries: readonly RouteEntry[], lifecycle: WorkerLifecycle = {}, runtime: WorkerRuntime = { state: new Map(), startedAt: new Date() }) {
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
    }, lifecycle, runtime, entry.file);
  }
  return routes;
}

import { createHandler, type Handlers } from '@evumi/berth';
import type { WorkerLifecycle, WorkerRuntime } from '@evumi/berth/worker';
import { app, assets, entries, events, lifecycle as rawLifecycle } from './manifest';
import { createRoutes, createFallback, type WorkerRequest } from './router';
import { createAppFallback } from './app';
import { createHost } from './host';
import { maxConcurrency, processCount } from './settings';

const lifecycle = rawLifecycle as WorkerLifecycle;
let stopping = false;
const runtime: WorkerRuntime = { state: new Map(), startedAt: new Date() };
const host = createHost();
const limit = maxConcurrency(Bun.env);
const routes = createRoutes(entries, lifecycle, runtime, host);
// Declared before the platform endpoints are added: health checks and signed events are never
// refused for load, or a busy Worker would be taken for a dead one.
const limited = new Set(Object.keys(routes));
routes['/__berth/health'] = async request => request.method === 'GET' || request.method === 'HEAD'
  ? new Response(request.method === 'HEAD' ? null : 'OK', { headers: { 'content-type': 'text/plain' } })
  : new Response(null, { status: 405, headers: { Allow: 'GET, HEAD' } });
const handlers = events as Handlers;
for (const key of ['queue', 'alarm', 'scheduled'] as const) {
  if (handlers[key] !== undefined && typeof handlers[key] !== 'function') throw new TypeError(`events: ${key} must be a function`);
}
if (handlers.queue || handlers.alarm || handlers.scheduled) {
  const eventHandler = createHandler({ queue: handlers.queue, alarm: handlers.alarm, scheduled: handlers.scheduled });
  routes['/__berth/events'] = async request => request.method === 'POST'
    ? eventHandler(request)
    : new Response(null, { status: 405, headers: { Allow: 'POST' } });
}

const port = Number(Bun.env.PORT || 3000);
if (!Number.isInteger(port) || port < 1 || port > 65535) throw new Error('Invalid PORT');
// Existing keep-alive connections may send more requests after stop() closes the listener.
// Refuse new work while allowing handlers already running to finish before onStop.
// Health checks and signed events in progress: they take none of the places of the limit.
let exempt = 0;
const accepting = (handler: (request: WorkerRequest) => Response | Promise<Response>, limited: boolean) => async (request: WorkerRequest): Promise<Response> => {
  if (stopping) return Response.json({ error: 'Service Unavailable' }, { status: 503, headers: { Connection: 'close' } });
  // pendingRequests counts this one, and a streamed response until its last byte.
  if (limited && server.pendingRequests - exempt > limit) {
    return Response.json({ error: 'Too many concurrent requests' }, { status: 503, headers: { 'Retry-After': '1' } });
  }
  // Bun closes a connection that is silent for 10 s, also while the handler still works: slow
  // upstream calls, quiet event streams and long queue batches would be cut off. How long a
  // request may take is up to the caller, which ends it by disconnecting. The connection keeps
  // this setting afterwards; the ingress closes the ones it no longer uses.
  server.timeout(request, 0);
  if (!limited) {
    exempt++;
    try { return await handler(request); } finally { exempt--; }
  }
  const result = await handler(request);
  return host.isUpgraded(request) ? undefined as unknown as Response : result;
};
for (const path of Object.keys(routes)) routes[path] = accepting(routes[path], limited.has(path));
// Validate the app and scan assets before onStart acquires application resources.
const appFallback = app ? createAppFallback(app, assets, lifecycle, runtime, process.env, host) : null;
await lifecycle.onStart?.(runtime);
const server = Bun.serve({
  hostname: '0.0.0.0', port, routes,
  reusePort: processCount(Bun.env) > 1,
  websocket: host.websocket,
  development: false,
  maxRequestBodySize: 10 * 1024 * 1024,
  // A Git Worker's static files and framework entry take every request no route matched.
  fetch: accepting(appFallback ?? createFallback(lifecycle, runtime, host), true),
  error: () => Response.json({ error: 'Internal Server Error' }, { status: 500 }),
});
host.attach(server);
console.log(`Berth Worker listening on ${port}`);

const shutdown = async () => {
  if (stopping) return;
  stopping = true;
  // An open event stream or a stuck request keeps server.stop() waiting: onStop still gets the last
  // second. WebSockets cannot, Bun does not wait for the client's close frame.
  const served = (async () => { host.closeSockets(); await server.stop(); await host.drain(); })();
  const drain = (async () => { await Promise.race([served, Bun.sleep(7000)]); await lifecycle.onStop?.(runtime); })();
  try { await Promise.race([drain, Bun.sleep(8000)]); }
  catch (error) { console.error('Worker shutdown failed', error); }
  await server.stop(true);
  process.exit(0);
};
process.on('SIGTERM', () => void shutdown());
process.on('SIGINT', () => void shutdown());

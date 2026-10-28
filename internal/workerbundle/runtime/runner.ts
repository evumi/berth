import { createHandler, type Handlers } from '@evumi/berth';
import type { WorkerLifecycle, WorkerRuntime } from '@evumi/berth/worker';
import { app, assets, entries, events, lifecycle as rawLifecycle } from './manifest';
import { createRoutes, createFallback, type WorkerRequest } from './router';
import { createAppFallback } from './app';

const lifecycle = rawLifecycle as WorkerLifecycle;
let stopping = false;
const runtime: WorkerRuntime = { state: new Map(), startedAt: new Date() };
const routes = createRoutes(entries, lifecycle, runtime);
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
const accepting = (handler: (request: WorkerRequest) => Response | Promise<Response>) => async (request: WorkerRequest) =>
  stopping ? Response.json({ error: 'Service Unavailable' }, { status: 503, headers: { Connection: 'close' } }) : handler(request);
for (const path of Object.keys(routes)) routes[path] = accepting(routes[path]);
// Validate the app and scan assets before onStart acquires application resources.
const appFallback = app ? createAppFallback(app, assets, lifecycle, runtime) : null;
await lifecycle.onStart?.(runtime);
const server = Bun.serve({
  hostname: '0.0.0.0', port, routes,
  development: false,
  maxRequestBodySize: 10 * 1024 * 1024,
  // A Git Worker's static files and framework entry take every request no route matched.
  fetch: accepting(appFallback ?? createFallback(lifecycle, runtime)),
  error: () => Response.json({ error: 'Internal Server Error' }, { status: 500 }),
});
console.log(`Berth Worker listening on ${port}`);

const shutdown = async () => {
  if (stopping) return;
  stopping = true;
  const drain = (async () => { await server.stop(); await appFallback?.drain(); await lifecycle.onStop?.(runtime); })();
  try { await Promise.race([drain, Bun.sleep(8000)]); }
  catch (error) { console.error('Worker shutdown failed', error); }
  await server.stop(true);
  process.exit(0);
};
process.on('SIGTERM', () => void shutdown());
process.on('SIGINT', () => void shutdown());

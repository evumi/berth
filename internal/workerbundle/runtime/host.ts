import type { WorkerSocket, WorkerSocketHandlers } from '@evumi/berth/worker';

interface SocketData { handlers: WorkerSocketHandlers; socket?: WorkerSocket }
type ServerSocket = Bun.ServerWebSocket<SocketData>;

/** What one process keeps beyond a single request: background work and open WebSockets. */
export function createHost() {
  const pending = new Set<Promise<unknown>>();
  const sockets = new Set<ServerSocket>();
  const upgraded = new WeakSet<Request>();
  let server: Bun.Server<SocketData> | undefined;
  let closing = false;

  const waitUntil = (promise: Promise<unknown>): void => {
    const tracked = Promise.resolve(promise).catch(error => console.error('Worker waitUntil failed', error));
    pending.add(tracked);
    void tracked.finally(() => pending.delete(tracked));
  };

  const run = (ws: ServerSocket, call: () => unknown): void => {
    const failed = (error: unknown) => {
      console.error('Worker WebSocket handler failed', error);
      ws.close(1011, 'Internal error');
    };
    try {
      const result = call();
      if (result instanceof Promise) waitUntil(result.catch(failed));
    } catch (error) { failed(error); }
  };

  const wrap = (ws: ServerSocket): WorkerSocket => ({
    send(data) {
      if (ws.readyState !== WebSocket.OPEN) return false;
      const size = typeof data === 'string' ? data.length : data.byteLength;
      return ws.send(data as string | Bun.BufferSource) !== 0 || size === 0;
    },
    close(code, reason) { ws.close(code, reason); },
    get readyState() { return ws.readyState; },
    get bufferedAmount() { return ws.getBufferedAmount(); },
  });

  return {
    waitUntil,
    attach(value: Bun.Server<SocketData>) { server = value; },
    /** The connection already belongs to a WebSocket: Bun must not get a response for it. */
    isUpgraded: (request: Request) => upgraded.has(request),
    // The handshake is sent here rather than from the returned Response, so an interceptor that
    // rebuilds the response (new Response(body, response)) cannot lose the connection.
    upgradeWebSocket(request: Request, handlers: WorkerSocketHandlers, headers?: HeadersInit): Response {
      if (request.headers.get('upgrade')?.toLowerCase() !== 'websocket') {
        return new Response('Expected a WebSocket request', { status: 426, headers: { Upgrade: 'websocket' } });
      }
      // HEAD falls back to a GET handler, but only GET can start a WebSocket (RFC 6455 4.1).
      if (request.method !== 'GET') return new Response('Method Not Allowed', { status: 405, headers: { Allow: 'GET' } });
      if (closing || !server) return new Response('Service Unavailable', { status: 503 });
      if (!server.upgrade(request, { data: { handlers }, headers })) return new Response('Invalid WebSocket handshake', { status: 400 });
      upgraded.add(request);
      return new Response(null, { status: 101 });
    },
    websocket: {
      // Small on purpose: a slow reader must not fill a 128 MiB container. It is disconnected
      // once this much is queued for it, instead of losing messages unnoticed.
      maxPayloadLength: 1 << 20,
      backpressureLimit: 1 << 20,
      closeOnBackpressureLimit: true,
      idleTimeout: 120, // Bun pings, so this only ends connections whose client is gone.
      open(ws: ServerSocket) {
        if (closing) return ws.close(1001, 'Worker is stopping');
        sockets.add(ws);
        const socket = ws.data.socket = wrap(ws);
        run(ws, () => ws.data.handlers.open?.(socket));
      },
      message(ws: ServerSocket, data: string | Buffer) {
        const { handlers, socket } = ws.data;
        if (socket) run(ws, () => handlers.message?.(socket, data)); // none: refused in open()
      },
      close(ws: ServerSocket, code: number, reason: string) {
        if (sockets.delete(ws)) run(ws, () => ws.data.handlers.close?.(ws.data.socket!, code, reason));
      },
    },
    closeSockets() {
      closing = true;
      for (const ws of [...sockets]) ws.close(1001, 'Worker is stopping');
    },
    async drain() {
      // Tasks may register more work while settling. Called only after HTTP requests drain.
      while (pending.size) await Promise.allSettled([...pending]);
    },
  };
}

export type WorkerHost = ReturnType<typeof createHost>;

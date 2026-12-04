import { describe, expect, it, vi } from 'vitest';
import {
  BerthError,
  SandboxClient,
  createSandboxClient,
  type FetchLike,
  type SandboxExecStreamEvent,
  type WebSocketLike,
} from '../src/index.js';

interface Seen {
  method: string;
  url: string;
  headers: Record<string, string>;
  body: unknown;
}

function fakeFetch(routes: Record<string, [number, unknown?, Record<string, string>?]>) {
  const seen: Seen[] = [];
  const f: FetchLike = async (url, init) => {
    seen.push({
      method: init.method,
      url,
      headers: init.headers,
      body: init.body === undefined ? undefined : JSON.parse(init.body),
    });
    const u = new URL(url);
    const key = `${init.method} ${u.pathname}${u.search}`;
    const fallbackKey = `${init.method} ${u.pathname}`;
    const [status, body, headers] = routes[key] ?? routes[fallbackKey] ?? [404, { error: { code: 'not_found', message: 'not found' } }];
    const text = body === undefined ? null : typeof body === 'string' ? body : JSON.stringify(body);
    return new Response(status === 204 ? null : text, { status, headers });
  };
  return { f, seen, last: () => seen[seen.length - 1]! };
}

class FakeWebSocket implements WebSocketLike {
  readyState = 1;
  sent: string[] = [];
  closed = false;
  closeCalls = 0;
  private listeners = new Map<string, Array<(ev: unknown) => void>>();

  addEventListener(type: string, listener: (ev: unknown) => void): void {
    const arr = this.listeners.get(type) ?? [];
    arr.push(listener);
    this.listeners.set(type, arr);
  }

  removeEventListener(type: string, listener: (ev: unknown) => void): void {
    const arr = this.listeners.get(type);
    if (!arr) return;
    this.listeners.set(
      type,
      arr.filter((fn) => fn !== listener),
    );
  }

  send(data: string): void {
    this.sent.push(data);
  }

  close(): void {
    this.closeCalls++;
    this.closed = true;
    this.readyState = 3;
    this.emit('close', {});
  }

  emit(type: string, event: unknown): void {
    for (const fn of [...(this.listeners.get(type) ?? [])]) fn(event);
  }
}

describe('SandboxClient', () => {
  const baseUrl = 'https://panel.example.com/api/v1/';
  const orgId = 'org_1';
  const token = 'btk_sandbox_token';

  it('covers templates, lifecycle, exec, files, ports, and snapshots', async () => {
    const { f, last, seen } = fakeFetch({
      'GET /api/v1/orgs/org_1/sandboxes/templates': [200, { templates: [{ key: 'python', name: 'Python 3.13', description: 'py', image: 'python:3.13-slim', default_cpu_milli: 1000, default_memory_mb: 512, default_disk_mb: 256 }] }],
      'POST /api/v1/orgs/org_1/sandboxes': [201, { id: 'sbx_1', org_id: 'org_1', template: 'python', image: 'python:3.13-slim', status: 'running', cpu_milli: 1000, memory_mb: 512, disk_mb: 256, pids_limit: 256, network_mode: 'isolated', runtime_mode: 'runsc', rootfs_mode: 'readonly', idle_timeout_seconds: 300, last_activity_at: '2026-12-03T00:00:00Z', expires_at: '2026-12-03T00:05:00Z', hard_expires_at: '2026-12-04T00:00:00Z', created_at: '2026-12-03T00:00:00Z' }],
      'GET /api/v1/orgs/org_1/sandboxes': [200, { items: [{ id: 'sbx_1', org_id: 'org_1', image: 'python:3.13-slim', status: 'running' }] }],
      'GET /api/v1/orgs/org_1/sandboxes/sbx_1': [200, { id: 'sbx_1', org_id: 'org_1', image: 'python:3.13-slim', status: 'running', env: [{ key: 'API_KEY', last4: '9999' }] }],
      'POST /api/v1/orgs/org_1/sandboxes/sbx_1/exec': [200, { exit_code: 0, stdout: 'hello\n', stderr: '', duration_ms: 11, timed_out: false, truncated: false }],
      'PUT /api/v1/orgs/org_1/sandboxes/sbx_1/files': [200, { path: '/home/user/a.py', size: 12 }],
      'GET /api/v1/orgs/org_1/sandboxes/sbx_1/files?path=%2Fhome%2Fuser%2Fa.py&encoding=utf8': [200, { path: '/home/user/a.py', content: 'print("hi")\n', encoding: 'utf8', size: 12 }],
      'GET /api/v1/orgs/org_1/sandboxes/sbx_1/files?list=1&path=%2Fhome%2Fuser&depth=2': [200, { entries: [{ name: 'a.py', path: '/home/user/a.py', is_dir: false, size: 12, mode: '-rw-r--r--' }] }],
      'DELETE /api/v1/orgs/org_1/sandboxes/sbx_1/files': [204],
      'PATCH /api/v1/orgs/org_1/sandboxes/sbx_1/timeout': [200, { id: 'sbx_1', idle_timeout_seconds: 1200 }],
      'POST /api/v1/orgs/org_1/sandboxes/sbx_1/ports': [200, { port: { container_port: 5173, hostname: 'sbx1-5173.acme.preview.example', protected: true, created_at: '2026-12-03T00:00:00Z' }, url: 'https://sbx1-5173.acme.preview.example', access_token: 'tok_once' }],
      'DELETE /api/v1/orgs/org_1/sandboxes/sbx_1/ports/5173': [204],
      'POST /api/v1/orgs/org_1/sandboxes/sbx_1/snapshots': [201, { id: 'sbs_1', org_id: 'org_1', sandbox_id: 'sbx_1', name: 'cp1', image: 'python:3.13-slim', size_bytes: 1024, created_at: '2026-12-03T00:00:00Z' }],
      'GET /api/v1/orgs/org_1/sandboxes/snapshots': [200, { items: [{ id: 'sbs_1', org_id: 'org_1', name: 'cp1', image: 'python:3.13-slim', size_bytes: 1024, created_at: '2026-12-03T00:00:00Z' }] }],
      'DELETE /api/v1/orgs/org_1/sandboxes/snapshots/sbs_1': [204],
      'POST /api/v1/orgs/org_1/sandboxes/sbx_1/kill': [200, { id: 'sbx_1', status: 'stopped' }],
      'DELETE /api/v1/orgs/org_1/sandboxes/sbx_1': [204],
    });

    const client = createSandboxClient({ baseUrl, orgId, token, fetch: f });
    expect(client).toBeInstanceOf(SandboxClient);

    const templates = await client.templates();
    expect(templates).toHaveLength(1);
    expect(templates[0]!.key).toBe('python');

    const created = await client.create({ template: 'python', name: 'ai-run', env: { API_KEY: 'secret9999' } });
    expect(created.id).toBe('sbx_1');
    expect(last().url).toBe('https://panel.example.com/api/v1/orgs/org_1/sandboxes');
    expect(last().body).toEqual({ template: 'python', name: 'ai-run', env: { API_KEY: 'secret9999' } });

    const listed = await client.list({ status: 'running', node_id: 'node_1', limit: 5 });
    expect(listed).toHaveLength(1);
    expect(last().url).toBe('https://panel.example.com/api/v1/orgs/org_1/sandboxes?status=running&node_id=node_1&limit=5');

    const got = await client.get('sbx_1');
    expect(got.env?.[0]?.last4).toBe('9999');

    const execRes = await client.exec('sbx_1', { cmd: 'echo hello', timeout_ms: 5000 });
    expect(execRes.exit_code).toBe(0);
    expect(execRes.stdout).toBe('hello\n');

    const wr = await client.writeFile('sbx_1', { path: '/home/user/a.py', content: 'print("hi")\n', encoding: 'utf8', mode: '0644' });
    expect(wr).toEqual({ path: '/home/user/a.py', size: 12 });

    const rd = await client.readFile('sbx_1', '/home/user/a.py', { encoding: 'utf8' });
    expect(rd.content).toBe('print("hi")\n');

    const files = await client.listFiles('sbx_1', '/home/user', { depth: 2 });
    expect(files).toHaveLength(1);
    expect(files[0]!.name).toBe('a.py');

    await client.deleteFile('sbx_1', '/home/user/a.py');
    expect(last().url).toBe('https://panel.example.com/api/v1/orgs/org_1/sandboxes/sbx_1/files?path=%2Fhome%2Fuser%2Fa.py');

    const extended = await client.extendTimeout('sbx_1', 1200);
    expect(extended.idle_timeout_seconds).toBe(1200);
    expect(last().body).toEqual({ idle_timeout_seconds: 1200 });

    const portRes = await client.exposePort('sbx_1', 5173, { protected: true });
    expect(portRes.url).toBe('https://sbx1-5173.acme.preview.example');
    expect(portRes.access_token).toBe('tok_once');

    await client.unexposePort('sbx_1', 5173);
    expect(last().url).toBe('https://panel.example.com/api/v1/orgs/org_1/sandboxes/sbx_1/ports/5173');

    const snap = await client.createSnapshot('sbx_1', 'cp1');
    expect(snap.id).toBe('sbs_1');
    const snaps = await client.listSnapshots();
    expect(snaps).toHaveLength(1);
    await client.deleteSnapshot('sbs_1');

    const killed = await client.kill('sbx_1');
    expect(killed?.status).toBe('stopped');
    await client.delete('sbx_1');

    for (const s of seen) {
      expect(s.headers.authorization).toBe(`Bearer ${token}`);
    }
  });

  it('streams exec output over WebSocket and supports cancel()', async () => {
    let capturedUrl = '';
    let capturedAuth = '';
    const ws = new FakeWebSocket();

    const client = new SandboxClient({
      baseUrl: 'https://panel.example.com',
      orgId,
      token,
      webSocket: (url, init) => {
        capturedUrl = url;
        capturedAuth = init.headers.authorization ?? '';
        queueMicrotask(() => {
          ws.emit('open', {});
          ws.emit('message', { data: JSON.stringify({ type: 'stdout', data: 'line1\n' }) });
          ws.emit('message', { data: JSON.stringify({ type: 'stderr', data: 'warn\n' }) });
          ws.emit('message', { data: JSON.stringify({ type: 'exit', exit_code: 0, duration_ms: 25, timed_out: false, truncated: false }) });
        });
        return ws;
      },
    });

    const handle = client.execStream('sbx_1', { argv: ['sh', '-c', 'echo line1'] });
    const events: SandboxExecStreamEvent[] = [];
    for await (const ev of handle) {
      events.push(ev);
    }
    const final = await handle.result;

    expect(capturedUrl).toBe('wss://panel.example.com/api/v1/orgs/org_1/sandboxes/sbx_1/exec/ws');
    expect(capturedAuth).toBe(`Bearer ${token}`);
    expect(JSON.parse(ws.sent[0]!)).toEqual({ type: 'exec', argv: ['sh', '-c', 'echo line1'] });
    expect(events).toEqual([
      { type: 'stdout', data: 'line1\n' },
      { type: 'stderr', data: 'warn\n' },
      { type: 'exit', exit_code: 0, duration_ms: 25, timed_out: false, truncated: false, error_code: undefined, error_message: undefined },
    ]);
    expect(final).toMatchObject({ exit_code: 0, stdout: 'line1\n', stderr: 'warn\n', duration_ms: 25 });
  });

  it('validates arguments and surfaces panel errors', async () => {
    const { f } = fakeFetch({
      'POST /api/v1/orgs/org_1/sandboxes': [422, { error: { code: 'quota_exceeded', message: 'sandbox limit reached' } }],
    });
    const client = new SandboxClient({ baseUrl, orgId, token, fetch: f });

    await expect(client.exec('sbx_1', {})).rejects.toMatchObject({ code: 'bad_request' });
    await expect(client.exec('sbx_1', { cmd: 'ls', argv: ['ls'] })).rejects.toMatchObject({ code: 'bad_request' });
    await expect(client.exposePort('sbx_1', 70000)).rejects.toMatchObject({ code: 'bad_request' });
    await expect(client.create({ template: 'python' })).rejects.toBeInstanceOf(BerthError);
    await expect(client.create({ template: 'python' })).rejects.toMatchObject({ code: 'quota_exceeded', status: 422 });
  });

  it('rejects execStream with an error on abrupt WebSocket close without exit frame', async () => {
    const ws = new FakeWebSocket();
    const client = new SandboxClient({
      baseUrl: 'https://panel.example.com',
      orgId,
      token,
      webSocket: () => {
        queueMicrotask(() => {
          ws.emit('open', {});
          ws.emit('message', { data: JSON.stringify({ type: 'stdout', data: 'partial\n' }) });
          ws.readyState = 3;
          ws.emit('close', { code: 1006 });
        });
        return ws;
      },
    });

    const handle = client.execStream('sbx_1', { cmd: 'echo partial' });
    const events: SandboxExecStreamEvent[] = [];
    await expect(
      (async () => {
        for await (const ev of handle) {
          events.push(ev);
        }
      })(),
    ).rejects.toMatchObject({
      code: 'network',
      message: expect.stringMatching(/closed unexpectedly before exit/i),
    });
    expect(events).toEqual([{ type: 'stdout', data: 'partial\n' }]);
    await expect(handle.result).rejects.toMatchObject({
      code: 'network',
      message: expect.stringMatching(/closed unexpectedly before exit/i),
    });
  });

  it('closes WebSocket cleanly on error frame before throwing/rejecting', async () => {
    const ws = new FakeWebSocket();
    const client = new SandboxClient({
      baseUrl: 'https://panel.example.com',
      orgId,
      token,
      webSocket: () => {
        queueMicrotask(() => {
          ws.emit('open', {});
          ws.emit('message', { data: JSON.stringify({ type: 'error', code: 'conflict', message: 'already running' }) });
        });
        return ws;
      },
    });

    const handle = client.execStream('sbx_1', { cmd: 'ls' });
    const events: SandboxExecStreamEvent[] = [];
    await expect(
      (async () => {
        for await (const ev of handle) {
          events.push(ev);
        }
      })(),
    ).rejects.toMatchObject({ code: 'conflict', message: 'already running' });
    expect(events).toEqual([{ type: 'error', code: 'conflict', message: 'already running' }]);
    expect(ws.closed).toBe(true);
    expect(ws.closeCalls).toBe(1);
    await expect(handle.result).rejects.toMatchObject({ code: 'conflict', message: 'already running' });
  });

  it('cancels and closes WebSocket immediately on early for-await break', async () => {
    const ws = new FakeWebSocket();
    const client = new SandboxClient({
      baseUrl: 'https://panel.example.com',
      orgId,
      token,
      webSocket: () => {
        queueMicrotask(() => {
          ws.emit('open', {});
          ws.emit('message', { data: JSON.stringify({ type: 'stdout', data: 'chunk1\n' }) });
        });
        return ws;
      },
    });

    const handle = client.execStream('sbx_1', { cmd: 'sleep 60' });
    const events: SandboxExecStreamEvent[] = [];
    for await (const ev of handle) {
      events.push(ev);
      if (ev.type === 'stdout') break;
    }

    expect(events).toEqual([{ type: 'stdout', data: 'chunk1\n' }]);
    expect(ws.sent.map((s) => JSON.parse(s))).toEqual([
      { type: 'exec', cmd: 'sleep 60' },
      { type: 'cancel' },
    ]);
    expect(ws.closed).toBe(true);
    expect(ws.closeCalls).toBe(1);
    await expect(handle.result).rejects.toMatchObject({ code: 'network' });
  });

  it('rejects standard WHATWG globalThis.WebSocket instead of dropping bearer auth and accepts ws-compatible ctor', () => {
    const prevWS = (globalThis as Record<string, unknown>).WebSocket;
    let whatwgConstructed = 0;
    class FakeWhatwgWebSocket extends FakeWebSocket {
      constructor() {
        super();
        whatwgConstructed++;
      }
    }

    let wsCapturedUrl = '';
    let wsCapturedInit: { headers?: Record<string, string> } | undefined;
    class FakeNodeWS extends FakeWebSocket {
      constructor(url: string, init?: { headers?: Record<string, string> }) {
        super();
        wsCapturedUrl = url;
        wsCapturedInit = init;
      }
      ping(): void {
        // Node `ws` capability marker
      }
    }

    try {
      (globalThis as Record<string, unknown>).WebSocket = FakeWhatwgWebSocket;
      const client = new SandboxClient({ baseUrl: 'https://panel.example.com', orgId, token });
      expect(() => client.execStream('sbx_1', { cmd: 'echo hi' })).toThrow(BerthError);
      expect(() => client.execStream('sbx_1', { cmd: 'echo hi' })).toThrow(/WHATWG WebSocket|ws|webSocket/i);
      expect(whatwgConstructed).toBe(0);

      (globalThis as Record<string, unknown>).WebSocket = FakeNodeWS;
      const handle = client.execStream('sbx_1', { cmd: 'echo hi' });
      expect(wsCapturedUrl).toBe('wss://panel.example.com/api/v1/orgs/org_1/sandboxes/sbx_1/exec/ws');
      expect(wsCapturedInit?.headers?.authorization).toBe(`Bearer ${token}`);
      handle.close();
    } finally {
      if (prevWS === undefined) {
        delete (globalThis as Record<string, unknown>).WebSocket;
      } else {
        (globalThis as Record<string, unknown>).WebSocket = prevWS;
      }
    }
  });

  it('derives appropriate per-request timeouts for exec, create, and createSnapshot', async () => {
    const { f } = fakeFetch({
      'GET /api/v1/orgs/org_1/sandboxes/sbx_1': [200, { id: 'sbx_1', status: 'running' }],
      'POST /api/v1/orgs/org_1/sandboxes': [201, { id: 'sbx_1', status: 'running' }],
      'POST /api/v1/orgs/org_1/sandboxes/sbx_1/exec': [200, { exit_code: 0, stdout: '', stderr: '', duration_ms: 1, timed_out: false, truncated: false }],
      'POST /api/v1/orgs/org_1/sandboxes/sbx_1/snapshots': [201, { id: 'sbs_1', org_id: 'org_1', name: 'cp1', image: 'python', size_bytes: 1, created_at: '2026-12-03T00:00:00Z' }],
    });
    const client = new SandboxClient({ baseUrl, orgId, token, fetch: f });
    const delays: number[] = [];
    const origSetTimeout = globalThis.setTimeout;
    const spy = vi.spyOn(globalThis, 'setTimeout').mockImplementation(((fn: (...args: unknown[]) => void, delay?: number, ...args: unknown[]) => {
      delays.push(delay ?? 0);
      return origSetTimeout(fn, delay, ...args);
    }) as unknown as typeof globalThis.setTimeout);

    try {
      await client.get('sbx_1');
      expect(delays.pop()).toBe(90_000);

      await client.exec('sbx_1', { cmd: 'ls' });
      expect(delays.pop()).toBe(90_000);

      await client.exec('sbx_1', { cmd: 'sleep 200', timeout_ms: 300_000 });
      expect(delays.pop()).toBe(330_000);

      await client.exec('sbx_1', { cmd: 'sleep 600', timeout_ms: 600_000 });
      expect(delays.pop()).toBe(630_000);

      await client.exec('sbx_1', { cmd: 'sleep 900', timeout_ms: 900_000 });
      expect(delays.pop()).toBe(630_000);

      await client.exec('sbx_1', { cmd: 'ls', timeout_ms: 600_000 }, { timeoutMs: 12_000 });
      expect(delays.pop()).toBe(12_000);

      await client.create({ template: 'python' });
      expect(delays.pop()).toBe(330_000);

      await client.create({ template: 'python' }, { timeoutMs: 15_000 });
      expect(delays.pop()).toBe(15_000);

      await client.createSnapshot('sbx_1', 'cp1');
      expect(delays.pop()).toBe(330_000);

      const beforeSignal = delays.length;
      await client.createSnapshot('sbx_1', 'cp1', { signal: new AbortController().signal });
      expect(delays.length).toBe(beforeSignal);
    } finally {
      spy.mockRestore();
    }
  });

  it('trims IDs/paths, omits non-positive limit/depth, and supports kill reason', async () => {
    const { f, last } = fakeFetch({
      'GET /api/v1/orgs/org_1/sandboxes': [200, { items: [] }],
      'GET /api/v1/orgs/org_1/sandboxes/sbx_1': [200, { id: 'sbx_1', status: 'running' }],
      'GET /api/v1/orgs/org_1/sandboxes/sbx_1/files': [200, { entries: [], path: '/home/user/a.txt', content: 'hi' }],
      'PUT /api/v1/orgs/org_1/sandboxes/sbx_1/files': [200, { path: '/home/user/a.txt', size: 2 }],
      'POST /api/v1/orgs/org_1/sandboxes/sbx_1/kill': [200, { id: 'sbx_1', status: 'stopped' }],
    });
    const client = new SandboxClient({
      baseUrl: `  ${baseUrl}  `,
      orgId: '  org_1  ',
      token: `  ${token}  `,
      fetch: f,
    });

    await client.get('  sbx_1  ');
    expect(last().url).toBe('https://panel.example.com/api/v1/orgs/org_1/sandboxes/sbx_1');

    await client.list({ limit: 0 });
    expect(last().url).toBe('https://panel.example.com/api/v1/orgs/org_1/sandboxes');

    await client.list({ limit: -5 });
    expect(last().url).toBe('https://panel.example.com/api/v1/orgs/org_1/sandboxes');

    await client.listFiles('  sbx_1  ', '  /home/user  ', { depth: 0 });
    expect(last().url).toBe('https://panel.example.com/api/v1/orgs/org_1/sandboxes/sbx_1/files?list=1&path=%2Fhome%2Fuser');

    await client.writeFile('  sbx_1  ', { path: '  /home/user/a.txt  ', content: 'hi' });
    expect(last().body).toEqual({ path: '/home/user/a.txt', content: 'hi' });

    await client.kill('  sbx_1  ', '  oom loop  ');
    expect(last().url).toBe('https://panel.example.com/api/v1/orgs/org_1/sandboxes/sbx_1/kill');
    expect(last().body).toEqual({ reason: 'oom loop' });

    await client.kill('sbx_1', '   ');
    expect(last().body).toEqual({});

    await expect(client.get('   ')).rejects.toMatchObject({ code: 'bad_request' });
    await expect(client.readFile('sbx_1', '   ')).rejects.toMatchObject({ code: 'bad_request' });
  });
});

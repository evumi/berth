import { describe, expect, it } from 'vitest';
import { SandboxClient, SandboxDataClient, type FetchLike, type WebSocketLike } from '../src/index.js';

describe('Sandbox Platform SDK (P2b–P2f)', () => {
  it('supports project routing, pause/resume wire fields, tokens, processes, code interpreter, usage, binary stream files, streaming SSE watch and binary PTY', async () => {
    const calls: string[] = [];
    const bodies = new Map<string, string>();
    const rawBin = new Uint8Array([0x00, 0xff, 0x10, 0x89, 0x50, 0x4e, 0x47]);

    const fetchMock: FetchLike = async (url, init) => {
      calls.push(`${init?.method ?? 'GET'} ${url}`);
      if (typeof init?.body === 'string') bodies.set(url, init.body);
      const json = (obj: unknown, status = 200) =>
        ({
          status,
          headers: { get: () => 'application/json' },
          text: async () => JSON.stringify(obj),
        }) as unknown as Response;
      if (url.endsWith('/pause')) return json({ id: 'sbx_1', status: 'paused', checkpoint_state: 'local' });
      if (url.endsWith('/resume')) return json({ sandbox: { id: 'sbx_1', status: 'running' }, restored_mode: 'memory' });
      if (url.endsWith('/tokens')) {
        return json(
          {
            token: 'bst_v1.js',
            jti: 'sbt_1',
            expires_at: '2026-12-07T00:00:00Z',
            capabilities: ['files:write', 'files:read', 'watch', 'pty'],
            epoch: 1,
            data_url: 'https://sbx.example.com/v1/n/nod_1/sandboxes/sbx_1',
            fallback_url: '/api/v1/orgs/org_1/sandboxes/sbx_1',
          },
          201,
        );
      }
      if (url.endsWith('/processes')) return json({ id: 'proc_1', status: 'running', tag: 'web' }, 201);
      if (url.endsWith('/code/run')) return json({ context_id: 'ctx_1', stdout: 'ok\n', stderr: '', execution_count: 1, duration_ms: 3 });
      if (url.includes('/usage')) return json({ items: [{ external_user_id: 'u1', vcpu_seconds: 120 }] });
      if (url.includes('/files/stream') && init?.method === 'PUT') return json({ path: '/home/user/data.bin', size: 4 });
      if (url.includes('/files/stream') && init?.method === 'GET') {
        return {
          status: 200,
          headers: { get: () => 'application/octet-stream' },
          arrayBuffer: async () => rawBin.buffer.slice(rawBin.byteOffset, rawBin.byteOffset + rawBin.byteLength),
          text: async () => 'corrupted',
        } as unknown as Response;
      }
      if (url.includes('/files/watch')) {
        const encoder = new TextEncoder();
        const stream = new ReadableStream<Uint8Array>({
          start(controller) {
            controller.enqueue(encoder.encode('event: change\ndata: {"type":"modify",'));
            controller.enqueue(encoder.encode('"path":"/home/user/main.ts"}\n\n'));
            controller.close();
          },
        });
        return {
          status: 200,
          headers: { get: () => 'text/event-stream' },
          body: stream,
        } as unknown as Response;
      }
      return json({ ok: true });
    };

    const sentWS: Array<string | Uint8Array | ArrayBuffer> = [];
    const wsFactory = () => {
      const listeners = new Map<string, Array<(ev: unknown) => void>>();
      const sock: WebSocketLike = {
        readyState: 0,
        binaryType: '',
        send(d) {
          sentWS.push(d);
        },
        close() {},
        addEventListener(type, fn) {
          listeners.set(type, [...(listeners.get(type) ?? []), fn]);
        },
        removeEventListener(type, fn) {
          listeners.set(type, (listeners.get(type) ?? []).filter((f) => f !== fn));
        },
      };
      queueMicrotask(() => {
        (sock as { readyState: number }).readyState = 1;
        for (const fn of listeners.get('open') ?? []) fn({});
        for (const fn of listeners.get('message') ?? []) {
          fn({ data: JSON.stringify({ type: 'ready', shell: '/bin/sh' }) });
          fn({ data: new TextEncoder().encode('$ ').buffer });
          fn({ data: JSON.stringify({ type: 'exit', code: 7 }) });
        }
      });
      return sock;
    };

    const cli = new SandboxClient({
      baseUrl: 'https://panel.example.com',
      orgId: 'org_1',
      projectId: 'prj_1',
      token: 'bmt_1',
      fetch: fetchMock,
      webSocket: wsFactory,
    });

    const paused = await cli.pause('sbx_1', { archive: true });
    expect(paused.status).toBe('paused');
    expect(calls[0]).toContain('/orgs/org_1/projects/prj_1/sandboxes/sbx_1/pause');
    expect(JSON.parse(bodies.get('https://panel.example.com/api/v1/orgs/org_1/projects/prj_1/sandboxes/sbx_1/pause') ?? '{}')).toEqual({
      archive_to_s3: true,
    });

    const resumed = await cli.resume('sbx_1', { allow_cold_fallback: true });
    expect(resumed.restored_mode).toBe('memory');
    expect(JSON.parse(bodies.get('https://panel.example.com/api/v1/orgs/org_1/projects/prj_1/sandboxes/sbx_1/resume') ?? '{}')).toEqual({
      fallback: 'cold_start',
    });

    const tok = await cli.issueToken('sbx_1', { capabilities: ['files:write', 'files:read', 'watch', 'pty'] });
    const proc = await cli.startProcess('sbx_1', { cmd: 'node server.js', tag: 'web' });
    expect(proc.id).toBe('proc_1');

    const run = await cli.runCode('sbx_1', { code: 'print("ok")' });
    expect(run.stdout).toBe('ok\n');

    const usage = await cli.queryUsage({ granularity: 'day', group_by: 'external_user' });
    expect(usage[0]?.external_user_id).toBe('u1');

    const dc = cli.openDataClient(tok);
    expect(dc).toBeInstanceOf(SandboxDataClient);
    expect(dc.baseUrl).toBe(tok.data_url);
    const up = await dc.uploadFileStream('/home/user/data.bin', 'abcd', { mode: '0644', archiveTarGz: true });
    expect(up.size).toBe(4);
    expect(calls[calls.length - 1]).toContain('format=tar.gz');

    // C7: downloadFileStream returns exact binary bytes (Uint8Array), zero UTF-8 corruption.
    const dl = await dc.downloadFileStream('/home/user/data.bin');
    expect(dl).toBeInstanceOf(Uint8Array);
    expect(Array.from(dl)).toEqual(Array.from(rawBin));

    // C3: watchFiles streams incrementally via ReadableStream reader.
    const events = [];
    for await (const ev of dc.watchFiles('/home/user')) {
      events.push(ev);
    }
    expect(events).toEqual([{ type: 'modify', path: '/home/user/main.ts' }]);

    // C2: pty queues writes until open, sends UTF-8 Uint8Array binary frames, decodes binary frames & ready/code.
    const pty = dc.pty({ cols: 100, rows: 30 });
    pty.write('ls\n');
    pty.resize(120, 40);
    const ptyEvents = [];
    for await (const ev of pty) {
      ptyEvents.push(ev);
    }
    expect(ptyEvents).toEqual([
      { type: 'started', shell: '/bin/sh' },
      { type: 'output', data: '$ ' },
      { type: 'exit', exit_code: 7 },
    ]);
    expect(sentWS[0]).toBeInstanceOf(Uint8Array);
    expect(new TextDecoder().decode(sentWS[0] as Uint8Array)).toBe('ls\n');
    expect(sentWS).toContain(JSON.stringify({ type: 'resize', cols: 120, rows: 40 }));
  });
});

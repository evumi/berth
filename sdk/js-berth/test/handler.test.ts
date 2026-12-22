import { createHmac } from 'node:crypto';
import http from 'node:http';
import type { AddressInfo } from 'node:net';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { type AlarmInfo, type Handlers, type MessageBatch, type ScheduledController, createHandler, toNodeHandler } from '../src/index.js';

const SECRET = 'bsk_handler_test';

function signed(source: string, payload: unknown, opts: { secret?: string; t?: number; headers?: Record<string, string> } = {}): Request {
  const body = JSON.stringify(payload);
  const t = opts.t ?? Math.floor(Date.now() / 1000);
  const v1 = createHmac('sha256', opts.secret ?? SECRET).update(`${t}.${body}`).digest('hex');
  return new Request('http://app/berth', {
    method: 'POST',
    headers: { 'content-type': 'application/json', 'berth-source': source, 'berth-signature': `t=${t},v1=${v1}`, ...opts.headers },
    body,
  });
}

const batch = {
  queue: 'emails',
  messages: [
    { id: 'm1', timestamp: 1761470000000, body: { to: 'a' }, attempts: 1, contentType: 'json' },
    { id: 'm2', timestamp: 1761470000001, body: 'AAE=', attempts: 2, contentType: 'bytes' },
    { id: 'm3', timestamp: 1761470000002, body: 'hi', attempts: 1, contentType: 'text' },
  ],
};

async function run(h: Handlers, req: Request) {
  const res = await createHandler({ secret: SECRET, ...h })(req);
  const text = await res.text();
  const isJson = res.headers.get('content-type')?.startsWith('application/json');
  return { status: res.status, text, json: isJson ? JSON.parse(text) : undefined };
}

describe('queue batches', () => {
  it('decodes messages and passes env and ctx', async () => {
    let seen: MessageBatch | undefined;
    let envSeen: Record<string, string | undefined> = {};
    let waited = false;
    process.env.BERTH_HANDLER_TEST = 'yes';
    const r = await run(
      {
        async queue(b, env, ctx) {
          seen = b;
          envSeen = env;
          ctx.waitUntil(new Promise<void>((res) => setTimeout(() => ((waited = true), res()), 10)));
        },
      },
      signed('queue', batch, { headers: { 'berth-queue': 'emails' } }),
    );
    delete process.env.BERTH_HANDLER_TEST;
    expect(r).toMatchObject({ status: 200, json: { acks: [], retries: [] } }); // untouched → implicit ack by the platform
    expect(waited).toBe(true);
    expect(envSeen.BERTH_HANDLER_TEST).toBe('yes');
    expect(seen!.queue).toBe('emails');
    const [m1, m2, m3] = seen!.messages;
    expect(m1).toMatchObject({ id: 'm1', body: { to: 'a' }, attempts: 1, contentType: 'json' });
    expect(m1!.timestamp).toEqual(new Date(1761470000000));
    expect(m2!.body).toEqual(new Uint8Array([0, 1]));
    expect(m3!.body).toBe('hi');
  });

  it('reports per-message acks and retries (first call wins)', async () => {
    const r = await run(
      {
        queue(b) {
          b.messages[0]!.ack();
          b.messages[0]!.retry(); // ignored
          b.messages[1]!.retry({ delaySeconds: 30 });
          b.messages[2]!.retry();
        },
      },
      signed('queue', batch),
    );
    expect(r.json).toEqual({ acks: ['m1'], retries: [{ id: 'm2', delaySeconds: 30 }, { id: 'm3' }] });
  });

  it('reports ackAll and retryAll (the later wins)', async () => {
    expect((await run({ queue: (b) => b.ackAll() }, signed('queue', batch))).json).toEqual({ acks: [], retries: [], ackAll: true });
    const r = await run(
      {
        queue(b) {
          b.ackAll();
          b.retryAll({ delaySeconds: 60 });
          b.messages[0]!.ack();
        },
      },
      signed('queue', batch),
    );
    expect(r.json).toEqual({ acks: ['m1'], retries: [], retryAll: { delaySeconds: 60 } });
  });

  it('answers 500 when the handler throws', async () => {
    const r = await run(
      {
        queue() {
          throw new Error('smtp down');
        },
      },
      signed('queue', batch),
    );
    expect(r.status).toBe(500);
    expect(r.text).toContain('smtp down');
  });

  it('keeps acknowledgements when the handler throws', async () => {
    const logged = vi.spyOn(console, 'error').mockImplementation(() => {});
    const fail = (decide: (b: MessageBatch) => void) =>
      run(
        {
          queue(b) {
            decide(b);
            throw new Error('smtp down');
          },
        },
        signed('queue', batch),
      );
    let r = await fail((b) => {
      b.messages[0]!.ack();
      b.messages[1]!.retry({ delaySeconds: 30 });
    });
    expect(r.status).toBe(200);
    expect(r.json).toEqual({ acks: ['m1'], retries: [{ id: 'm2', delaySeconds: 30 }], retryAll: {}, failed: true });
    expect(logged).toHaveBeenCalledWith(expect.stringContaining('queue handler failed'), expect.objectContaining({ message: 'smtp down' }));
    r = await fail((b) => b.ackAll());
    expect(r.json).toEqual({ acks: [], retries: [], ackAll: true, failed: true });
    expect((await fail((b) => b.messages[0]!.retry())).status).toBe(500);
    expect(logged).toHaveBeenCalledTimes(2);
    logged.mockRestore();
  });
});

describe('alarms and cron', () => {
  it('dispatches an alarm', async () => {
    let info: AlarmInfo | undefined;
    const payload = { key: 'user-42', scheduledTime: 1761470000000, data: { kind: 'trial' }, retryCount: 1, isRetry: true };
    const r = await run({ alarm: (a) => void (info = a) }, signed('alarm', payload, { headers: { 'berth-alarm-key': 'user-42' } }));
    expect(r.status).toBe(204);
    expect(info).toEqual(payload);
    expect((await run({ alarm: () => Promise.reject(new Error('x')) }, signed('alarm', payload))).status).toBe(500);
  });

  it('dispatches a cron call', async () => {
    let ctl: ScheduledController | undefined;
    const r = await run({ scheduled: (c) => void (ctl = c) }, signed('cron', { cron: '*/5 * * * *', scheduledTime: 1761470000000, name: 'cleanup' }));
    expect(r.status).toBe(204);
    expect(ctl).toMatchObject({ cron: '*/5 * * * *', scheduledTime: 1761470000000, name: 'cleanup' });
    expect(() => ctl!.noRetry()).not.toThrow();
  });

  it('answers 404 without a handler for the source', async () => {
    expect((await run({}, signed('queue', batch))).status).toBe(404);
    expect((await run({ queue() {} }, signed('alarm', {}))).status).toBe(404);
    expect((await run({ queue() {} }, signed('cron', {}))).status).toBe(404);
    expect((await run({ queue() {} }, signed('other', {}))).status).toBe(404);
  });
});

describe('verification', () => {
  it('answers 401 on a bad or missing signature, without calling the handler', async () => {
    let called = false;
    const h: Handlers = { queue: () => void (called = true) };
    expect((await run(h, signed('queue', batch, { secret: 'bsk_other' }))).status).toBe(401);
    expect((await run(h, signed('queue', batch, { t: Math.floor(Date.now() / 1000) - 400 }))).status).toBe(401);
    const unsigned = new Request('http://app/', { method: 'POST', headers: { 'berth-source': 'queue' }, body: JSON.stringify(batch) });
    expect((await run(h, unsigned)).status).toBe(401);
    const tampered = signed('queue', batch);
    const r = await run(h, new Request(tampered.url, { method: 'POST', headers: tampered.headers, body: JSON.stringify({ ...batch, queue: 'x' }) }));
    expect(r.status).toBe(401);
    expect(called).toBe(false);
  });

  it('reads BERTH_SIGNING_SECRET by default', async () => {
    const saved = process.env.BERTH_SIGNING_SECRET;
    try {
      delete process.env.BERTH_SIGNING_SECRET;
      const h = createHandler({ queue() {} });
      expect((await h(signed('queue', batch))).status).toBe(401);
      process.env.BERTH_SIGNING_SECRET = SECRET;
      expect((await h(signed('queue', batch))).status).toBe(200);
    } finally {
      if (saved === undefined) delete process.env.BERTH_SIGNING_SECRET;
      else process.env.BERTH_SIGNING_SECRET = saved;
    }
  });
});

describe('toNodeHandler', () => {
  let server: http.Server | undefined;
  afterEach(() => new Promise<void>((r) => (server ? server.close(() => r()) : r())));

  async function serve(handler: http.RequestListener): Promise<string> {
    server = http.createServer(handler);
    await new Promise<void>((r) => server!.listen(0, '127.0.0.1', r));
    return `http://127.0.0.1:${(server.address() as AddressInfo).port}`;
  }

  async function post(base: string, req: Request) {
    const res = await fetch(base + '/berth', { method: 'POST', headers: req.headers, body: await req.text() });
    return { status: res.status, body: await res.text() };
  }

  it('reads the raw body from the stream', async () => {
    const node = toNodeHandler(createHandler({ secret: SECRET, queue: (b) => b.messages[1]!.retry({ delaySeconds: 5 }) }));
    const base = await serve((req, res) => void node(req, res));
    const r = await post(base, signed('queue', batch));
    expect(r.status).toBe(200);
    expect(JSON.parse(r.body)).toEqual({ acks: [], retries: [{ id: 'm2', delaySeconds: 5 }] });
    expect((await post(base, signed('queue', batch, { secret: 'bsk_other' }))).status).toBe(401);
  });

  it('uses a Buffer or string body set by a parser', async () => {
    const node = toNodeHandler(createHandler({ secret: SECRET, alarm() {} }));
    const raw = (body: (b: Buffer) => unknown) =>
      serve(async (req, res) => {
        const chunks: Buffer[] = [];
        for await (const c of req) chunks.push(c as Buffer);
        Object.assign(req, { body: body(Buffer.concat(chunks)) });
        void node(req, res);
      });
    const payload = { key: 'k', scheduledTime: 1, data: null, retryCount: 0, isRetry: false };
    expect((await post(await raw((b) => b), signed('alarm', payload))).status).toBe(204);
    await new Promise<void>((r) => server!.close(() => r()));
    expect((await post(await raw((b) => b.toString('utf8')), signed('alarm', payload))).status).toBe(204);
  });
});

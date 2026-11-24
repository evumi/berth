import { afterEach, describe, expect, it } from 'vitest';
import { BerthError, type FetchLike, alarm, createClient, queue } from '../src/index.js';

interface Seen {
  method: string;
  url: string;
  headers: Record<string, string>;
  body: unknown;
}

/** A fake fetch: records requests, answers from a route table ("METHOD /path" → [status, body, headers]). */
function fake(routes: Record<string, [number, unknown?, Record<string, string>?]>) {
  const seen: Seen[] = [];
  const f: FetchLike = async (url, init) => {
    seen.push({ method: init.method, url, headers: init.headers, body: init.body === undefined ? undefined : JSON.parse(init.body) });
    const path = new URL(url).pathname;
    const [status, body, headers] = routes[`${init.method} ${path}`] ?? [404, { error: { code: 'not_found', message: 'no such route' } }];
    const text = body === undefined ? null : typeof body === 'string' ? body : JSON.stringify(body);
    return new Response(status === 204 ? null : text, { status, headers });
  };
  return { f, seen, last: () => seen[seen.length - 1]! };
}

const URL_ = 'http://agent:7070';
const TOKEN = 'bcfg_test';

describe('queue producer', () => {
  it('sends JSON, text and bytes', async () => {
    const { f, last } = fake({ 'POST /v1/queues/emails/messages': [201, { id: 'msg_1', deduplicated: false }] });
    const EMAILS = createClient({ url: URL_ + '/v1/', token: TOKEN, fetch: f }).queue('emails');
    expect(await EMAILS.send({ to: 'a@b.c' }, { delaySeconds: 60, dedupId: 'd1' })).toEqual({ id: 'msg_1', deduplicated: false });
    expect(last().url).toBe(`${URL_}/v1/queues/emails/messages`);
    expect(last().headers).toMatchObject({ authorization: `Bearer ${TOKEN}`, 'content-type': 'application/json' });
    expect(last().body).toEqual({ body: { to: 'a@b.c' }, delay_seconds: 60, dedup_id: 'd1' });

    await EMAILS.send('hello', { contentType: 'text' });
    expect(last().body).toEqual({ body: 'hello', content_type: 'text' });
    await EMAILS.send('hello');
    expect(last().body).toEqual({ body: 'hello' });
    await EMAILS.send(new Uint8Array([0, 1, 255]));
    expect(last().body).toEqual({ body: 'AAH/', content_type: 'bytes' });
    await EMAILS.send(new Uint8Array([104, 105]).buffer, { contentType: 'bytes' });
    expect(last().body).toEqual({ body: 'aGk=', content_type: 'bytes' });

    await expect(EMAILS.send(42, { contentType: 'text' })).rejects.toMatchObject({ code: 'bad_request' });
    await expect(EMAILS.send('x', { contentType: 'bytes' })).rejects.toMatchObject({ code: 'bad_request' });
    await expect(EMAILS.send(undefined)).rejects.toBeInstanceOf(BerthError);
  });

  it('sends a batch', async () => {
    const { f, last } = fake({
      'POST /v1/queues/q/messages/batch': [201, { items: [{ id: 'm1', deduplicated: false }, { id: 'm0', deduplicated: true }] }],
    });
    const q = createClient({ url: URL_, token: TOKEN, fetch: f }).queue('q');
    const r = await q.sendBatch([{ body: { n: 1 }, delaySeconds: 5 }, { body: new Uint8Array([120]), dedupId: 'k' }], { delaySeconds: 30 });
    expect(r.ids).toEqual(['m1', 'm0']);
    expect(r.items[1]).toEqual({ id: 'm0', deduplicated: true });
    expect(last().body).toEqual({
      messages: [
        { body: { n: 1 }, delay_seconds: 5 },
        { body: 'eA==', content_type: 'bytes', dedup_id: 'k' },
      ],
      delay_seconds: 30,
    });
    await expect(q.sendBatch([{} as never])).rejects.toMatchObject({ code: 'bad_request' });
  });
});

describe('pull consumer', () => {
  it('pulls and acks by lease', async () => {
    const { f, last } = fake({
      'POST /v1/queues/jobs/messages/pull': [
        200,
        {
          messages: [
            { id: 'm1', lease_id: 'l1', body: { a: 1 }, content_type: 'json', attempts: 2, timestamp_ms: 1761470000000 },
            { id: 'm2', lease_id: 'l2', body: 'AAE=', content_type: 'bytes', attempts: 1, timestamp_ms: 1761470000001 },
            { id: 'm3', lease_id: 'l3', body: 'hi', content_type: 'text', attempts: 1, timestamp_ms: 1761470000002 },
          ],
        },
      ],
      'POST /v1/queues/jobs/messages/ack': [200, { acked: 2, retried: 1, dead: 0 }],
    });
    const JOBS = createClient({ url: URL_, token: TOKEN, fetch: f }).queue('jobs');
    const { messages } = await JOBS.pull({ batchSize: 5, visibilityTimeoutMs: 60_000 });
    expect(last().body).toEqual({ batch_size: 5, visibility_timeout_ms: 60_000 });
    expect(messages[0]).toEqual({ id: 'm1', leaseId: 'l1', body: { a: 1 }, contentType: 'json', attempts: 2, timestamp: 1761470000000 });
    expect(messages[1]!.body).toEqual(new Uint8Array([0, 1]));
    expect(messages[2]!.body).toBe('hi');

    await JOBS.pull();
    expect(last().body).toEqual({});

    expect(await JOBS.ack({ acks: ['l1', 'l3'], retries: [{ leaseId: 'l2', delaySeconds: 30 }] })).toEqual({ acked: 2, retried: 1, dead: 0 });
    expect(last().body).toEqual({ acks: [{ lease_id: 'l1' }, { lease_id: 'l3' }], retries: [{ lease_id: 'l2', delay_seconds: 30 }] });
    await JOBS.ack({ retries: [{ leaseId: 'l2' }] });
    expect(last().body).toEqual({ acks: [], retries: [{ lease_id: 'l2' }] });
  });
});

describe('alarms', () => {
  it('sets, gets and deletes', async () => {
    const { f, last } = fake({
      'PUT /v1/alarms/user%3A42': [200, { key: 'user:42', scheduled_time: 1761470000000, replaced: false }],
      'GET /v1/alarms/user%3A42': [200, { key: 'user:42', scheduled_time: 1761470000000, data: { kind: 'trial' } }],
      'GET /v1/alarms/rfc': [200, { key: 'rfc', scheduled_time: '2026-11-01T00:00:00Z', data: null }],
      'DELETE /v1/alarms/user%3A42': [204],
      'DELETE /v1/alarms/gone': [204],
    });
    const c = createClient({ url: URL_, token: TOKEN, fetch: f });
    const a = c.alarm('user:42');
    expect(await a.setAlarm(1761470000000, { data: { kind: 'trial' } })).toBeUndefined();
    expect(last()).toMatchObject({ method: 'PUT', body: { scheduled_time: 1761470000000, data: { kind: 'trial' } } });
    await a.setAlarm(new Date('2026-11-01T00:00:00Z'));
    expect(last().body).toEqual({ scheduled_time: Date.parse('2026-11-01T00:00:00Z') });
    await expect(a.setAlarm(Number.NaN)).rejects.toMatchObject({ code: 'bad_request' });

    expect(await a.getAlarm()).toBe(1761470000000);
    expect(await a.get()).toEqual({ key: 'user:42', scheduledTime: 1761470000000, data: { kind: 'trial' } });
    expect(await c.alarm('rfc').getAlarm()).toBe(Date.parse('2026-11-01T00:00:00Z'));
    expect(await c.alarm('nope').getAlarm()).toBe(null);
    expect(await c.alarm('nope').get()).toBe(null);

    await a.deleteAlarm();
    expect(last().method).toBe('DELETE');
    await c.alarm('gone').deleteAlarm();
  });

  it('does not hide other 404s', async () => {
    const { f } = fake({ 'GET /v1/alarms/x': [404, { error: { code: 'capability_disabled', message: 'alarms are off' } }] });
    await expect(createClient({ url: URL_, token: TOKEN, fetch: f }).alarm('x').getAlarm()).rejects.toMatchObject({ code: 'capability_disabled', status: 404 });
  });
});

describe('errors', () => {
  it('maps responses', async () => {
    const cases: [number, unknown, string][] = [
      [401, { error: { code: 'unauthorized', message: 'bad token' } }, 'unauthorized'],
      [404, { error: { code: 'capability_disabled', message: 'off' } }, 'capability_disabled'],
      [409, { error: { code: 'conflict', message: 'push queue' } }, 'conflict'],
      [413, { error: { code: 'too_large', message: 'big' } }, 'too_large'],
      [429, { error: { code: 'quota_exceeded', message: 'daily' } }, 'quota_exceeded'],
      [429, '', 'rate_limited'],
      [503, { error: { code: 'unavailable', message: 'valkey' } }, 'unavailable'],
      [507, { error: { code: 'queue_full', message: 'memory' } }, 'queue_full'],
      [502, '<html>bad gateway</html>', 'unavailable'],
    ];
    for (const [status, body, code] of cases) {
      const { f } = fake({ 'POST /v1/queues/q/messages': [status, body, { 'retry-after': '7' }] });
      const err = await createClient({ url: URL_, token: TOKEN, fetch: f })
        .queue('q')
        .send(1)
        .catch((e: unknown) => e);
      expect(err).toBeInstanceOf(BerthError);
      expect(err).toMatchObject({ status, code });
      if (status === 429) expect((err as BerthError).retryAfterMs).toBe(7000);
    }
    const { f } = fake({ 'POST /v1/queues/q/messages': [201, 'not json'] });
    await expect(createClient({ url: URL_, token: TOKEN, fetch: f }).queue('q').send(1)).rejects.toMatchObject({ code: 'invalid_response' });
  });

  it('reports network errors and timeouts without the token', async () => {
    const down: FetchLike = async () => {
      throw new TypeError('fetch failed');
    };
    const e1 = await createClient({ url: URL_, token: TOKEN, fetch: down }).queue('q').send(1).catch((e: unknown) => e);
    expect(e1).toMatchObject({ code: 'network' });
    expect(String((e1 as Error).message)).not.toContain(TOKEN);

    const hang: FetchLike = (_url, init) => new Promise((_, reject) => init.signal.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError'))));
    await expect(createClient({ url: URL_, token: TOKEN, fetch: hang, timeoutMs: 30 }).queue('q').send(1)).rejects.toMatchObject({ code: 'timeout' });
  });
});

describe('default client', () => {
  const saved = { url: process.env.BERTH_CONFIG_URL, token: process.env.BERTH_CONFIG_TOKEN, fetch: globalThis.fetch };
  afterEach(() => {
    for (const [k, v] of [
      ['BERTH_CONFIG_URL', saved.url],
      ['BERTH_CONFIG_TOKEN', saved.token],
    ] as const) {
      if (v === undefined) delete process.env[k];
      else process.env[k] = v;
    }
    globalThis.fetch = saved.fetch;
  });

  it('reads the environment lazily', async () => {
    delete process.env.BERTH_CONFIG_URL;
    delete process.env.BERTH_CONFIG_TOKEN;
    const EMAILS = queue('emails'); // module scope in an app: no env needed yet
    await expect(EMAILS.send(1)).rejects.toMatchObject({ code: 'missing_env' });

    const { f, last } = fake({
      'POST /v1/queues/emails/messages': [201, { id: 'm', deduplicated: false }],
      'DELETE /v1/alarms/k': [204],
    });
    globalThis.fetch = f as unknown as typeof fetch;
    process.env.BERTH_CONFIG_URL = URL_;
    process.env.BERTH_CONFIG_TOKEN = TOKEN;
    expect(await EMAILS.send(1)).toEqual({ id: 'm', deduplicated: false });
    expect(last().headers.authorization).toBe(`Bearer ${TOKEN}`);
    await alarm('k').deleteAlarm();
    expect(last().method).toBe('DELETE');
  });
});

describe('regional queues', () => {
  it('sends to a region, with spill, and reads where the message went', async () => {
    const { f, last } = fake({
      'POST /v1/queues/emails/messages': [201, { id: 'm1', deduplicated: false, region: 'sgp', spilled_from: 'nrt' }],
      'POST /v1/queues/emails/messages/batch': [201, { items: [{ id: 'b1', deduplicated: false, region: 'sgp' }] }],
    });
    const q = createClient({ url: URL_, token: TOKEN, fetch: f }).queue('emails');
    expect(await q.send({ n: 1 }, { region: 'sgp', spill: true, dedupId: 'd' })).toEqual({ id: 'm1', deduplicated: false, region: 'sgp', spilledFrom: 'nrt' });
    expect(last().body).toEqual({ body: { n: 1 }, dedup_id: 'd', region: 'sgp', spill: true });
    // Without options the request is what it always was, and so is the answer.
    await q.send('x', { contentType: 'text' });
    expect(last().body).toEqual({ body: 'x', content_type: 'text' });
    const r = await q.sendBatch([{ body: 1 }], { region: 'sgp', delaySeconds: 3 });
    expect(last().body).toEqual({ messages: [{ body: 1 }], delay_seconds: 3, region: 'sgp' });
    expect(r.items).toEqual([{ id: 'b1', deduplicated: false, region: 'sgp' }]);
    expect(r.ids).toEqual(['b1']);
  });

  it('pulls from a region and passes the lease back untouched', async () => {
    const { f, last } = fake({
      'POST /v1/queues/jobs/messages/pull': [200, { messages: [{ id: 'm', lease_id: 'sgp@m.1', body: 1, content_type: 'json', attempts: 1, timestamp_ms: 5 }] }],
      'POST /v1/queues/jobs/messages/ack': [200, { acked: 1, retried: 0, dead: 0 }],
    });
    const q = createClient({ url: URL_, token: TOKEN, fetch: f }).queue('jobs');
    const { messages } = await q.pull({ region: 'sgp', batchSize: 5 });
    expect(last().body).toEqual({ batch_size: 5, region: 'sgp' });
    expect(messages[0]!.leaseId).toBe('sgp@m.1');
    await q.ack({ acks: [messages[0]!.leaseId] });
    expect(last().body).toEqual({ acks: [{ lease_id: 'sgp@m.1' }], retries: [] });
  });
});

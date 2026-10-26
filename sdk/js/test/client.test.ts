import { mkdtempSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it } from 'vitest';
import { BerthConfigError, type ClientOptions, type ConfigClient, config, createClient } from '../src/index.js';
import { ConfigServer, TOKEN } from './server.js';

const unhandled: unknown[] = [];
const onUnhandled = (e: unknown) => unhandled.push(e);
beforeAll(() => void process.on('unhandledRejection', onUnhandled));
afterAll(() => {
  process.off('unhandledRejection', onUnhandled);
  expect(unhandled).toEqual([]);
});

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

async function until(cond: () => boolean, ms = 3000): Promise<void> {
  const end = Date.now() + ms;
  while (!cond()) {
    if (Date.now() > end) throw new Error('condition not met in time');
    await sleep(5);
  }
}

let srv: ConfigServer;
const clients: ConfigClient[] = [];
function client(opts: ClientOptions = {}): ConfigClient {
  const c = createClient({ url: srv.url, token: TOKEN, waitSeconds: 1, backoff: { baseMs: 20, maxMs: 200 }, ...opts });
  clients.push(c);
  return c;
}

beforeEach(async () => {
  srv = await new ConfigServer().start();
  srv.set({ flag: true, limits: { rpm: 60 } });
});
afterEach(async () => {
  for (const c of clients.splice(0)) c.close();
  await srv.stop();
});

describe('reads', () => {
  it('fetches the document once and serves later reads from memory', async () => {
    const c = client();
    const [a, b] = await Promise.all([c.get('flag'), c.getAll()]);
    expect(a).toBe(true);
    expect(b).toEqual({ flag: true, limits: { rpm: 60 } });
    expect(await c.has('limits')).toBe(true);
    expect(await c.has('nope')).toBe(false);
    expect(await c.get('nope')).toBeUndefined();
    expect(await c.getAll(['flag', 'nope'])).toEqual({ flag: true });
    expect(await c.version()).toBe(1);
    expect(await c.digest()).toBe(srv.etag.replaceAll('"', ''));
    expect(srv.seen.filter((s) => !s.wait)).toHaveLength(1);
  });

  it('returns copies so callers cannot mutate the cache', async () => {
    const c = client();
    const limits = await c.get<{ rpm: number }>('limits');
    limits!.rpm = 1;
    expect(await c.get('limits')).toEqual({ rpm: 60 });
  });

  it('accepts a base URL with a trailing slash or /v1', async () => {
    const a = client({ url: srv.url + '/' });
    const b = client({ url: srv.url + '/v1' });
    expect(await a.get('flag')).toBe(true);
    expect(await b.get('flag')).toBe(true);
    expect(srv.seen.every((s) => s.url.startsWith('/v1/config'))).toBe(true);
  });

  it('treats an empty project as {} with version 0', async () => {
    srv.doc = {};
    srv.version = 0;
    const c = client();
    expect(await c.getAll()).toEqual({});
    expect(await c.version()).toBe(0);
  });
});

describe('polling', () => {
  it('long-polls with If-None-Match and keeps the cache on 304', async () => {
    const c = client();
    const seen: unknown[] = [];
    c.subscribe((d) => seen.push(d));
    await c.get('flag');
    await until(() => srv.polls().length >= 2); // first poll ran its full 1 s wait and got 304
    expect(srv.polls()[0]!.ifNoneMatch).toBe(srv.etag);
    expect(srv.polls()[0]!.url).toBe('/v1/config?wait=1');
    expect(seen).toEqual([]);
    expect(await c.get('flag')).toBe(true);
  });

  it('wakes up on change and notifies subscribers', async () => {
    const c = client({ waitSeconds: 30 });
    const got: unknown[] = [];
    c.subscribe((d) => got.push(d));
    await c.get('flag');
    await until(() => srv.polls().length === 1);
    const t = Date.now();
    srv.set({ flag: false });
    await until(() => got.length === 1);
    expect(Date.now() - t).toBeLessThan(1000);
    expect(got[0]).toEqual({ flag: false });
    expect(await c.get('flag')).toBe(false);
    expect(await c.version()).toBe(2);
  });

  it('never has more than one poll in flight', async () => {
    const c = client({ waitSeconds: 30 });
    c.subscribe(() => {});
    c.subscribe(() => {});
    await Promise.all([c.get('a'), c.get('b'), c.getAll()]);
    await sleep(100);
    expect(srv.polls()).toHaveLength(1);
  });

  it('backs off exponentially with a cap, then recovers', async () => {
    const errors: BerthConfigError[] = [];
    const c = client({ backoff: { baseMs: 40, maxMs: 120 }, onError: (e) => errors.push(e) });
    srv.failures = Array.from({ length: 5 }, () => ({ status: 503, waitOnly: true }));
    const got: unknown[] = [];
    c.subscribe((d) => got.push(d));
    await c.get('flag');
    await until(() => srv.polls().length >= 6);
    const at = srv.polls().map((p) => p.at);
    const gaps = at.slice(1, 6).map((t, i) => t - at[i]!);
    // jitter is 50..100% of 40, 80, 120(cap), 120, 120
    expect(gaps[0]).toBeGreaterThanOrEqual(15);
    expect(gaps[0]).toBeLessThan(80);
    expect(gaps[2]).toBeGreaterThanOrEqual(55);
    for (const g of gaps) expect(g).toBeLessThan(250);
    expect(errors.map((e) => e.code)).toEqual(Array(5).fill('unavailable'));
    srv.set({ flag: 'back' });
    await until(() => got.length === 1);
  });

  it('honors Retry-After on 429', async () => {
    const errors: BerthConfigError[] = [];
    const c = client({ onError: (e) => errors.push(e) });
    srv.failures = [{ status: 429, headers: { 'retry-after': '1' }, waitOnly: true }];
    await c.get('flag');
    await until(() => srv.polls().length >= 2, 4000);
    const [a, b] = srv.polls();
    expect(b!.at - a!.at).toBeGreaterThanOrEqual(950);
    expect(errors[0]).toMatchObject({ code: 'rate_limited', status: 429, retryAfterMs: 1000 });
  });

  it('subscribe returns an unsubscribe function', async () => {
    const c = client({ waitSeconds: 30 });
    const a: unknown[] = [];
    const b: unknown[] = [];
    const offA = c.subscribe((d) => a.push(d));
    c.subscribe((d) => b.push(d));
    await c.get('flag');
    offA();
    srv.set({ v: 1 });
    await until(() => b.length === 1);
    expect(a).toEqual([]);
  });

  it('a throwing subscriber is reported and does not stop others', async () => {
    const errors: BerthConfigError[] = [];
    const c = client({ waitSeconds: 30, onError: (e) => errors.push(e) });
    const got: unknown[] = [];
    c.subscribe(() => {
      throw new Error('boom');
    });
    c.subscribe((d) => got.push(d));
    await c.get('flag');
    await until(() => srv.polls().length === 1);
    srv.set({ v: 1 });
    await until(() => got.length === 1);
    expect(errors[0]).toMatchObject({ code: 'subscriber', message: 'boom' });
  });

  it('close aborts the in-flight poll and stops polling', async () => {
    const c = client({ waitSeconds: 30 });
    await c.get('flag');
    await until(() => srv.polls().length === 1);
    c.close();
    await until(() => srv.aborted === 1);
    srv.set({ flag: 'changed' });
    await sleep(150);
    expect(srv.polls()).toHaveLength(1);
    expect(await c.get('flag')).toBe(true); // cached reads still work
  });

  it('poll: false never long-polls', async () => {
    const c = client({ poll: false });
    await c.get('flag');
    await sleep(100);
    expect(srv.polls()).toHaveLength(0);
  });
});

describe('errors', () => {
  it('401 rejects with a typed error that does not contain the token', async () => {
    const secret = 'bcfg_wrong_secret_value';
    const c = client({ token: secret });
    const err = await c.get('flag').catch((e) => e);
    expect(err).toBeInstanceOf(BerthConfigError);
    expect(err).toMatchObject({ code: 'unauthorized', status: 401 });
    expect(JSON.stringify(err) + err.message + String(err.stack)).not.toContain(secret);
  });

  it('a failed first load is retried on the next call', async () => {
    srv.failures = [{ status: 503 }];
    const c = client();
    await expect(c.get('flag')).rejects.toMatchObject({ code: 'unavailable', status: 503 });
    expect(await c.get('flag')).toBe(true);
  });

  it('missing env and no fallback is a typed error, also via subscribe', async () => {
    const errors: BerthConfigError[] = [];
    const c = createClient({ url: '', token: '', onError: (e) => errors.push(e) });
    clients.push(c);
    await expect(c.get('x')).rejects.toMatchObject({ code: 'missing_env' });
    c.subscribe(() => {});
    await until(() => errors.length === 1);
    expect(errors[0]!.code).toBe('missing_env');
  });

  it('times out a hung first request', async () => {
    const c = client({ url: 'http://10.255.255.1:9', timeoutMs: 100 });
    await expect(c.get('x')).rejects.toMatchObject({ code: expect.stringMatching(/timeout|network/) });
  });
});

describe('fallback', () => {
  const dir = mkdtempSync(join(tmpdir(), 'berth-config-'));
  const file = join(dir, 'config.json');
  writeFileSync(file, JSON.stringify({ flag: 'local' }));

  it('uses a fallback file when env vars are absent', async () => {
    const c = createClient({ url: '', token: '', fallback: file });
    clients.push(c);
    expect(await c.get('flag')).toBe('local');
    expect(await c.version()).toBe(0);
    expect(await c.digest()).toBe('');
  });

  it('uses a fallback object when the server is unreachable, then recovers', async () => {
    const errors: BerthConfigError[] = [];
    srv.failures = [{ status: 503 }];
    const c = client({ fallback: { flag: 'local' }, onError: (e) => errors.push(e) });
    const got: unknown[] = [];
    c.subscribe((d) => got.push(d));
    expect(await c.get('flag')).toBe('local');
    expect(errors[0]!.code).toBe('unavailable');
    await until(() => got.length === 1);
    expect(got[0]).toEqual({ flag: true, limits: { rpm: 60 } });
    expect(srv.polls()[0]!.ifNoneMatch).toBeUndefined();
  });

  it('does not fall back on 401', async () => {
    const c = client({ token: 'bcfg_nope', fallback: { flag: 'local' } });
    await expect(c.get('flag')).rejects.toMatchObject({ code: 'unauthorized' });
  });

  it('reports a bad fallback file as a typed error', async () => {
    const c = createClient({ url: '', token: '', fallback: join(dir, 'missing.json') });
    clients.push(c);
    await expect(c.get('x')).rejects.toMatchObject({ code: 'fallback' });
  });
});

describe('default export', () => {
  it('reads BERTH_CONFIG_URL and BERTH_CONFIG_TOKEN lazily', async () => {
    process.env.BERTH_CONFIG_URL = srv.url;
    process.env.BERTH_CONFIG_TOKEN = TOKEN;
    try {
      expect(await config.get('flag')).toBe(true);
    } finally {
      config.close();
      delete process.env.BERTH_CONFIG_URL;
      delete process.env.BERTH_CONFIG_TOKEN;
    }
  });
});

import { readFileSync } from 'node:fs';
import { describe, expect, it, vi } from 'vitest';
import { reportSecurityEvents, verifySignature } from '../src/index.js';

const secret = 'a1'.repeat(32);
const key = `wek_1.${secret}`;
const url = 'https://app.example.com/base';

const server = (status: number, body: unknown, headers: Record<string, string> = {}) =>
  vi.fn(async (_url: string, _init?: any) => new Response(typeof body === 'string' ? body : JSON.stringify(body), { status, headers }));

describe('reportSecurityEvents', () => {
  it('signs what it sends, with the key id and without the secret', async () => {
    const fetch = server(202, { accepted: 2, ignored: 0 });
    const at = new Date('2027-01-02T10:00:00Z');
    const r = await reportSecurityEvents(
      [{ type: 'signup_abuse', clientIp: '203.0.113.66', severity: 'high', count: 3, id: 'e1', at }, { type: 'invite_limit', clientIp: '2001:db8::1' }],
      { key, url, fetch: fetch as any },
    );
    expect(r).toEqual({ accepted: 2, ignored: 0 });
    const [to, init] = fetch.mock.calls[0]!;
    expect(to).toBe('https://app.example.com/_berth/security-events');
    const header = init.headers['berth-signature'] as string;
    expect(header).toMatch(/^t=\d+,k=wek_1,v1=[0-9a-f]{64}$/);
    expect(verifySignature(secret, header, init.body)).toBe(true);
    expect(JSON.stringify(init)).not.toContain(secret);
    const sent = JSON.parse(init.body);
    expect(sent[0]).toEqual({ id: 'e1', at: at.toISOString(), type: 'signup_abuse', client_ip: '203.0.113.66', severity: 'high', count: 3 });
    expect(sent[1]).toMatchObject({ severity: 'medium', count: 1 });
    expect(sent[1].id).toMatch(/^[\w.:-]{1,64}$/);
  });

  it('knows the event types of the server', () => {
    const go = readFileSync(new URL('../../../internal/core/waf_app_events.go', import.meta.url), 'utf8');
    const types = [.../wafAppEventTypes = \[\]string\{([^}]*)\}/.exec(go)![1]!.matchAll(/"(\w+)"/g)].map((m) => m[1]!);
    const src = readFileSync(new URL('../src/security.ts', import.meta.url), 'utf8');
    const own = [.../SecurityEventType = ([^;]*);/.exec(src)![1]!.matchAll(/'(\w+)'/g)].map((m) => m[1]!);
    expect(own).toEqual(types);
  });

  it('reads the key and the address from the environment, and says what is missing', async () => {
    const ev = { type: 'login_failure', clientIp: '203.0.113.66' } as const;
    await expect(reportSecurityEvents(ev)).rejects.toMatchObject({ code: 'missing_env' });
    vi.stubEnv('BERTH_SECURITY_EVENTS_KEY', key);
    await expect(reportSecurityEvents(ev)).rejects.toMatchObject({ code: 'missing_env' });
    vi.stubEnv('BERTH_PUBLIC_URL', url);
    const fetch = server(202, { accepted: 1, ignored: 0 });
    await reportSecurityEvents(ev, { fetch: fetch as any });
    expect(fetch).toHaveBeenCalledOnce();
    vi.unstubAllEnvs();
  });

  it('turns refusals into errors without the key', async () => {
    const ev = { type: 'login_failure', clientIp: '203.0.113.66' } as const;
    const limited = server(429, { error: { code: 'rate_limited', message: 'too many events' } }, { 'retry-after': '1' });
    await expect(reportSecurityEvents(ev, { key, url, fetch: limited as any })).rejects.toMatchObject({ code: 'rate_limited', status: 429, retryAfterMs: 1000 });
    const page = server(403, '<html>challenge</html>');
    await expect(reportSecurityEvents(ev, { key, url, fetch: page as any })).rejects.toMatchObject({ status: 403 });
    const err = await reportSecurityEvents(ev, { key: secret, url }).catch((e) => e);
    expect(err.code).toBe('bad_request');
    expect(err.message).not.toContain(secret);
  });
});

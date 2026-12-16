import { readFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { describe, expect, it } from 'vitest';
import { bucket10000, createFlagsClient, evaluateFlag, type EvalContext, type Flag } from '../src/index.js';

interface SharedVectors {
  buckets: { input: string; bucket: number }[];
  cases: {
    name: string;
    flag: Flag;
    context: EvalContext;
    expect: { enabled: boolean; variant: string; value: unknown; reason: string; rule_id?: string };
  }[];
}

const here = dirname(fileURLToPath(import.meta.url));
const vectors: SharedVectors = JSON.parse(readFileSync(join(here, '..', '..', 'testdata', 'flag-vectors.json'), 'utf8'));

describe('feature flags shared vectors', () => {
  it('matches all SHA-256 mod-10000 buckets', () => {
    for (const b of vectors.buckets) {
      expect(bucket10000(b.input), b.input).toBe(b.bucket);
    }
  });

  for (const tc of vectors.cases) {
    it(tc.name, () => {
      const got = evaluateFlag(tc.flag, tc.context);
      expect(got.enabled).toBe(tc.expect.enabled);
      expect(got.variant).toBe(tc.expect.variant);
      expect(got.value).toEqual(tc.expect.value);
      expect(got.reason).toBe(tc.expect.reason);
      if (tc.expect.rule_id) expect(got.rule_id).toBe(tc.expect.rule_id);
    });
  }
});

describe('createFlagsClient', () => {
  it('evaluates flags from fallback and custom fetch', async () => {
    const fb = createFlagsClient({
      fallback: {
        flags: [
          {
            key: 'beta_search',
            status: 'running',
            percentage: 0,
            salt: 'salt_0123456789abcdef',
            overrides: { u_1: 'treatment' },
          },
        ],
      },
      poll: false,
    });
    expect(await fb.isEnabled('beta_search', { subject: 'u_1' })).toBe(true);
    expect(await fb.isEnabled('beta_search', { subject: 'u_2' })).toBe(false);
    expect(await fb.getValue('missing_flag', { subject: 'u_1' }, 'fallback_val')).toBe('fallback_val');
    fb.close();

    let calls = 0;
    const remote = createFlagsClient({
      url: 'http://flags.local',
      token: 'bcfg_test_token_123456789012345678901234567890123',
      poll: false,
      fetch: async (url) => {
        calls++;
        expect(url).toBe('http://flags.local/v1/flags');
        return new Response(
          JSON.stringify({
            flags: [{ key: 'checkout_v2', status: 'completed', percentage: 100, salt: 'salt_0123456789abcdef' }],
          }),
          { status: 200, headers: { etag: '"abc123"', 'berth-flags-version': '7' } },
        );
      },
    });
    expect(await remote.isEnabled('checkout_v2', { subject: 'u_9' })).toBe(true);
    expect(await remote.version()).toBe(7);
    expect(await remote.digest()).toBe('abc123');
    expect(calls).toBe(1);
    remote.close();
    await expect(remote.isEnabled('checkout_v2', { subject: 'u_9' })).rejects.toThrow(/closed/i);
  });

  it('guards NaN and Infinity percentages safely (H8)', () => {
    const base: Flag = {
      key: 'nan_flag',
      status: 'running',
      percentage: Number.NaN,
      salt: 'salt_0123456789abcdef',
    };
    expect(evaluateFlag(base, { subject: 'u_1' }).enabled).toBe(false);
    expect(evaluateFlag({ ...base, percentage: Number.POSITIVE_INFINITY }, { subject: 'u_1' }).enabled).toBe(false);
    const ruleNaN: Flag = {
      key: 'nan_rule',
      status: 'running',
      percentage: 0,
      salt: 'salt_0123456789abcdef',
      rules: [
        {
          id: 'r1',
          conditions: [{ attribute: 'plan', op: 'eq', values: ['pro'] }],
          variant: 'treatment',
          percentage: Number.NaN,
        },
      ],
    };
    expect(evaluateFlag(ruleNaN, { subject: 'u_1', attributes: { plan: 'pro' } }).enabled).toBe(false);
  });

  it('notifies subscribers when response body changes without an ETag (M8)', async () => {
    let calls = 0;
    const remote = createFlagsClient({
      url: 'http://flags.local',
      token: 'bcfg_test_token_123456789012345678901234567890123',
      poll: true,
      retryBaseMs: 10,
      retryMaxMs: 20,
      fetch: async () => {
        calls++;
        const status = calls === 1 ? 'off' : 'completed';
        const pct = calls === 1 ? 0 : 100;
        return new Response(
          JSON.stringify({
            flags: [{ key: 'f1', status, percentage: pct, salt: 'salt_0123456789abcdef' }],
          }),
          { status: 200, headers: { 'berth-flags-version': String(calls) } },
        );
      },
    });
    const seen: string[] = [];
    const done = new Promise<void>((resolve, reject) => {
      const timer = setTimeout(() => reject(new Error(`timed out; seen=${JSON.stringify(seen)}`)), 2000);
      remote.subscribe((doc) => {
        const st = doc.flags[0]?.status;
        if (st) seen.push(st);
        if (st === 'completed') {
          clearTimeout(timer);
          resolve();
        }
      });
    });
    await done;
    expect(await remote.isEnabled('f1', { subject: 'u_1' })).toBe(true);
    expect(seen).toContain('completed');
    remote.close();
  });
});

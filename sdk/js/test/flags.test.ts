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
  });
});

import { describe, expect, it } from 'vitest';
import { type FetchLike, SandboxClient, createClient } from '../src/index.js';

/** A fetch that answers with the given statuses in turn and records the methods. */
function statuses(...list: number[]) {
  const methods: string[] = [];
  const f: FetchLike = async (_url, init) => {
    methods.push(init.method);
    const status = list.shift() ?? 500;
    return new Response(status === 204 ? null : '{}', { status });
  };
  return { f, methods };
}

const deletes: [string, (f: FetchLike) => Promise<unknown>][] = [
  ['alarm', (f) => createClient({ url: 'http://agent:7070', token: 'bcfg_test', fetch: f, retryBaseMs: 1 }).alarm('k').deleteAlarm()],
  ['sandbox', (f) => new SandboxClient({ baseUrl: 'https://panel.example', orgId: 'org_1', token: 'btk_fake', fetch: f, retryBaseMs: 1 }).delete('sbx_1')],
];

describe.each(deletes)('%s delete', (_name, run) => {
  it('succeeds when a retry finds nothing', async () => {
    const { f, methods } = statuses(502, 404);
    await expect(run(f)).resolves.toBeUndefined();
    expect(methods).toEqual(['DELETE', 'DELETE']);
  });

  it('still reports a missing resource', async () => {
    await expect(run(statuses(404).f)).rejects.toMatchObject({ status: 404 });
    await expect(run(statuses(429, 404).f)).rejects.toMatchObject({ status: 404 });
  });
});

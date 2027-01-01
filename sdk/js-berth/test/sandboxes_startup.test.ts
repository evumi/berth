import { describe, expect, it } from 'vitest';
import { SandboxClient, type FetchLike } from '../src/index.js';

describe('SandboxClient startup and update', () => {
  it('sends startup on create and patches the image under the project path', async () => {
    const seen: Array<{ method: string; url: string; body: unknown }> = [];
    const f: FetchLike = async (url, init) => {
      seen.push({ method: init.method, url, body: JSON.parse(init.body as string) });
      return new Response(
        JSON.stringify({ id: 'sbx_1', startup: { argv: ['serve'], cwd: '/home/user', restart: 'always', status: { state: 'backoff', restart_count: 2 } } }),
        { status: 200 },
      );
    };
    const client = new SandboxClient({ baseUrl: 'https://panel.example.com', orgId: 'org_1', projectId: 'prj_1', token: 'tok', fetch: f });

    const sbx = await client.create({ startup: { argv: ['serve'], env: { K: 'v' }, restart: 'on-failure' } });
    expect(sbx.startup?.status?.restart_count).toBe(2);
    await client.update(' sbx_1 ', { image: 'ghcr.io/acme/app:2', registry_credential_id: '' });

    const base = 'https://panel.example.com/api/v1/orgs/org_1/projects/prj_1/sandboxes';
    expect(seen).toEqual([
      { method: 'POST', url: base, body: { startup: { argv: ['serve'], env: { K: 'v' }, restart: 'on-failure' } } },
      { method: 'PATCH', url: `${base}/sbx_1`, body: { image: 'ghcr.io/acme/app:2', registry_credential_id: '' } },
    ]);
    await expect(client.update(' ', {})).rejects.toThrow('sandboxId');
  });
});

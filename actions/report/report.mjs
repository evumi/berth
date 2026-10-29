import { pathToFileURL } from 'node:url';

export function reportConfig(env) {
  const panel = new URL(env.BERTH_REPORT_URL);
  if (panel.protocol !== 'https:' || panel.username || panel.password || panel.search || panel.hash) throw new Error('Invalid trusted panel URL');
  const image = env.BERTH_REPORT_IMAGE;
  if (!/^[a-z0-9][a-z0-9.-]*(?::[0-9]+)?\/[a-z0-9][a-z0-9._/-]*$/.test(image)) throw new Error('Invalid image repository');
  const digest = env.BERTH_REPORT_DIGEST;
  if (!/^sha256:[a-f0-9]{64}$/.test(digest)) throw new Error('Invalid image digest');
  const sha = env.BERTH_REPORT_SHA;
  if (!/^[a-f0-9]{40}$/.test(sha)) throw new Error('Invalid built SHA');
  if (!env.BERTH_REPORT_AUDIENCE) throw new Error('Audience is required');
  for (const key of ['GITHUB_RUN_ID', 'GITHUB_RUN_ATTEMPT']) {
    if (!/^[1-9][0-9]*$/.test(env[key]) || !Number.isSafeInteger(Number(env[key]))) throw new Error('Invalid run identity');
  }
  const buildID = env.BERTH_REPORT_BUILD_ID || '';
  if (buildID && !/^[A-Za-z0-9_-]{1,128}$/.test(buildID)) throw new Error('Invalid build ID');
  return {
    url: panel.href.replace(/\/$/, '') + '/api/v1/builds/callback',
    audience: env.BERTH_REPORT_AUDIENCE,
    body: {build_id: buildID, run_id: Number(env.GITHUB_RUN_ID), run_attempt: Number(env.GITHUB_RUN_ATTEMPT), status: 'succeeded', image, digest, built_sha: sha},
  };
}

async function boundedJSON(response) {
  if (!response.ok) throw new Error(`OIDC request failed (HTTP ${response.status})`);
  const reader = response.body.getReader();
  const chunks = [];
  let size = 0;
  try {
    for (;;) {
      const {done, value} = await reader.read();
      if (done) break;
      size += value.length;
      if (size > 65536) throw new Error('OIDC response exceeds limit');
      chunks.push(value);
    }
    return JSON.parse(Buffer.concat(chunks).toString('utf8'));
  } finally {
    await reader.cancel();
  }
}

export async function report(env = process.env, request = fetch) {
  const config = reportConfig(env);
  const oidc = new URL(env.ACTIONS_ID_TOKEN_REQUEST_URL);
  if (oidc.protocol !== 'https:' || oidc.username || oidc.password || !env.ACTIONS_ID_TOKEN_REQUEST_TOKEN) throw new Error('GitHub OIDC is unavailable');
  oidc.searchParams.set('audience', config.audience);
  const response = await request(oidc, {
    headers: {Authorization: `Bearer ${env.ACTIONS_ID_TOKEN_REQUEST_TOKEN}`},
    redirect: 'error', signal: AbortSignal.timeout(30000),
  });
  const {value: token} = await boundedJSON(response);
  if (typeof token !== 'string' || !token || token.length > 65536) throw new Error('Invalid OIDC response');
  const callback = await request(config.url, {
    method: 'POST', headers: {Authorization: `Bearer ${token}`, 'Content-Type': 'application/json'},
    body: JSON.stringify(config.body), redirect: 'error', signal: AbortSignal.timeout(30000),
  });
  await callback.body?.cancel();
  if (!callback.ok) throw new Error(`Berth callback rejected (HTTP ${callback.status})`);
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  report().catch(() => {
    // Never print transport exceptions: they can contain signed URLs or credentials.
    console.error('Berth artifact report failed. Check panel configuration and callback authorization.');
    process.exitCode = 1;
  });
}

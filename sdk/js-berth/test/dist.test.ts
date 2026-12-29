// The built package loads as ESM and as CJS (the test script builds first) and verifies a vector.
import { spawn, spawnSync } from 'node:child_process';
import { readFileSync } from 'node:fs';
import { createServer } from 'node:http';
import type { AddressInfo } from 'node:net';
import { fileURLToPath } from 'node:url';
import { expect, it } from 'vitest';

const dist = (f: string) => fileURLToPath(new URL(`../dist/${f}`, import.meta.url));
const v = JSON.parse(readFileSync(new URL('../../testdata/signature-vectors.json', import.meta.url), 'utf8'))[0];
const check = `const ok = m.verifySignature(${JSON.stringify(v.secret)}, ${JSON.stringify(v.header)}, Buffer.from(${JSON.stringify(v.body_base64)}, 'base64'), { now: ${v.now} });
console.log(ok, typeof m.createClient, typeof m.queue('q').send, typeof m.alarm('k').setAlarm, typeof m.createHandler, typeof m.toNodeHandler);`;

function run(args: string[]): string {
  const r = spawnSync(process.execPath, args, { encoding: 'utf8', env: { ...process.env, BERTH_CONFIG_URL: '', BERTH_CONFIG_TOKEN: '' } });
  return (r.stdout + r.stderr).trim();
}

it('loads as ESM', () => {
  expect(run(['--input-type=module', '-e', `import * as m from ${JSON.stringify(dist('esm/index.js'))};\n${check}`])).toBe('true function function function function function');
});

it('loads as CJS', () => {
  expect(run(['-e', `const m = require(${JSON.stringify(dist('cjs/index.js'))});\n${check}`])).toBe('true function function function function function');
});

it('loads ./sandboxes subpath as ESM and CJS', () => {
  expect(run(['--input-type=module', '-e', `import * as s from ${JSON.stringify(dist('esm/sandboxes.js'))}; console.log(typeof s.createSandboxClient, typeof s.SandboxClient, typeof s.SandboxDataClient);`])).toBe('function function function');
  expect(run(['-e', `const s = require(${JSON.stringify(dist('cjs/sandboxes.js'))}); console.log(typeof s.createSandboxClient, typeof s.SandboxClient, typeof s.SandboxDataClient);`])).toBe('function function function');
});

// Node exits with code 13 when a script awaits something and only an unref'd timer is left.
it.each([
  ['client', `m.createClient({ url, token: 't', retryBaseMs: 300 }).alarm('k').getAlarm()`],
  ['sandboxes', `new m.SandboxClient({ baseUrl: url, orgId: 'org_1', token: 't', retryBaseMs: 300 }).get('sbx_1')`],
])('a script that only waits for a retry stays alive: %s', async (_name, call) => {
  let requests = 0;
  const server = createServer((_req, res) => {
    const first = requests++ === 0;
    // Closing the connection leaves the back-off as the only thing pending.
    res.writeHead(first ? 503 : 200, { 'content-type': 'application/json', connection: 'close' });
    res.end(first ? '' : '{"key":"k","scheduled_time":1}');
  });
  await new Promise<void>((resolve) => server.listen(0, '127.0.0.1', resolve));
  try {
    const url = `http://127.0.0.1:${(server.address() as AddressInfo).port}`;
    const code = `import * as m from ${JSON.stringify(dist('esm/index.js'))};\nconst url = ${JSON.stringify(url)};\nawait ${call};\nconsole.log('done');`;
    const child = spawn(process.execPath, ['--input-type=module', '-e', code]);
    let out = '';
    child.stdout.on('data', (d) => (out += d));
    const exit = await new Promise((resolve) => child.on('close', resolve));
    expect({ exit, out: out.trim(), requests }).toEqual({ exit: 0, out: 'done', requests: 2 });
  } finally {
    server.close();
  }
});

// The built package loads as ESM and as CJS (the test script builds first) and verifies a vector.
import { spawnSync } from 'node:child_process';
import { readFileSync } from 'node:fs';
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

// The background long poll must not keep a Node process alive. Runs against the built package
// (the test script builds first) in a child process, once as ESM and once as CJS.
import { spawn } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { afterEach, beforeEach, expect, it } from 'vitest';
import { ConfigServer, TOKEN } from './server.js';

const dist = (f: string) => fileURLToPath(new URL(`../dist/${f}`, import.meta.url));

let srv: ConfigServer;
beforeEach(async () => {
  srv = await new ConfigServer().start();
  srv.set({ flag: 'on' });
});
afterEach(() => srv.stop());

function run(code: string, args: string[]): Promise<{ out: string; ms: number }> {
  const t = Date.now();
  return new Promise((resolve, reject) => {
    const c = spawn(process.execPath, [...args, code], {
      env: { ...process.env, BERTH_CONFIG_URL: srv.url, BERTH_CONFIG_TOKEN: TOKEN },
    });
    let out = '';
    c.stdout.on('data', (d) => (out += d));
    c.stderr.on('data', (d) => (out += d));
    const kill = setTimeout(() => c.kill(), 15_000);
    c.on('exit', () => (clearTimeout(kill), resolve({ out, ms: Date.now() - t })));
    c.on('error', reject);
  });
}

it.each([
  ['esm', ['--input-type=module', '-e'], `import { config } from ${JSON.stringify(dist('esm/index.js'))};`],
  ['cjs', ['-e'], `const { config } = require(${JSON.stringify(dist('cjs/index.js'))});`],
])('%s: exits while a long poll is in flight', async (_name, args, imp) => {
  const code = `${imp}
config.subscribe(() => {});
config.get('flag').then((v) => console.log('flag=' + v));
setTimeout(() => {}, 300); // give the poll time to start`;
  const { out, ms } = await run(code, args);
  expect(out.trim()).toBe('flag=on');
  await new Promise((r) => setTimeout(r, 50));
  expect(srv.polls().length).toBe(1); // the poll was started, and the process still exited
  expect(ms).toBeLessThan(5000);
});

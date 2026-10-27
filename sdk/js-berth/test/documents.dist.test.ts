import { spawnSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { expect, it } from 'vitest';
const dist = (f: string) => fileURLToPath(new URL(`../dist/${f}`, import.meta.url));
it('loads the low-level documents entry in ESM and CJS without loading native drivers', () => {
  for (const [file, module] of [['esm/documents.js', true], ['cjs/documents.js', false]] as const) {
    const source = module ? `import {createDocumentStore} from ${JSON.stringify(dist(file))}; console.log(typeof createDocumentStore)` : `const {createDocumentStore} = require(${JSON.stringify(dist(file))}); console.log(typeof createDocumentStore); if (Object.keys(require.cache).some(x => x.includes('@libsql') || x.includes('libsql/index'))) process.exit(2)`;
    const result = spawnSync(process.execPath, [...(module ? ['--input-type=module'] : []), '-e', source], { encoding: 'utf8' });
    expect(result.status, result.stderr).toBe(0); expect(result.stdout.trim()).toBe('function');
  }
});

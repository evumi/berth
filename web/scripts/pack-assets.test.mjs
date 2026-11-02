import { test } from 'node:test'
import assert from 'node:assert/strict'
import { mkdtemp, mkdir, readFile, readdir, rm, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { gunzipSync } from 'node:zlib'
import { packAssets } from './pack-assets.mjs'

test('pack keeps preview intact, embeds one representation, and replaces stale output deterministically', async () => {
  const root = await mkdtemp(join(tmpdir(), 'berth-assets-'))
  try {
    await mkdir(join(root, 'assets'))
    const script = 'const greeting = "hello";\n'.repeat(100)
    await writeFile(join(root, 'assets/app-hash.js'), script)
    await writeFile(join(root, 'icon.svg'), '<svg/>')
    await writeFile(join(root, '_shell.html'), '<html>__BERTH_CSP_NONCE__</html>'.repeat(10))
    const first = await packAssets(root)
    const compressed = await readFile(join(root, 'packed/assets/app-hash.js.gz'))
    assert.equal(gunzipSync(compressed).toString(), script)
    assert.equal(await readFile(join(root, 'assets/app-hash.js'), 'utf8'), script)
    assert.deepEqual(await readdir(join(root, 'packed/assets')), ['app-hash.js.gz'])
    assert.equal(await readFile(join(root, 'packed/icon.svg'), 'utf8'), '<svg/>')
    assert.ok(first.packedBytes < first.rawBytes)
    await writeFile(join(root, 'packed/stale.js'), 'stale')
    assert.deepEqual(await packAssets(root), first)
    assert.deepEqual(await readFile(join(root, 'packed/assets/app-hash.js.gz')), compressed)
    assert.ok(!(await readdir(join(root, 'packed'))).includes('stale.js'))
    await writeFile(join(root, 'bad.gz'), 'input sidecar')
    await assert.rejects(packAssets(root), /Precompressed input/)
  } finally { await rm(root, { recursive: true, force: true }) }
})

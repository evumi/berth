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

test('pack carries the generated docs files (Markdown twins, llms.txt, JSON data) at their own paths', async () => {
  const root = await mkdtemp(join(tmpdir(), 'berth-docs-assets-'))
  try {
    await mkdir(join(root, 'docs/cli'), { recursive: true })
    await mkdir(join(root, 'docs/data/en/commands'), { recursive: true })
    const twin = '# Install the CLI\n\nbrew install evumi/berth/cli\n'.repeat(20)
    await writeFile(join(root, 'docs/cli/install.md'), twin)
    await writeFile(join(root, 'docs/data/en/commands/whoami.json'), '{"slug":"whoami"}'.repeat(40))
    await writeFile(join(root, 'llms.txt'), '# Berth\n'.repeat(40))
    await packAssets(root)
    assert.equal(gunzipSync(await readFile(join(root, 'packed/docs/cli/install.md.gz'))).toString(), twin)
    assert.deepEqual(await readdir(join(root, 'packed/docs/data/en/commands')), ['whoami.json.gz'])
    assert.ok((await readdir(join(root, 'packed'))).includes('llms.txt.gz'))
  } finally { await rm(root, { recursive: true, force: true }) }
})

test('public/fonts/OFL.txt stays in sync with src/fonts/OFL.txt for embedded font compliance', async () => {
  const src = await readFile(new URL('../src/fonts/OFL.txt', import.meta.url), 'utf8')
  const pub = await readFile(new URL('../public/fonts/OFL.txt', import.meta.url), 'utf8')
  assert.equal(pub, src)
})

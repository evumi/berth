import { test } from 'node:test'
import assert from 'node:assert/strict'
import { mkdtemp, mkdir, readFile, readdir, rm, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { brotliDecompressSync, gunzipSync } from 'node:zlib'
import { packAssets, writeLangChunks } from './pack-assets.mjs'

test('pack keeps preview intact, emits .gz and .br sidecars when smaller, and replaces stale output deterministically', async () => {
  const root = await mkdtemp(join(tmpdir(), 'berth-assets-'))
  try {
    await mkdir(join(root, 'assets'))
    const script = 'const greeting = "hello";\n'.repeat(100)
    await writeFile(join(root, 'assets/app-hash.js'), script)
    await writeFile(join(root, 'icon.svg'), '<svg/>')
    await writeFile(join(root, '_shell.html'), '<html>__BERTH_CSP_NONCE__</html>'.repeat(10))
    const first = await packAssets(root)
    const compressedGz = await readFile(join(root, 'packed/assets/app-hash.js.gz'))
    const compressedBr = await readFile(join(root, 'packed/assets/app-hash.js.br'))
    assert.equal(gunzipSync(compressedGz).toString(), script)
    assert.equal(brotliDecompressSync(compressedBr).toString(), script)
    assert.ok(compressedBr.length < compressedGz.length)
    assert.equal(await readFile(join(root, 'assets/app-hash.js'), 'utf8'), script)
    assert.deepEqual((await readdir(join(root, 'packed/assets'))).sort(), ['app-hash.js.br', 'app-hash.js.gz'])
    assert.equal(await readFile(join(root, 'packed/icon.svg'), 'utf8'), '<svg/>')
    assert.ok(first.packedBytes < first.rawBytes)
    assert.ok(first.brotliBytes > 0 && first.gzipBytes > 0)
    await writeFile(join(root, 'packed/stale.js'), 'stale')
    assert.deepEqual(await packAssets(root), first)
    assert.deepEqual(await readFile(join(root, 'packed/assets/app-hash.js.gz')), compressedGz)
    assert.deepEqual(await readFile(join(root, 'packed/assets/app-hash.js.br')), compressedBr)
    assert.ok(!(await readdir(join(root, 'packed'))).includes('stale.js'))
    await writeFile(join(root, 'bad.gz'), 'input sidecar')
    await assert.rejects(packAssets(root), /Precompressed input/)
    await rm(join(root, 'bad.gz'))
    await writeFile(join(root, 'bad.br'), 'input brotli sidecar')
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
    assert.equal(brotliDecompressSync(await readFile(join(root, 'packed/docs/cli/install.md.br'))).toString(), twin)
    assert.deepEqual((await readdir(join(root, 'packed/docs/data/en/commands'))).sort(), ['whoami.json.br', 'whoami.json.gz'])
    assert.ok((await readdir(join(root, 'packed'))).includes('llms.txt.gz'))
    assert.ok((await readdir(join(root, 'packed'))).includes('llms.txt.br'))
  } finally { await rm(root, { recursive: true, force: true }) }
})

test('public/fonts/OFL.txt stays in sync with src/fonts/OFL.txt for embedded font compliance', async () => {
  const src = await readFile(new URL('../src/fonts/OFL.txt', import.meta.url), 'utf8')
  const pub = await readFile(new URL('../public/fonts/OFL.txt', import.meta.url), 'utf8')
  assert.equal(pub, src)
})

test('writeLangChunks injects all four hashed catalog paths and is idempotent', async () => {
  const root = await mkdtemp(join(tmpdir(), 'berth-lang-chunks-'))
  try {
    await mkdir(join(root, 'assets'))
    await writeFile(join(root, 'assets/zh-aaaa1111.js'), 'export const zh = {}')
    await writeFile(join(root, 'assets/en-bbbb2222.js'), 'export const en = {}')
    await writeFile(join(root, 'assets/ja-cccc3333.js'), 'export const ja = {}')
    await writeFile(join(root, 'assets/es-dddd4444.js'), 'export const es = {}')
    // Non-catalog files with similar prefixes or different extensions must be ignored.
    await writeFile(join(root, 'assets/en-short.js'), '')
    await writeFile(join(root, 'assets/en-bbbb2222.css'), '')
    await writeFile(join(root, 'assets/index-eeee5555.js'), '')
    await writeFile(
      join(root, '_shell.html'),
      '<script>(function(){var u="__BERTH_LANG_CHUNKS__";return u})()</script>',
    )

    await writeLangChunks(root)
    const after = await readFile(join(root, '_shell.html'), 'utf8')
    assert.ok(!after.includes('__BERTH_LANG_CHUNKS__'))
    const match = after.match(/var u=(\{[^}]+\});/)
    assert.ok(match, 'injected JSON map should be present')
    assert.deepEqual(JSON.parse(match[1]), {
      zh: '/assets/zh-aaaa1111.js',
      en: '/assets/en-bbbb2222.js',
      ja: '/assets/ja-cccc3333.js',
      es: '/assets/es-dddd4444.js',
    })

    // Running again after replacement is a safe no-op.
    await writeLangChunks(root)
    assert.equal(await readFile(join(root, '_shell.html'), 'utf8'), after)
  } finally {
    await rm(root, { recursive: true, force: true })
  }
})

test('writeLangChunks rejects missing or duplicate catalog chunks', async () => {
  const root = await mkdtemp(join(tmpdir(), 'berth-lang-chunks-err-'))
  try {
    await mkdir(join(root, 'assets'))
    await writeFile(join(root, '_shell.html'), '<script>var u="__BERTH_LANG_CHUNKS__"</script>')
    await writeFile(join(root, 'assets/zh-aaaa1111.js'), '')
    await writeFile(join(root, 'assets/en-bbbb2222.js'), '')
    await writeFile(join(root, 'assets/ja-cccc3333.js'), '')
    await assert.rejects(writeLangChunks(root), /Expected one es catalog chunk, found 0/)

    await writeFile(join(root, 'assets/es-dddd4444.js'), '')
    await writeFile(join(root, 'assets/es-eeee5555.js'), '')
    await assert.rejects(writeLangChunks(root), /Expected one es catalog chunk, found 2/)
  } finally {
    await rm(root, { recursive: true, force: true })
  }
})

import { mkdir, readdir, readFile, rm, writeFile } from 'node:fs/promises'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { gzipSync } from 'node:zlib'

// The shell's boot script (src/lib/lang-boot.ts) preloads the active language's catalog; only a
// finished build knows the hashed file names.
export async function writeLangChunks(root) {
  const marker = '"__BERTH_LANG_CHUNKS__"'
  const shellPath = join(root, '_shell.html')
  const shell = await readFile(shellPath, 'utf8')
  if (!shell.includes(marker)) return
  const names = await readdir(join(root, 'assets'))
  const chunks = {}
  for (const lang of ['zh', 'en', 'ja', 'es']) {
    const found = names.filter((n) => new RegExp(`^${lang}-[\\w-]{8}\\.js$`).test(n))
    if (found.length !== 1) throw new Error(`Expected one ${lang} catalog chunk, found ${found.length}`)
    chunks[lang] = `/assets/${found[0]}`
  }
  await writeFile(shellPath, shell.replace(marker, () => JSON.stringify(chunks)))
}

// Keep Vite's normal output for preview. Existing make/release copies also carry this smaller
// subtree, which is the only part go:embed includes in the panel binary.
export async function packAssets(root) {
  const packed = join(root, 'packed')
  await rm(packed, { recursive: true, force: true })
  await mkdir(packed, { recursive: true })
  await writeFile(join(packed, '.keep'), '')
  let rawBytes = 0, packedBytes = 0
  async function visit(relative = '') {
    for (const entry of await readdir(join(root, relative), { withFileTypes: true })) {
      if (!relative && entry.name === 'packed') continue
      const name = join(relative, entry.name)
      if (entry.isDirectory()) { await visit(name); continue }
      if (!entry.isFile()) throw new Error(`Unexpected web asset: ${name}`)
      // Sidecars are generated here; accepting input sidecars could create ambiguous URLs.
      if (entry.name.endsWith('.gz')) throw new Error(`Precompressed input asset: ${name}`)
      const data = await readFile(join(root, name))
      const compressed = gzipSync(data, { level: 9 })
      const useGzip = compressed.length < data.length
      const output = join(packed, name + (useGzip ? '.gz' : ''))
      await mkdir(dirname(output), { recursive: true })
      await writeFile(output, useGzip ? compressed : data)
      rawBytes += data.length
      packedBytes += useGzip ? compressed.length : data.length
    }
  }
  await visit()
  return { rawBytes, packedBytes }
}

if (process.argv[1] === fileURLToPath(import.meta.url)) {
  const root = fileURLToPath(new URL('../dist/client', import.meta.url))
  await writeLangChunks(root)
  const { rawBytes, packedBytes } = await packAssets(root)
  console.log(`Embedded web assets: ${rawBytes} → ${packedBytes} bytes`)
}

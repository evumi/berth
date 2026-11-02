import { readFileSync } from 'node:fs'
import { createHash } from 'node:crypto'
import type { Plugin } from 'vite'

const manifest = JSON.parse(readFileSync(new URL('../../internal/panel/webui/prettier.json', import.meta.url), 'utf8')) as {
  version: string
  files: Record<string, { size: number; sha256: string }>
}

// Dev/tests keep using the installed package. Production imports only the panel's verified,
// optional same-origin resources; Rollup must never emit a second copy into the embedded UI.
export function formatterAssetsPlugin(): Plugin {
  return {
    name: 'berth:formatter-assets',
    apply: 'build',
    enforce: 'pre',
    buildStart() {
      const pkg = JSON.parse(readFileSync(new URL('../node_modules/prettier/package.json', import.meta.url), 'utf8'))
      if (pkg.version !== manifest.version) throw new Error('Formatter version differs from the integrity manifest')
      for (const [name, expected] of Object.entries(manifest.files)) {
        const bytes = readFileSync(new URL(`../node_modules/prettier/${name}`, import.meta.url))
        if (bytes.length !== expected.size || createHash('sha256').update(bytes).digest('hex') !== expected.sha256) {
          throw new Error(`Formatter integrity manifest mismatch: ${name}`)
        }
      }
    },
    resolveId(source) {
      if (!source.startsWith('prettier/')) return
      const name = source.slice('prettier/'.length) + '.mjs'
      if (!manifest.files[name]) throw new Error(`Unpinned formatter module: ${source}`)
      return { id: `/assets/vendor/prettier-${manifest.version}/${name}`, external: true }
    },
    moduleParsed(info) {
      if (/\/node_modules\/(?:\.pnpm\/[^/]+\/node_modules\/)?prettier\//.test(info.id)) {
        throw new Error(`Formatter must not be embedded: ${info.id}`)
      }
    },
  }
}

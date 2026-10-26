// Builds the toolbar and fails when the bundle grows past its budget.
import { build } from 'vite'
import { readFileSync, statSync, writeFileSync } from 'node:fs'
import { fileURLToPath, URL } from 'node:url'

const LIMIT = 25 * 1024
await build({ configFile: fileURLToPath(new URL('./vite.config.ts', import.meta.url)) })
const dir = new URL('../../internal/agent/edge/assets/', import.meta.url)
// ASCII only, so the script decodes the same whatever charset a page or proxy assumes. Non-ASCII
// text appears only inside string literals, where \uXXXX means the same character.
const js = new URL('toolbar.js', dir)
const src = readFileSync(js, 'utf8')
writeFileSync(js, src.replace(/[^\x00-\x7f]/g, (c) => '\\u' + c.charCodeAt(0).toString(16).padStart(4, '0')))
for (const f of ['toolbar.js', 'toolbar.css']) {
  if (/[^\x00-\x7f]/.test(readFileSync(new URL(f, dir), 'utf8'))) {
    console.error(`${f} contains non-ASCII characters`)
    process.exit(1)
  }
}
let total = 0
for (const f of ['toolbar.js', 'toolbar.css']) {
  const n = statSync(new URL(f, dir)).size
  total += n
  console.log(`${f.padEnd(12)} ${(n / 1024).toFixed(1)} KB`)
}
console.log(`total        ${(total / 1024).toFixed(1)} KB (limit ${LIMIT / 1024} KB)`)
if (total > LIMIT) {
  console.error('toolbar bundle is over budget')
  process.exit(1)
}

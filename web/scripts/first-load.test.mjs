// Guards what every page downloads before it can render. Needs a build (dist/client); run
// `pnpm build` first, then `pnpm test`.
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { existsSync, readFileSync, readdirSync } from 'node:fs'
import { join, posix } from 'node:path'
import { fileURLToPath } from 'node:url'
import { gzipSync } from 'node:zlib'

const root = fileURLToPath(new URL('../dist/client', import.meta.url))
const shellPath = join(root, '_shell.html')
const skip = existsSync(shellPath) ? false : 'no build in web/dist/client: run `pnpm build` to check the first load'

// Gzip bytes of the static graph plus the largest catalog, about 15% over what it was when the
// budget was last set (433 KB). Raise it only for something the first page really needs.
const BUDGET_KB = 500

const read = (file) => readFileSync(join(root, file))
const gzipKB = (file) => gzipSync(read(file), { level: 9 }).length / 1024

/** The shell's scripts and everything they import statically. */
function firstLoad() {
  const shell = readFileSync(shellPath, 'utf8')
  const seen = new Set()
  const visit = (file) => {
    if (seen.has(file)) return
    seen.add(file)
    for (const [, next] of read(file).toString().matchAll(/(?:\bimport\s*|\bfrom\s*)["'](\.\.?\/[^"']+\.js)["']/g)) {
      visit(posix.join(posix.dirname(file), next))
    }
  }
  for (const [, file] of shell.matchAll(/(?:href|src)="\/(assets\/[^"]+\.js)"/g)) visit(file)
  assert.ok(seen.size > 0, 'the shell references no script')
  return [...seen]
}

const assets = () => readdirSync(join(root, 'assets')).filter((n) => n.endsWith('.js')).map((n) => `assets/${n}`)
const isCatalog = (file) => /^assets\/(zh|en|ja|es)-[\w-]{8}\.js$/.test(file)

test('the first load carries at most one language catalog', { skip }, () => {
  assert.equal(assets().filter(isCatalog).length, 4, 'each catalog is its own chunk')
  // The active one is fetched at run time; a static import would ship it to every language.
  assert.ok(firstLoad().filter(isCatalog).length <= 1)
})

test('the console shell is not part of the first load', { skip }, () => {
  // An attribute only AppShell (components/shell.tsx) renders.
  const hasShell = (file) => read(file).includes('data-worker-shell')
  assert.ok(assets().some(hasShell), 'the marker is gone: pick another one for AppShell')
  assert.deepEqual(firstLoad().filter(hasShell), [])
})

test('the first load stays within its gzip budget', { skip }, () => {
  const scripts = firstLoad().filter((f) => !isCatalog(f))
  const size = scripts.reduce((n, f) => n + gzipKB(f), 0) + Math.max(...assets().filter(isCatalog).map(gzipKB))
  assert.ok(size <= BUDGET_KB, `first load is ${Math.round(size)} KB gzip, budget ${BUDGET_KB} KB`)
})

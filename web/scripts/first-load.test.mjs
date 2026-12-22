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

// Gzip bytes of the largest first load across languages, about 15% over what it was when the
// budget was last set (433 KB). Raise it only for something the first page really needs.
const BUDGET_KB = 500

const read = (file) => readFileSync(join(root, file))
const gzipKB = (file) => gzipSync(read(file), { level: 9 }).length / 1024

/** The shell and active catalog both load before hydration. Count their shared imports once. */
function firstLoad(catalog) {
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
  visit(catalog)
  return [...seen]
}

const assets = () => readdirSync(join(root, 'assets')).filter((n) => n.endsWith('.js')).map((n) => `assets/${n}`)
const isCatalog = (file) => /^assets\/(zh|en|ja|es)-[\w-]{8}\.js$/.test(file)
const catalogs = () => assets().filter(isCatalog)

test('the first load carries only the active language catalog', { skip }, () => {
  assert.equal(catalogs().length, 4, 'each catalog is its own chunk')
  for (const catalog of catalogs()) assert.deepEqual(firstLoad(catalog).filter(isCatalog), [catalog])
})

test('the console shell is not part of the first load', { skip }, () => {
  // An attribute only AppShell (components/shell.tsx) renders.
  const hasShell = (file) => read(file).includes('data-worker-shell')
  assert.ok(assets().some(hasShell), 'the marker is gone: pick another one for AppShell')
  for (const catalog of catalogs()) assert.deepEqual(firstLoad(catalog).filter(hasShell), [])
})

test('the first load stays within its gzip budget', { skip }, () => {
  for (const catalog of catalogs()) {
    const size = firstLoad(catalog).reduce((n, f) => n + gzipKB(f), 0)
    assert.ok(size <= BUDGET_KB, `first load with ${catalog} is ${Math.round(size)} KB gzip, budget ${BUDGET_KB} KB`)
  }
})

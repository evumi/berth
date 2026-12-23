// Guards what every page downloads before it can render. Requires a built web/dist/client
// (`pnpm build`) and fails loudly if the build artifact is missing.
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { existsSync, readFileSync, readdirSync } from 'node:fs'
import { join, posix } from 'node:path'
import { fileURLToPath } from 'node:url'
import { gzipSync } from 'node:zlib'

const root = process.env.BERTH_FIRST_LOAD_ROOT || fileURLToPath(new URL('../dist/client', import.meta.url))
const shellPath = join(root, '_shell.html')

// Gzip budgets (~15% headroom over measured values: 397 KB JS, 30 KB CSS, 9 KB HTML).
// Raise a budget only for something the first page genuinely needs.
const JS_BUDGET_KB = 460
const CSS_BUDGET_KB = 40
const HTML_BUDGET_KB = 15

const WAF_MARKERS = {
  zh: '例如：拦截旧版后台路径',
  en: 'For example, Block old admin paths',
  ja: '例：古い管理パスをブロック',
  es: 'Por ejemplo, Bloquear rutas antiguas de administración',
}

const CLOUD_COMPUTE_MARKERS = [
  '全局云算力熔断开关已开启，所有云上自动扩容与新开机器已暂停。',
  'The global cloud compute kill switch is active. All new cloud VM provisioning is paused.',
]

function requireShell() {
  assert.ok(
    existsSync(shellPath),
    `Missing build artifact ${shellPath}: run \`pnpm build\` before running scripts/first-load.test.mjs`,
  )
  return readFileSync(shellPath, 'utf8')
}

const read = (file) => readFileSync(join(root, file))
const gzipKB = (data) => gzipSync(data, { level: 9 }).length / 1024

/** The shell and active catalog both load before hydration. Count their shared imports once. */
function firstLoad(catalog) {
  const shell = requireShell()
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

function shellStylesheets() {
  const shell = requireShell()
  const files = new Set()
  for (const [, file] of shell.matchAll(/href="\/(assets\/[^"]+\.css)"/g)) files.add(file)
  assert.ok(files.size > 0, 'the shell references no stylesheet')
  return [...files]
}

const assets = () => {
  requireShell()
  return readdirSync(join(root, 'assets')).filter((n) => n.endsWith('.js')).map((n) => `assets/${n}`)
}
const isCatalog = (file) => /^assets\/(zh|en|ja|es)-[\w-]{8}\.js$/.test(file)
const catalogLang = (file) => file.match(/^assets\/(zh|en|ja|es)-/)?.[1]
const catalogs = () => assets().filter(isCatalog)

test('the built shell exists and has catalog preload paths injected', () => {
  const shell = requireShell()
  assert.ok(!shell.includes('__BERTH_LANG_CHUNKS__'), 'writeLangChunks did not replace the language chunk placeholder')
  assert.equal(catalogs().length, 4, 'each catalog is its own chunk')
  for (const catalog of catalogs()) {
    assert.ok(shell.includes(`"/${catalog}"`), `shell preload map is missing /${catalog}`)
  }
})

test('the first load carries only the active language catalog', () => {
  assert.equal(catalogs().length, 4, 'each catalog is its own chunk')
  for (const catalog of catalogs()) assert.deepEqual(firstLoad(catalog).filter(isCatalog), [catalog])
})

test('non-active waf-rules translations do not leak into the first load', () => {
  const allAssets = assets()
  for (const [lang, marker] of Object.entries(WAF_MARKERS)) {
    assert.ok(allAssets.some((f) => read(f).includes(marker)), `waf-rules marker for ${lang} is missing from build`)
  }
  for (const catalog of catalogs()) {
    const activeLang = catalogLang(catalog)
    const files = firstLoad(catalog)
    assert.ok(files.some((f) => read(f).includes(WAF_MARKERS[activeLang])), `${catalog} is missing its own waf-rules copy`)
    for (const [lang, marker] of Object.entries(WAF_MARKERS)) {
      if (lang === activeLang) continue
      assert.deepEqual(
        files.filter((f) => read(f).includes(marker)),
        [],
        `${catalog} leaked ${lang} waf-rules copy into first load`,
      )
    }
  }
})

test('cloud-compute texts do not leak into the first load', () => {
  const allAssets = assets()
  for (const marker of CLOUD_COMPUTE_MARKERS) {
    assert.ok(allAssets.some((f) => read(f).includes(marker)), 'cloud-compute marker is missing from build')
  }
  for (const catalog of catalogs()) {
    const files = firstLoad(catalog)
    for (const marker of CLOUD_COMPUTE_MARKERS) {
      assert.deepEqual(
        files.filter((f) => read(f).includes(marker)),
        [],
        `${catalog} leaked cloud-compute copy into first load`,
      )
    }
  }
})

test('the console shell and @tanstack/react-table are not part of the first load', () => {
  const allAssets = assets()
  // An attribute only AppShell (components/shell.tsx) renders.
  const hasShell = (file) => read(file).includes('data-worker-shell')
  assert.ok(allAssets.some(hasShell), 'the marker is gone: pick another one for AppShell')
  // Core table hook only needed on pages rendering DataTable (not PageSkeleton).
  const hasReactTable = (file) => read(file).includes('getCoreRowModel')
  assert.ok(allAssets.some(hasReactTable), 'the marker is gone: pick another one for @tanstack/react-table')
  for (const catalog of catalogs()) {
    const files = firstLoad(catalog)
    assert.deepEqual(files.filter(hasShell), [], `${catalog} leaked AppShell into first load`)
    assert.deepEqual(files.filter(hasReactTable), [], `${catalog} leaked @tanstack/react-table into first load`)
  }
})

test('the first load stays within its JS, CSS, and HTML gzip budgets', () => {
  const htmlSize = gzipKB(Buffer.from(requireShell(), 'utf8'))
  assert.ok(htmlSize <= HTML_BUDGET_KB, `_shell.html is ${htmlSize.toFixed(1)} KB gzip, budget ${HTML_BUDGET_KB} KB`)

  const cssSize = shellStylesheets().reduce((n, f) => n + gzipKB(read(f)), 0)
  assert.ok(cssSize <= CSS_BUDGET_KB, `first-load CSS is ${cssSize.toFixed(1)} KB gzip, budget ${CSS_BUDGET_KB} KB`)

  for (const catalog of catalogs()) {
    const jsSize = firstLoad(catalog).reduce((n, f) => n + gzipKB(read(f)), 0)
    assert.ok(jsSize <= JS_BUDGET_KB, `first-load JS with ${catalog} is ${Math.round(jsSize)} KB gzip, budget ${JS_BUDGET_KB} KB`)
  }
})

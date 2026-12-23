import { defineConfig, type Plugin } from 'vite'
import { tanstackStart } from '@tanstack/react-start/plugin/vite'
import viteReact from '@vitejs/plugin-react'
import tailwindcss from '@tailwindcss/vite'
import { execFileSync } from 'node:child_process'
import { readFileSync } from 'node:fs'
import { fileURLToPath, URL } from 'node:url'
import { workerTypesPlugin } from './scripts/worker-types'
import { formatterAssetsPlugin } from './scripts/formatter-assets'

const here = (p: string) => fileURLToPath(new URL(p, import.meta.url))

const RELEASE_TAG_RE =
  /^v(?:0|[1-9]\d*)\.(?:0|[1-9]\d*)\.(?:0|[1-9]\d*)(?:-(?:0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*)(?:\.(?:0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*))*)?$/

const isValidReleaseTag = (v: unknown): v is string =>
  typeof v === 'string' && v.trim() !== '' && v.trim() !== 'v0.0.0-ci' && RELEASE_TAG_RE.test(v.trim())

function parseReleaseTag(tag: string) {
  const body = tag.slice(1)
  const dash = body.indexOf('-')
  const core = dash === -1 ? body : body.slice(0, dash)
  const pre = dash === -1 ? [] : body.slice(dash + 1).split('.')
  const [major, minor, patch] = core.split('.').map(Number)
  return { major: major!, minor: minor!, patch: patch!, pre }
}

function compareReleaseTags(aTag: string, bTag: string): number {
  const a = parseReleaseTag(aTag)
  const b = parseReleaseTag(bTag)
  if (a.major !== b.major) return a.major - b.major
  if (a.minor !== b.minor) return a.minor - b.minor
  if (a.patch !== b.patch) return a.patch - b.patch
  if (a.pre.length === 0 && b.pre.length === 0) return 0
  if (a.pre.length === 0) return 1
  if (b.pre.length === 0) return -1
  const len = Math.min(a.pre.length, b.pre.length)
  for (let i = 0; i < len; i++) {
    const ap = a.pre[i]!
    const bp = b.pre[i]!
    if (ap === bp) continue
    const aNum = /^\d+$/.test(ap)
    const bNum = /^\d+$/.test(bp)
    if (aNum && bNum) return Number(ap) - Number(bp)
    if (aNum !== bNum) return aNum ? -1 : 1
    return ap < bp ? -1 : 1
  }
  return a.pre.length - b.pre.length
}

// Resolves the latest release tag at build time so homepage/docs install commands never stay stuck
// on a vX.Y.Z placeholder: BERTH_RELEASE_VERSION -> VERSION -> latest git tag -> docs/commands.json -> vX.Y.Z.
function resolveReleaseVersion(): string {
  for (const cand of [process.env.BERTH_RELEASE_VERSION, process.env.VERSION]) {
    if (isValidReleaseTag(cand)) return cand.trim()
  }
  try {
    const out = execFileSync('git', ['tag', '--list', 'v*'], {
      cwd: here('..'),
      encoding: 'utf8',
      stdio: ['ignore', 'pipe', 'ignore'],
      env: {
        ...process.env,
        GIT_CONFIG_GLOBAL: process.platform === 'win32' ? 'NUL' : '/dev/null',
        GIT_CONFIG_NOSYSTEM: '1',
      },
      timeout: 3000,
    })
    const valid = out
      .split('\n')
      .map((line) => line.trim())
      .filter((tag) => isValidReleaseTag(tag))
    const stable = valid.filter((tag) => !tag.includes('-')).sort((a, b) => compareReleaseTags(b, a))
    if (stable[0]) return stable[0]
    const prerelease = valid.sort((a, b) => compareReleaseTags(b, a))
    if (prerelease[0]) return prerelease[0]
  } catch {
    // Source archives without .git fall through to generated docs/commands.json.
  }
  try {
    const raw = JSON.parse(readFileSync(here('./public/docs/commands.json'), 'utf8')) as { version?: unknown }
    if (isValidReleaseTag(raw?.version)) return raw.version.trim()
  } catch {
    // docs-data may not be generated yet during standalone dev/typecheck
  }
  return 'vX.Y.Z'
}

// Route module failures use Berth's single recovery guard. Replace only the router's internal
// lazy component helper; all its public imports and other implementation modules stay intact.
function routeLazyRecovery(): Plugin {
  const target = here('./src/lib/lazy-route-component.tsx')
  return {
    name: 'berth:route-lazy-recovery',
    enforce: 'pre',
    resolveId(source, importer) {
      if (!/^\.\/lazyRouteComponent(?:\.js|\.tsx)?$/.test(source)) return null
      if (!importer || !/\/node_modules\/@tanstack\/react-router\/(?:dist\/esm|src)\//.test(importer.replace(/\\/g, '/'))) return null
      return target
    },
  }
}

// The diff view (@pierre/diffs) creates <style> elements for its theme inside a shadow root. The
// panel's CSP admits <style> only with the response nonce, so two of its tiny helper modules are
// swapped for copies that add it (src/lib/highlight/diffs-style.ts).
function diffsStyleNonce(): Plugin {
  const target = here('./src/lib/highlight/diffs-style.ts')
  return {
    name: 'berth:diffs-style-nonce',
    enforce: 'pre',
    resolveId(source, importer) {
      if (!importer?.includes('@pierre/diffs') && !importer?.includes('@pierre+diffs')) return null
      if (/\/utils\/(hostTheme|createUnsafeCSSStyleNode)\.js$/.test(source)) return target
      return null
    },
  }
}

// The diff view runs on the Highlights engine with our own theme (src/components/code-diff-impl.tsx).
// Its Shiki backend and built-in theme catalogs are then unreachable, yet their lazy imports would
// still emit ~14 MB of grammar chunks into the panel binary; point them at empty modules.
function diffsWithoutShiki(): Plugin {
  const STUB = '\0berth:unbundled'
  const SHIKI_BACKEND = '\0berth:shiki-backend'
  const lazy = new Set(['shiki/langs', 'shiki/core', '@pierre/theming/themes', '@pierre/highlights/themes/loader'])
  const fromPierre = (importer?: string) => !!importer && /@pierre[+/](diffs|theming)/.test(importer)
  return {
    name: 'berth:diffs-without-shiki',
    enforce: 'pre',
    resolveId(source, importer) {
      if (!fromPierre(importer)) return null
      if (source === './backends/shiki.js') return SHIKI_BACKEND
      if (lazy.has(source)) return STUB
      return null
    },
    load(id) {
      if (id === STUB) return 'export {}'
      if (id === SHIKI_BACKEND)
        return `export class ShikiHighlighter { constructor() { throw new Error('the Shiki backend is not bundled; use preferredHighlighter: "highlights"') } }`
      return null
    },
  }
}

// A feature's texts keep their four languages side by side in one file, and each catalog
// (src/i18n/zh.ts, ...) takes its own from it. As one module that file would sit in a chunk every
// catalog loads, all four languages of it; a copy per catalog (including transitive imports
// within src/i18n/) is tree-shaken to what that catalog uses.
export function textsPerCatalog(): Plugin {
  const catalogEntry = /\/src\/i18n\/(zh|en|ja|es)\.ts$/
  const catalogModule = /\/src\/i18n\/.+\?catalog=(zh|en|ja|es)$/
  const sharedI18n = /\/src\/i18n\/(?:index\.tsx?|(?:zh|en|ja|es)\.ts)$/
  return {
    name: 'berth:texts-per-catalog',
    apply: 'build',
    enforce: 'pre',
    async resolveId(source, importer, options) {
      if (!importer) return null
      const normalizedImporter = importer.replace(/\\/g, '/')
      const lang =
        catalogEntry.exec(normalizedImporter)?.[1] ??
        catalogModule.exec(normalizedImporter)?.[1]
      if (!lang || (!source.startsWith('./') && !source.startsWith('../') && !source.startsWith('@/i18n/'))) return null
      const cleanImporter = importer.replace(/\?.*$/, '')
      const module = await this.resolve(source, cleanImporter, { ...options, skipSelf: true })
      if (!module || module.external) return null
      const normalizedTarget = module.id.replace(/\\/g, '/')
      if (!normalizedTarget.includes('/src/i18n/') || normalizedTarget.includes('?') || sharedI18n.test(normalizedTarget)) {
        return null
      }
      return `${module.id}?catalog=${lang}`
    },
  }
}

// The panel serves the built SPA itself, so the build only needs the static shell + assets
// (dist/client). Nothing from dist/server is used at runtime.
export default defineConfig({
  define: {
    __BERTH_RELEASE_VERSION__: JSON.stringify(resolveReleaseVersion()),
  },
  worker: { format: 'es', plugins: () => [workerTypesPlugin(), formatterAssetsPlugin()] },
  resolve: {
    alias: [
      { find: '@', replacement: here('./src') },
      // The highlighter's package root inlines its WebAssembly as base64 JavaScript. We load its
      // plain entry and the .wasm file instead (smaller, compiled while it streams, served from
      // our own assets under the panel's CSP), and point the bare import at that loader so the
      // diff view shares the one engine.
      { find: /^@pierre\/highlights$/, replacement: here('./src/lib/highlight/pierre.ts') },
      { find: /^@pierre\/highlights\/dist\/(.*)$/, replacement: here('./node_modules/@pierre/highlights/dist/') + '$1' },
    ],
  },
  optimizeDeps: {
    // Pre-bundling would bypass the resolver above in `vite dev`.
    exclude: ['@pierre/diffs', '@pierre/highlights', '@tanstack/react-router'],
    // ...so their CommonJS dependencies need converting explicitly.
    include: ['@pierre/diffs > lru_map'],
    // The browser suite (VITE_MOCK) reaches lazily imported deps (typescript) mid-run; finding one
    // then re-optimizes and reloads every open page. Scan all sources up front instead.
    entries: process.env.VITE_MOCK ? ['src/**/*.{ts,tsx}'] : undefined,
  },
  server: {
    port: 5173,
    strictPort: true,
    // The mock Telegram widget preview imports the panel's template (src/mock/telegram-widget.ts).
    fs: { allow: [here('.'), here('../internal/panel/notify/widget.html')] },
    // The browser suite (VITE_MOCK) visits every route; compile them up front, not per first visit.
    warmup: process.env.VITE_MOCK ? { clientFiles: ['./src/routes/**/*.tsx', './src/components/**/*.tsx'] } : undefined,
    proxy: {
      // BERTH_API_URL: macOS takes :7000 for AirPlay, so a local panel may listen elsewhere.
      '/api': { target: process.env.BERTH_API_URL ?? 'http://127.0.0.1:7000', changeOrigin: false, ws: true },
    },
  },
  build: {
    // The panel's CSP has no data: fonts (font-src 'self'); ship fonts as files, however small.
    assetsInlineLimit: (file) => (/\.(woff2?|ttf|otf)$/.test(file) ? false : undefined),
    // Keep Lucide icons in one shared chunk instead of ~100 tiny per-icon files so route switches
    // do not fan out dozens of tiny module fetches over high-RTT links.
    rolldownOptions: {
      output: {
        codeSplitting: {
          groups: [
            { name: 'icons', test: /node_modules[\\/]lucide-react[\\/]/, priority: 20 },
          ],
        },
      },
    },
  },
  plugins: [
    routeLazyRecovery(),
    workerTypesPlugin(),
    formatterAssetsPlugin(),
    diffsStyleNonce(),
    diffsWithoutShiki(),
    textsPerCatalog(),
    tanstackStart({
      spa: { enabled: true },
    }),
    viteReact(),
    tailwindcss(),
  ],
})

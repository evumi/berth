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
// Standalone 4-language feature i18n modules keep zh/en/ja/es side-by-side for parity tests and
// dev ergonomics, but in client production builds each route would otherwise bundle 3 unused
// languages. Transform them into tiny per-locale loaders that fetch only the active language chunk.
interface FeatureI18nSpec {
  hook: string
  vars: Record<'zh' | 'en' | 'ja' | 'es', string>
  pureHelper?: string
}

const FEATURE_I18N: Record<string, FeatureI18nSpec> = {
  'otel.ts': { hook: 'useOTelText', vars: { zh: 'zh', en: 'en', ja: 'ja', es: 'es' } },
  'sandboxes.ts': { hook: 'useSandboxText', vars: { zh: 'sandboxesZh', en: 'sandboxesEn', ja: 'sandboxesJa', es: 'sandboxesEs' } },
  'cloud-compute.ts': { hook: 'useCloudComputeText', vars: { zh: 'zh', en: 'en', ja: 'ja', es: 'es' } },
  'telemetry.ts': { hook: 'useTelemetryText', vars: { zh: 'zh', en: 'en', ja: 'ja', es: 'es' } },
  'benchmark.ts': { hook: 'useBenchmarkText', vars: { zh: 'zh', en: 'en', ja: 'ja', es: 'es' } },
  'feature-flags.ts': { hook: 'useFeatureFlagsText', vars: { zh: 'zh', en: 'en', ja: 'ja', es: 'es' } },
  'landing.ts': { hook: 'useLandingText', vars: { zh: 'zh', en: 'en', ja: 'ja', es: 'es' } },
  'release.ts': { hook: 'useReleaseText', vars: { zh: 'zh', en: 'en', ja: 'ja', es: 'es' } },
  'project-canvas.ts': { hook: 'useProjectCanvasText', vars: { zh: 'zh', en: 'en', ja: 'ja', es: 'es' } },
  'ingress.ts': { hook: 'useIngressText', vars: { zh: 'zh', en: 'en', ja: 'ja', es: 'es' } },
  'security.ts': { hook: 'useSecurityText', vars: { zh: 'securityZh', en: 'securityEn', ja: 'securityJa', es: 'securityEs' } },
  'cli-auth.ts': { hook: 'useCliAuthText', vars: { zh: 'cliAuthZh', en: 'cliAuthEn', ja: 'cliAuthJa', es: 'cliAuthEs' }, pureHelper: 'scope' },
  'accounts.ts': { hook: 'useAccountText', vars: { zh: 'zh', en: 'en', ja: 'ja', es: 'es' } },
  'edge-overview.ts': { hook: 'useEdgeOverviewText', vars: { zh: 'zh', en: 'en', ja: 'ja', es: 'es' } },
  'geo.ts': { hook: 'useGeoText', vars: { zh: 'zh', en: 'en', ja: 'ja', es: 'es' } },
  'status-pages.ts': { hook: 'useStatusPageText', vars: { zh: 'zh', en: 'en', ja: 'ja', es: 'es' } },
  'transfer.ts': { hook: 'useTransferText', vars: { zh: 'zh', en: 'en', ja: 'ja', es: 'es' } },
}

export function splitFeatureI18n(): Plugin {
  const featureBaseRe = /\/src\/i18n\/([^/?]+)$/
  const featureQueryRe = /^(.+\/src\/i18n\/([^/?]+))\?feature-lang=(zh|en|ja|es)$/
  const tailExportRe = /^export\s+(?:(?:const\s+(?:otelStrings|cloudComputeText|telemetryText|benchmarkText|featureFlagsText|projectCanvasMessages|ingressText|accountText|edgeOverviewText|geoText|statusPageText|transferText|use[A-Z]\w*)|function\s+use[A-Z]\w*)\b|\{)/m
  return {
    name: 'berth:split-feature-i18n',
    apply: 'build',
    enforce: 'pre',
    resolveId(source) {
      const m = featureQueryRe.exec(source.replace(/\\/g, '/'))
      if (m && FEATURE_I18N[m[2]!]) return source
      return null
    },
    load(id) {
      const norm = id.replace(/\\/g, '/')
      const m = featureQueryRe.exec(norm)
      if (!m) return null
      const [, filePath, fileName, lang] = m
      const spec = FEATURE_I18N[fileName!]
      if (!spec) return null
      let src = readFileSync(filePath!, 'utf8')
      // Drop the bottom map/hook exports so only the active language object is reachable.
      const tailMatch = tailExportRe.exec(src)
      if (tailMatch && tailMatch.index !== undefined) {
        src = src.slice(0, tailMatch.index)
      }
      // Remove `export ` from the four locale constants so unused locales tree-shake cleanly.
      for (const v of Object.values(spec.vars)) {
        src = src.replace(new RegExp(`^export\\s+const\\s+${v}\\b`, 'm'), `const ${v}`)
      }
      if (spec.pureHelper) {
        src = src.replace(new RegExp(`(?<!function\\s+)(?<!const\\s+)\\b${spec.pureHelper}\\(`, 'g'), `/*#__PURE__*/ ${spec.pureHelper}(`)
      }
      // Drop unused runtime imports from '.' so the locale data chunk has zero runtime deps.
      src = src.replace(/^import\s+\{[^}]*\}\s+from\s+['"]\.['"];?\s*$/gm, '')
      return `${src}\nexport default ${spec.vars[lang as 'zh' | 'en' | 'ja' | 'es']};\n`
    },
    transform(_code, id, options) {
      if (options?.ssr || this.environment?.name === 'ssr') return null
      const norm = id.replace(/\\/g, '/')
      if (norm.includes('?')) return null
      const m = featureBaseRe.exec(norm)
      if (!m) return null
      const spec = FEATURE_I18N[m[1]!]
      if (!spec) return null
      const qPath = JSON.stringify(norm)
      return {
        code: `
import { getActiveLang, registerFeatureCatalog, useLang } from '@/i18n'
const loaders = {
  zh: () => import(${qPath.slice(0, -1)}?feature-lang=zh").then((m) => m.default),
  en: () => import(${qPath.slice(0, -1)}?feature-lang=en").then((m) => m.default),
  ja: () => import(${qPath.slice(0, -1)}?feature-lang=ja").then((m) => m.default),
  es: () => import(${qPath.slice(0, -1)}?feature-lang=es").then((m) => m.default),
}
const cache: Record<string, any> = {}
const ensure = async (l: 'zh' | 'en' | 'ja' | 'es') => (cache[l] ??= await loaders[l]())
registerFeatureCatalog(ensure)
await ensure(getActiveLang())
export function ${spec.hook}() {
  const l = useLang()
  return cache[l] ?? cache[getActiveLang()] ?? Object.values(cache)[0]
}
`,
        map: null,
      }
    },
  }
}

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
    // Isolate React and root-shell UI from Lucide icons so the first load never downloads
    // ~180 Lucide icons or Radix overlays, while keeping route switches to one icon chunk.
    rolldownOptions: {
      output: {
        codeSplitting: {
          includeDependenciesRecursively: false,
          groups: [
            { name: 'react', test: /node_modules[\\/](?:react|react-dom|scheduler|use-sync-external-store)[\\/]/, priority: 30 },
            {
              name: 'root-ui',
              test: /src[\\/](?:components[\\/](?:error-state|logo|page-skeleton|loading|loading-skeleton|settings-skeleton|route-defaults|prefs-toggles|hero-layout|auth-skeleton|server-warnings|app-recovery|landing[\\/]skeleton|ui[\\/](?:skeleton|toaster|button))|lib[\\/](?:http|theme|sidebar|csp|input-modality|app-recovery|utils|lang-boot|route-sections))\.(?:ts|tsx)$/,
              priority: 25,
            },
            { name: 'icons', test: /node_modules[\\/]lucide-react[\\/]/, priority: 20 },
            { name: 'route-tree', test: /src[\\/]routes[\\/][^?]+\.tsx$/, priority: 10 },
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
    splitFeatureI18n(),
    textsPerCatalog(),
    tanstackStart({
      spa: { enabled: true },
    }),
    viteReact(),
    tailwindcss(),
  ],
})

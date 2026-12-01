import { defineConfig, type Plugin } from 'vite'
import { tanstackStart } from '@tanstack/react-start/plugin/vite'
import viteReact from '@vitejs/plugin-react'
import tailwindcss from '@tailwindcss/vite'
import { fileURLToPath, URL } from 'node:url'
import { workerTypesPlugin } from './scripts/worker-types'
import { formatterAssetsPlugin } from './scripts/formatter-assets'

const here = (p: string) => fileURLToPath(new URL(p, import.meta.url))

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

// The panel serves the built SPA itself, so the build only needs the static shell + assets
// (dist/client). Nothing from dist/server is used at runtime.
export default defineConfig({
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
    tanstackStart({
      spa: { enabled: true },
    }),
    viteReact(),
    tailwindcss(),
  ],
})

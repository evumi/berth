import { defineConfig } from 'vite'
import { fileURLToPath, URL } from 'node:url'

// The toolbar the edge proxy injects into preview pages: one IIFE + one stylesheet, embedded in
// the agent binary (internal/agent/edge/assets). No dependencies, no external requests.
export default defineConfig({
  publicDir: false,
  logLevel: 'warn',
  build: {
    outDir: fileURLToPath(new URL('../../internal/agent/edge/assets', import.meta.url)),
    emptyOutDir: false,
    target: 'es2019',
    minify: true,
    cssMinify: true,
    sourcemap: false,
    reportCompressedSize: false,
    lib: {
      entry: fileURLToPath(new URL('./src/entry.ts', import.meta.url)),
      formats: ['iife'],
      name: 'berthToolbar',
      fileName: () => 'toolbar.js',
      cssFileName: 'toolbar',
    },
  },
})

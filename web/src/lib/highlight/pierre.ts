// The Highlights engine, initialised from our own .wasm asset. vite.config.ts points the bare
// `@pierre/highlights` import here too, so the diff view (@pierre/diffs) shares this one compiled
// module instead of bundling the package's base64 copy. Only lazy chunks import this file, and
// nothing may tokenize before initEngine() resolves (loadEngine() in ./index.ts sees to that).
// No top-level await: one anywhere in the graph makes the bundler re-split every route chunk.
import { init } from '@pierre/highlights/dist/index.js'
import wasmUrl from '@pierre/highlights/dist/highlights.wasm?url'

async function compile(): Promise<WebAssembly.Module> {
  try {
    // Needs `application/wasm`; the panel serves .wasm with it (Go's mime table).
    return await WebAssembly.compileStreaming(fetch(wasmUrl))
  } catch {
    const res = await fetch(wasmUrl)
    if (!res.ok) throw new Error(`highlighter: ${res.status}`)
    return WebAssembly.compile(await res.arrayBuffer())
  }
}

let started: Promise<void> | null = null

export function initEngine(): Promise<void> {
  started ??= compile().then(
    (m) => void init(m),
    (e: unknown) => {
      started = null
      throw e
    },
  )
  return started
}

export * from '@pierre/highlights/dist/index.js'

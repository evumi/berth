import { readFileSync, readdirSync } from 'node:fs'
import { dirname, join, relative, resolve } from 'node:path'
import { createRequire } from 'node:module'
import { fileURLToPath } from 'node:url'
import ts from 'typescript'
import type { Plugin } from 'vite'

const root = fileURLToPath(new URL('../', import.meta.url))
const require = createRequire(import.meta.url)

// Unused Node-only modules that Workers never load; pruning them cuts ~700 KB raw from worker-types.json.
const UNUSED_NODE_FILES = new Set([
  'inspector.d.ts',
  'inspector.generated.d.ts',
  'inspector/promises.d.ts',
  'test.d.ts',
  'test/reporters.d.ts',
  'quic.d.ts',
  'repl.d.ts',
  'dgram.d.ts',
  'cluster.d.ts',
  'wasi.d.ts',
  'trace_events.d.ts',
  'sea.d.ts',
  'vfs.d.ts',
  'ffi.d.ts',
  'domain.d.ts',
  'punycode.d.ts',
])

// Compile declarations from the same sources shipped to Workers. Never execute SDK or tenant code.
export function workerTypeFiles(): Record<string, string> {
  const files: Record<string, string> = {}
  function collect(directory: string, target: string, declarationsOnly = true, skip?: (rel: string) => boolean, baseDir = directory) {
    for (const entry of readdirSync(directory, { withFileTypes: true })) {
      const source = join(directory, entry.name)
      const rel = relative(baseDir, source).replaceAll('\\', '/')
      if (skip?.(rel)) continue
      if (entry.isDirectory()) collect(source, `${target}/${entry.name}`, declarationsOnly, skip, baseDir)
      else if (entry.name.endsWith('.d.ts') || (!declarationsOnly && entry.name === 'package.json')) {
        files[`${target}/${entry.name}`] = readFileSync(source, 'utf8')
      }
    }
  }
  const tsDir = dirname(require.resolve('typescript'))
  // The editor compiles with es2023 + bun-types + undici-types (worker-language/service.ts).
  // Excluding browser lib.dom*.d.ts (~2.3 MB), webworker, scripthost, and lib.*.full cuts
  // bundle size and TS language-worker parse time dramatically while keeping full WinterCG APIs.
  const unused = /^lib\.(dom(\..*)?|webworker(\..*)?|scripthost|.*\.full)\.d\.ts$/
  for (const name of readdirSync(tsDir)) {
    if (/^lib\..*\.d\.ts$/.test(name) && !unused.test(name)) {
      files[`/typescript/${name}`] = readFileSync(join(tsDir, name), 'utf8')
    }
  }
  const bunPackage = require.resolve('@types/bun/package.json')
  const bunTypes = require.resolve('bun-types/package.json', { paths: [dirname(bunPackage)] })
  const nodePackage = require.resolve('@types/node/package.json')
  collect(dirname(bunPackage), '/node_modules/@types/bun', false)
  collect(dirname(bunTypes), '/node_modules/bun-types', false)
  collect(dirname(nodePackage), '/node_modules/@types/node', false, (rel) => UNUSED_NODE_FILES.has(rel))
  // Strip pruned triple-slash references from @types/node/index.d.ts so TS doesn't warn on missing files.
  const nodeIndex = files['/node_modules/@types/node/index.d.ts']
  if (nodeIndex) {
    files['/node_modules/@types/node/index.d.ts'] = nodeIndex
      .split('\n')
      .filter((line) => {
        const m = /^\s*\/\/\/\s*<reference\s+path="([^"]+)"\s*\/>/.exec(line)
        return !m || !UNUSED_NODE_FILES.has(m[1]!)
      })
      .join('\n')
  }
  const undici = require.resolve('undici-types/package.json', { paths: [dirname(nodePackage)] })
  collect(dirname(undici), '/node_modules/undici-types', false)
  // Names only: these optional bindings never contain an organization's actual values.
  const bindings = ['BERTH_CONFIG_URL', 'BERTH_CONFIG_TOKEN', 'BERTH_KV_URL', 'BERTH_KV_PREFIX', 'BERTH_SIGNING_SECRET', 'BERTH_WORKER_DATABASE', 'LIBSQL_URL', 'LIBSQL_AUTH_TOKEN', 'BERTH_S3_ENDPOINT', 'BERTH_S3_INTERNAL_ENDPOINT', 'BERTH_S3_REGION', 'BERTH_S3_BUCKET', 'BERTH_S3_ACCESS_KEY_ID', 'BERTH_S3_SECRET_ACCESS_KEY', 'BERTH_S3_FORCE_PATH_STYLE', 'BERTH_SERVICE', 'BERTH_ENVIRONMENT', 'PORT', 'WORKER_PROCESSES', 'WORKER_MAX_CONCURRENCY', 'PREVIEW_URL', 'PR_NUMBER']
  files['/platform-env.d.ts'] = `declare namespace Bun { interface Env { ${bindings.map((key) => `/** Optional platform binding. */ ${key}?: string;`).join('\n')} } }`

  for (const [folder, name] of [['js-berth', '@evumi/berth'], ['js', '@evumi/berth-config']] as const) {
    const sdkRoot = resolve(root, '../sdk', folder)
    const config = ts.readConfigFile(join(sdkRoot, 'tsconfig.json'), ts.sys.readFile)
    if (config.error) throw new Error(ts.flattenDiagnosticMessageText(config.error.messageText, '\n'))
    const parsed = ts.parseJsonConfigFileContent(config.config, ts.sys, sdkRoot)
    if (parsed.errors.length) throw new Error(ts.formatDiagnosticsWithColorAndContext(parsed.errors, { getCurrentDirectory: () => root, getCanonicalFileName: (name) => name, getNewLine: () => '\n' }))
    const output = join(sdkRoot, '.editor-declarations')
    const program = ts.createProgram(parsed.fileNames, { ...parsed.options, declaration: true, emitDeclarationOnly: true, noEmit: false, outDir: output, typeRoots: [join(root, 'node_modules/@types')] })
    const errors = ts.getPreEmitDiagnostics(program).filter((diagnostic) => diagnostic.category === ts.DiagnosticCategory.Error)
    if (errors.length) throw new Error(ts.formatDiagnosticsWithColorAndContext(errors, { getCurrentDirectory: () => root, getCanonicalFileName: (name) => name, getNewLine: () => '\n' }))
    const emitted = program.emit(undefined, (path, text) => { files[`/node_modules/${name}/${relative(output, path).replaceAll('\\', '/')}`] = text })
    if (emitted.emitSkipped || emitted.diagnostics.some((diagnostic) => diagnostic.category === ts.DiagnosticCategory.Error)) throw new Error(`Could not generate ${name} editor declarations`)
    const pkg = JSON.parse(readFileSync(join(sdkRoot, 'package.json'), 'utf8'))
    // Flatten published dist paths because these are declarations, not executable packages.
    files[`/node_modules/${name}/package.json`] = JSON.stringify({ name, type: 'module', types: './index.d.ts', exports: Object.fromEntries(Object.keys(pkg.exports).map((key) => [key, { types: `${key === '.' ? './index' : key}.d.ts` }])) })
  }
  return files
}

export function workerTypesPlugin(): Plugin {
  let build = false
  return {
    name: 'berth:worker-language-types',
    configResolved(config) { build = config.command === 'build' },
    resolveId(source) {
      if (source === 'virtual:worker-language-types') return '\0berth:worker-language-types'
      if (source === 'virtual:worker-language-types-loader') return '\0berth:worker-language-types-loader'
    },
    load(id) {
      if (id === '\0berth:worker-language-types') return `export default ${JSON.stringify(workerTypeFiles())}`
      if (id !== '\0berth:worker-language-types-loader') return
      // Dev and tests inline the declarations. A build ships them as their own hashed asset so the
      // Worker script holds only the compiler and fetches compact runtime types once an editor opens.
      if (!build) return `export default async () => (await import('virtual:worker-language-types')).default`
      const ref = this.emitFile({ type: 'asset', name: 'worker-types.json', source: JSON.stringify(workerTypeFiles()) })
      return `export default async () => {
  const response = await fetch(import.meta.ROLLUP_FILE_URL_${ref}, { credentials: 'same-origin' })
  if (!response.ok) throw new Error('editor declarations: HTTP ' + response.status)
  return response.json()
}`
    },
  }
}

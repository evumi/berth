import { afterEach, expect, it, vi } from 'vitest'
import { formatFiles, formatScript as formatSource } from './format'
import { formatScript, formatFiles as formatProject } from './client'
import type { FormatRequest, FormatResponse } from './protocol'

class FakeFormatter {
  static instances: FakeFormatter[] = []
  onmessage: ((event: MessageEvent<FormatResponse>) => void) | null = null
  onerror: ((event: ErrorEvent) => void) | null = null
  onmessageerror: (() => void) | null = null
  postMessage = vi.fn<(request: FormatRequest) => void>()
  terminate = vi.fn()
  constructor(_url: URL, readonly options: WorkerOptions) { FakeFormatter.instances.push(this) }
  reply(data: FormatResponse) { this.onmessage?.({ data } as MessageEvent<FormatResponse>) }
}
afterEach(() => { vi.useRealTimers(); vi.unstubAllGlobals(); FakeFormatter.instances = [] })

it('formats compact JavaScript without changing string values or running the script', async () => {
  const source = 'export default function(input){const text="a+b";return {title:text,message:input.message}}'
  const result = await formatSource(source)
  expect(result).toContain('function (input) {')
  expect(result).toContain("  const text = 'a+b'")
  expect(result).toContain('return { title: text, message: input.message }')
  expect(result.split('\n').length).toBeGreaterThan(3)
  expect(await formatSource(result)).toBe(result)
})

it('uses the shared bundle in format-only mode and releases it after success', async () => {
  vi.stubGlobal('Worker', FakeFormatter)
  const request = formatScript('const x=1', new AbortController().signal)
  const worker = FakeFormatter.instances[0]!
  expect(worker.options.name).toBe('berth-format')
  expect(worker.postMessage).toHaveBeenCalledWith({ id: 1, source: 'const x=1', path: 'hook.js' })
  worker.reply({ id: 1, formatted: 'const x = 1' })
  expect(await request).toBe('const x = 1')
  expect(worker.terminate).toHaveBeenCalledOnce()
  expect(worker.onmessage).toBeNull()
})

it('cancels work on edit/unmount, rejects timeouts and worker failures, and retries with a new worker', async () => {
  vi.useFakeTimers()
  vi.stubGlobal('Worker', FakeFormatter)
  const aborted = new AbortController()
  aborted.abort()
  await expect(formatScript('', aborted.signal)).rejects.toMatchObject({ name: 'AbortError' })
  expect(FakeFormatter.instances).toHaveLength(0)
  for (const failure of ['abort', 'timeout', 'error', 'messageerror', 'format'] as const) {
    const controller = new AbortController()
    const request = formatScript('const x=1', controller.signal)
    const rejects = expect(request).rejects.toBeDefined()
    const worker = FakeFormatter.instances.at(-1)!
    if (failure === 'abort') controller.abort()
    if (failure === 'timeout') vi.advanceTimersByTime(15_000)
    if (failure === 'error') worker.onerror?.({ preventDefault: vi.fn() } as unknown as ErrorEvent)
    if (failure === 'messageerror') worker.onmessageerror?.()
    if (failure === 'format') worker.reply({ id: 1, error: true })
    await rejects
    expect(worker.terminate).toHaveBeenCalledOnce()
    expect(worker.onmessage).toBeNull()
  }
  expect(vi.getTimerCount()).toBe(0)
})


it('formats TSX and module variants locally while preserving unsupported, invalid and binary files exactly', async () => {
  const files = [
    { path: 'src/routes/index.tsx', content: 'export function Page(){return <main><h1>Hello</h1><p>World</p></main>}' },
    { path: 'config.mts', content: 'export function settings(){const mode="test";return {mode}}' },
    { path: 'entry.cjs', content: 'function handler(){const a=1;return {a}}' },
    { path: 'broken.ts', content: 'export function {' },
    { path: 'bad.json', content: '{"missing":}' },
    { path: 'bad.scss', content: '.x { color: red;' },
    { path: 'image.js', content: '\0binary' },
    { path: 'bun.lock', content: '{"lockfileVersion":1}' },
    { path: '.env', content: 'SECRET="preserve exactly"\n' },
    { path: 'query.sql', content: 'SELECT * FROM t;' },
  ]
  const result = await formatFiles(files)
  expect(result[0]!.content).toContain('    <main>\n')
  expect(result[1]!.content).toContain("  const mode = 'test'")
  expect(result[2]!.content).toContain('  const a = 1')
  expect(result.slice(3)).toEqual(files.slice(3))
})

it.each([
  ['package.json', '{"large":9007199254740993,"label":"value"}', '"large": 9007199254740993'],
  ['tsconfig.base.json', '{/* keep comment */"compilerOptions":{"strict":true,},}', '/* keep comment */'],
  ['config.jsonc', '{// keep comment\n"active":true,}', '// keep comment'],
  ['styles.css', 'body{color:red;margin:0}', '  color: red;'],
  ['theme.scss', '$c:red;.box{color:$c;&:hover{color:blue}}', '  &:hover {'],
  ['index.html', '<main><h1>Title</h1><p>Hello</p></main>', '  <h1>Title</h1>'],
  ['README.md', '#    Title\n\n-   first\n-   second\n', '# Title\n'],
  ['config.yaml', 'items: [first,second]\n', 'items: [first, second]'],
  ['.prettierrc', '{"semi":false,"singleQuote":true}', 'semi'],
] as const)('chooses the local parser for %s and remains idempotent', async (path, source, expected) => {
  const formatted = await formatSource(source, path)
  expect(formatted).not.toBe(source)
  expect(formatted).toContain(expected)
  expect(await formatSource(formatted, path)).toBe(formatted)
})

it('streams one completed file at a time without resolving early and releases listeners on abort', async () => {
  vi.stubGlobal('Worker', FakeFormatter)
  const controller = new AbortController()
  const progress = vi.fn()
  const file = { path: 'a.ts', content: 'const x = 1\n' }
  const pending = formatProject([file], controller.signal, progress)
  const worker = FakeFormatter.instances[0]!
  worker.reply({ id: 1, file })
  expect(progress).toHaveBeenCalledWith(file)
  expect(worker.terminate).not.toHaveBeenCalled()
  const rejected = expect(pending).rejects.toMatchObject({ name: 'AbortError' })
  controller.abort()
  await rejected
  worker.reply({ id: 1, file: { ...file, content: 'late' } })
  expect(progress).toHaveBeenCalledOnce()
  expect(worker.terminate).toHaveBeenCalledOnce()
})

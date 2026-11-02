import { afterEach, expect, it, vi } from 'vitest'
import { formattedSource, sourceForSave, sourceProvenances, renameProvenance, initialFormatBudget } from './worker-format'
import { sourceFingerprint, sourceOf, type WorkerDocument, type WorkerSource } from './worker'
import { formatFiles } from './worker-language/client'

vi.mock('./worker-language/client', () => ({ formatFiles: vi.fn() }))
afterEach(() => { vi.clearAllMocks(); vi.useRealTimers() })

const raw: WorkerSource = {
  files: [
    { path: 'src/routes/index.tsx', content: 'export function App(){return <main>Hello</main>}' },
    { path: 'src/styles.css', content: 'body{color:red}' },
    { path: 'package.json', content: '{"name":"app"}' },
  ],
  dependencies: {}, database: 'none',
}
const displayed: WorkerSource = {
  ...raw,
  files: [
    { path: 'src/routes/index.tsx', content: 'export function App() {\n  return <main>Hello</main>\n}\n' },
    { path: 'src/styles.css', content: 'body {\n  color: red;\n}\n' },
    { path: 'package.json', content: '{ "name": "app" }\n' },
  ],
}

it('opening, switching files and undoing to the displayed baseline preserve the exact saved bytes', () => {
  const draft = sourceOf(displayed)
  expect(sourceFingerprint(draft)).toBe(sourceFingerprint(displayed))
  expect(sourceForSave(draft, sourceProvenances(displayed, raw))).toEqual(raw)
  draft.files[0]!.content += '// changed\n'
  expect(sourceFingerprint(draft)).not.toBe(sourceFingerprint(displayed))
  const payload = sourceForSave(draft, sourceProvenances(displayed, raw))
  expect(payload.files[0]!.content).toBe(draft.files[0]!.content)
  expect(payload.files.slice(1)).toEqual(raw.files.slice(1))
  draft.files[0]!.content = displayed.files[0]!.content
  expect(sourceFingerprint(draft)).toBe(sourceFingerprint(displayed))
  expect(sourceForSave(draft, sourceProvenances(displayed, raw))).toEqual(raw)
})

it('whole-project saves preserve untouched files while retaining additions, deletions and dependency changes', () => {
  const draft = sourceOf(displayed)
  draft.dependencies['zod'] = '^4.0.0'
  draft.files.splice(1, 1)
  draft.files.push({ path: 'README.md', content: '# new\n' })
  expect(sourceForSave(draft, sourceProvenances(displayed, raw))).toEqual({
    ...raw, dependencies: { zod: '^4.0.0' },
    files: [raw.files[0], raw.files[2], { path: 'README.md', content: '# new\n' }],
  })
  expect(raw.dependencies).toEqual({})
  expect(displayed.files).toHaveLength(3)
})

it('prepares app and inline sources without mutating the API document and preserves originals when unavailable', async () => {
  vi.mocked(formatFiles).mockResolvedValue(displayed.files)
  for (const mode of ['app', 'inline'] as const) {
    const document = { ...sourceOf(raw), mode } as WorkerDocument
    expect(await formattedSource(document, new AbortController().signal)).toEqual(displayed)
    expect(document.files).toEqual(raw.files)
  }
  vi.mocked(formatFiles).mockRejectedValue(new Error('offline'))
  expect(await formattedSource(raw as WorkerDocument, new AbortController().signal)).toEqual(raw)
  const aborted = new AbortController()
  aborted.abort()
  await expect(formattedSource(raw as WorkerDocument, aborted.signal)).rejects.toThrow('aborted')
  vi.mocked(formatFiles).mockClear()
  expect(await formattedSource({ ...raw, mode: 'git' } as WorkerDocument, new AbortController().signal)).toEqual(raw)
  expect(formatFiles).not.toHaveBeenCalled()
})

it('restores exact historical bytes even when they equal the current formatted display', () => {
  const draft = sourceOf(displayed)
  const restored = new Map(sourceProvenances(displayed, raw))
  restored.set(draft.files[0]!.path, { raw: draft.files[0]!.content, displayed: draft.files[0]!.content })
  const payload = sourceForSave(draft, restored)
  expect(payload.files[0]).toEqual(displayed.files[0])
  expect(payload.files.slice(1)).toEqual(raw.files.slice(1))
  expect(sourceFingerprint(payload)).not.toBe(sourceFingerprint(raw))
  draft.files[0]!.content += '// historical edit\n'
  expect(sourceForSave(draft, restored).files[0]).toEqual(draft.files[0])
  draft.files[0]!.content = displayed.files[0]!.content
  expect(sourceForSave(draft, restored)).toEqual(payload)
  // Save/reload clears restore intent and establishes a new raw baseline.
  expect(sourceForSave(draft, sourceProvenances(draft, payload))).toEqual(payload)
  expect(sourceForSave(sourceOf(displayed), sourceProvenances(displayed, raw))).toEqual(raw)
})

it('bounds stalled initialization, retains completed files, and ignores late results after edits', async () => {
  vi.useFakeTimers()
  let finish!: (files: WorkerSource['files']) => void
  let progress!: (file: WorkerSource['files'][number]) => void
  let request!: AbortSignal
  vi.mocked(formatFiles).mockImplementation((_files, signal, onFile) => {
    request = signal
    progress = onFile!
    progress(displayed.files[0]!)
    return new Promise(resolve => { finish = resolve })
  })
  const pending = formattedSource(raw as WorkerDocument, new AbortController().signal)
  await vi.advanceTimersByTimeAsync(initialFormatBudget)
  const baseline = await pending
  expect(baseline.files).toEqual([displayed.files[0], ...raw.files.slice(1)])
  expect(request.aborted).toBe(true)
  expect(sourceForSave(baseline, sourceProvenances(baseline, raw))).toEqual(raw)
  const draft = sourceOf(baseline)
  draft.files[0]!.content += '// user edit\n'
  progress(displayed.files[1]!)
  finish(displayed.files)
  await Promise.resolve()
  expect(baseline.files[1]).toEqual(raw.files[1])
  expect(draft.files[0]!.content).toContain('// user edit')
  expect(sourceForSave(draft, sourceProvenances(baseline, raw)).files.slice(1)).toEqual(raw.files.slice(1))
  expect(vi.getTimerCount()).toBe(0)
})

it('aborts pending initialization immediately and skips empty or unsupported projects', async () => {
  vi.useFakeTimers()
  vi.mocked(formatFiles).mockImplementation(() => new Promise(() => {}))
  const controller = new AbortController()
  const pending = formattedSource(raw as WorkerDocument, controller.signal)
  const rejected = expect(pending).rejects.toThrow('navigation')
  controller.abort(new Error('navigation'))
  await rejected
  expect(vi.getTimerCount()).toBe(0)
  vi.mocked(formatFiles).mockClear()
  for (const files of [[], [{ path: 'data.sql', content: 'select 1;' }], [{ path: 'empty.ts', content: '' }]]) {
    const doc = { ...raw, files } as WorkerDocument
    expect(await formattedSource(doc, new AbortController().signal)).toEqual(sourceOf(doc))
  }
  expect(formatFiles).not.toHaveBeenCalled()
})

it('renames carry raw/display identity, including round trips and real edits', () => {
  const draft = sourceOf(displayed)
  const from = draft.files[0]!.path
  const to = 'src/routes/renamed.tsx'
  const baseline = sourceProvenances(displayed, raw)
  const renamed = renameProvenance(baseline, from, to)
  draft.files[0]!.path = to
  expect(sourceForSave(draft, renamed).files[0]).toEqual({ path: to, content: raw.files[0]!.content })
  draft.files[0]!.content += '// real edit\n'
  expect(sourceForSave(draft, renamed).files[0]).toEqual(draft.files[0])
  draft.files[0]!.content = displayed.files[0]!.content
  draft.files[0]!.path = from
  expect(sourceForSave(draft, renameProvenance(renamed, to, from))).toEqual(raw)
  expect(baseline.has(from)).toBe(true)
})

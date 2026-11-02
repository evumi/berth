import { FORMAT_WORKER, type FormatRequest, type FormatResponse, type SourceFile, type LanguageOperation, type LanguageProject, type LanguageRequest, type LanguageResponse, type LanguageResults } from './protocol'

export type LanguageStatus = 'loading' | 'ready' | 'failed'
export interface LanguageWorker {
  postMessage(request: LanguageRequest): void
  terminate(): void
  onmessage: ((event: MessageEvent<LanguageResponse>) => void) | null
  onerror: ((event: ErrorEvent) => void) | null
  onmessageerror: ((event: MessageEvent) => void) | null
}

// This small bridge contains no compiler import. All analysis happens in the same-origin Worker.
export class WorkerLanguageClient {
  private revision = 0
  private sentRevision = -1
  private nextID = 0
  private project: LanguageProject = { files: [], dependencies: {} }
  private disposed = false
  private status: LanguageStatus = 'loading'
  private pending = new Map<number, { revision: number; resolve(value: LanguageResults[LanguageOperation] | null): void; timeout: ReturnType<typeof setTimeout> }>()
  private readonly startup: ReturnType<typeof setTimeout>

  constructor(private readonly worker: LanguageWorker, private readonly onStatus: (status: LanguageStatus) => void, timeout = 15_000) {
    this.startup = setTimeout(() => this.fail(), timeout)
    worker.onmessage = ({ data }) => {
      if (this.disposed) return
      if ('failed' in data) { this.fail(); return }
      if ('ready' in data) { clearTimeout(this.startup); this.status = 'ready'; onStatus('ready'); return }
      const pending = this.pending.get(data.id)
      if (!pending) return
      this.pending.delete(data.id); clearTimeout(pending.timeout)
      if (data.error) { pending.resolve(null); this.fail(); return }
      pending.resolve(data.revision === pending.revision && data.revision === this.revision ? data.result ?? null : null)
    }
    worker.onerror = (event) => { event.preventDefault(); this.fail() }
    worker.onmessageerror = () => this.fail()
  }

  update(project: LanguageProject) {
    if (this.project.files === project.files && this.project.dependencies === project.dependencies) return
    this.project = project
    this.revision++
    // Drop superseded callers immediately, even if an expensive old analysis is still running.
    for (const pending of this.pending.values()) { clearTimeout(pending.timeout); pending.resolve(null) }
    this.pending.clear()
  }

  request<K extends LanguageOperation>(operation: K, path: string, position = 0, name?: string): Promise<LanguageResults[K] | null> {
    if (this.disposed || this.status !== 'ready' || (operation !== 'declaration' && !this.project.files.some((file) => file.path === path))) return Promise.resolve(null)
    const id = ++this.nextID
    const revision = this.revision
    const project = this.sentRevision === revision ? undefined : this.project
    this.sentRevision = revision
    return new Promise((resolve) => {
      this.pending.set(id, { revision, resolve: resolve as (value: LanguageResults[LanguageOperation] | null) => void, timeout: setTimeout(() => this.fail(), 8_000) })
      try { this.worker.postMessage({ id, revision, operation, path, position, name, project }) }
      catch { this.fail() }
    })
  }

  private fail() { if (!this.disposed) { this.status = 'failed'; this.onStatus('failed'); this.dispose() } }
  dispose() {
    if (this.disposed) return
    this.disposed = true
    clearTimeout(this.startup)
    this.worker.terminate()
    this.worker.onmessage = null; this.worker.onerror = null; this.worker.onmessageerror = null
    for (const pending of this.pending.values()) { clearTimeout(pending.timeout); pending.resolve(null) }
    this.pending.clear()
    this.project = { files: [], dependencies: {} }
  }
}

// One entry point; each mode loads only the engine it uses.
const startWorker = (name: string) => new Worker(new URL('./language.worker.ts', import.meta.url), { type: 'module', name })

export function createWorkerLanguageClient(onStatus: (status: LanguageStatus) => void) {
  return new WorkerLanguageClient(startWorker('berth-typescript'), onStatus)
}

// Each request owns its worker, so navigating away or a timeout releases all source and state.
function runFormatter(request: FormatRequest, signal: AbortSignal, onFile?: (file: SourceFile) => void): Promise<FormatResponse> {
  return new Promise((resolve, reject) => {
    if (signal.aborted) { reject(signal.reason); return }
    const worker = startWorker(FORMAT_WORKER)
    const finish = (result?: FormatResponse, error?: unknown) => {
      clearTimeout(timeout)
      signal.removeEventListener('abort', abort)
      worker.onmessage = null; worker.onerror = null; worker.onmessageerror = null
      worker.terminate()
      if (result !== undefined) resolve(result)
      else reject(error)
    }
    const abort = () => finish(undefined, signal.reason)
    const timeout = setTimeout(() => finish(undefined, new Error('Formatter timed out')), 15_000)
    signal.addEventListener('abort', abort, { once: true })
    worker.onmessage = ({ data }: MessageEvent<FormatResponse>) => {
      if (data.id !== request.id) return
      if ('file' in data) { onFile?.(data.file); return }
      if ('error' in data) finish(undefined, new Error('Could not format this source'))
      else finish(data)
    }
    worker.onerror = (event) => { event.preventDefault(); finish(undefined, new Error('Formatter stopped')) }
    worker.onmessageerror = () => finish(undefined, new Error('Invalid formatter response'))
    try { worker.postMessage(request) }
    catch (error) { finish(undefined, error) }
  })
}

export async function formatScript(source: string, signal: AbortSignal, path = 'hook.js'): Promise<string> {
  const response = await runFormatter({ id: 1, source, path }, signal)
  if (!('formatted' in response)) throw new Error('Invalid formatter response')
  return response.formatted
}

export async function formatFiles(files: SourceFile[], signal: AbortSignal, onFile?: (file: SourceFile) => void): Promise<SourceFile[]> {
  const response = await runFormatter({ id: 1, files }, signal, onFile)
  if (!('files' in response)) throw new Error('Invalid formatter response')
  return response.files
}

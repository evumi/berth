import { sourceOf, type WorkerDocument, type WorkerSource } from './worker'
import { parserFor } from './worker-language/format-parser'

export const initialFormatBudget = 1_000

export async function formattedSource(document: WorkerDocument, signal: AbortSignal): Promise<WorkerSource> {
  const source = sourceOf(document)
  signal.throwIfAborted()
  if (document.mode === 'git' || !source.files.some(file => parserFor(file.path, file.content))) return source
  const request = new AbortController()
  const completed = new Map<string, string>()
  let timer: ReturnType<typeof setTimeout> | undefined
  let abort: () => void = () => {}
  try {
    const fallback = new Promise<WorkerSource>((resolve, reject) => {
      abort = () => { request.abort(signal.reason); reject(signal.reason) }
      signal.addEventListener('abort', abort, { once: true })
      timer = setTimeout(() => {
        request.abort()
        resolve({ ...source, files: source.files.map(file => ({ ...file, content: completed.get(file.path) ?? file.content })) })
      }, initialFormatBudget)
    })
    const formatted = (async () => {
      const { formatFiles } = await import('./worker-language/client')
      request.signal.throwIfAborted()
      return { ...source, files: await formatFiles(source.files, request.signal, file => {
        if (!request.signal.aborted) completed.set(file.path, file.content)
      }) }
    })()
    return await Promise.race([formatted, fallback])
  } catch (error) {
    if (signal.aborted) throw error
    // Offline/unsupported syntax must never prevent editing the original source.
    return { ...source, files: source.files.map(file => ({ ...file, content: completed.get(file.path) ?? file.content })) }
  } finally {
    clearTimeout(timer)
    signal.removeEventListener('abort', abort)
    request.abort()
  }
}

// Provenance belongs to the file, not its current path. A historical restore gets its
// own raw/display pair so equal-looking text still preserves the requested bytes.
export type SourceProvenance = { raw: string; displayed: string }
export type SourceProvenances = ReadonlyMap<string, SourceProvenance>

export function sourceProvenances(displayed: WorkerSource, original: WorkerSource): SourceProvenances {
  const raw = new Map(original.files.map(file => [file.path, file.content]))
  return new Map(displayed.files.map(file => [file.path, { raw: raw.get(file.path) ?? file.content, displayed: file.content }]))
}

export function renameProvenance(provenance: SourceProvenances, from: string, to: string): SourceProvenances {
  const next = new Map(provenance)
  const baseline = next.get(from)
  next.delete(from)
  next.delete(to)
  if (baseline) next.set(to, baseline)
  return next
}

export function sourceForSave(draft: WorkerSource, provenance: SourceProvenances): WorkerSource {
  return {
    ...sourceOf(draft),
    files: draft.files.map(file => {
      const baseline = provenance.get(file.path)
      return { ...file, content: baseline?.displayed === file.content ? baseline.raw : file.content }
    }),
  }
}

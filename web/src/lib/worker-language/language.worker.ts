import loadTypeFiles from 'virtual:worker-language-types-loader'
import { FORMAT_WORKER, type FormatRequest, type FormatResponse, type LanguageRequest, type LanguageResponse } from './protocol'

const scope = self as unknown as { name: string; postMessage(response: LanguageResponse | FormatResponse): void; onmessage: ((event: MessageEvent) => void) | null }

if (scope.name === FORMAT_WORKER) {
  // Formatting never loads the TypeScript compiler or the editor's declarations.
  scope.onmessage = async ({ data }: MessageEvent<FormatRequest>) => {
    try {
      const { formatScript, formatFiles } = await import('./format')
      if ('files' in data) scope.postMessage({ id: data.id, files: await formatFiles(data.files, file => scope.postMessage({ id: data.id, file })) })
      else scope.postMessage({ id: data.id, formatted: await formatScript(data.source, data.path) })
    } catch { scope.postMessage({ id: data.id, error: true }) }
  }
} else {
  void Promise.all([import('./service'), loadTypeFiles()]).then(([{ WorkerLanguageService }, typeFiles]) => {
    const service = new WorkerLanguageService(typeFiles)
    scope.onmessage = ({ data }: MessageEvent<LanguageRequest>) => {
      try { scope.postMessage({ id: data.id, revision: data.revision, result: service.handle(data) }) }
      catch { scope.postMessage({ id: data.id, revision: data.revision, error: true }) }
    }
    scope.postMessage({ ready: true })
  }, () => scope.postMessage({ failed: true }))
}

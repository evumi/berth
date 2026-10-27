import typeFiles from 'virtual:worker-language-types'
import { WorkerLanguageService } from './service'
import type { LanguageRequest, LanguageResponse } from './protocol'

const service = new WorkerLanguageService(typeFiles)
const scope = self as unknown as { postMessage(response: LanguageResponse): void; onmessage: ((event: MessageEvent<LanguageRequest>) => void) | null }
scope.onmessage = ({ data }) => {
  try { scope.postMessage({ id: data.id, revision: data.revision, result: service.handle(data) }) }
  catch { scope.postMessage({ id: data.id, revision: data.revision, error: true }) }
}
scope.postMessage({ ready: true })

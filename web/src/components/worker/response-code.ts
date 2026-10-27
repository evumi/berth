import type { CodeBlockLanguage } from '../code-block'
import type { WorkerResponse } from '@/lib/worker'

export function workerResponseCode(response: Pick<WorkerResponse, 'body' | 'headers'>): { code: string; language: CodeBlockLanguage } {
  try { return { code: JSON.stringify(JSON.parse(response.body), null, 2), language: 'json' } } catch { /* Non-JSON bodies stay verbatim. */ }
  const mime = Object.entries(response.headers ?? {}).find(([name]) => name.toLowerCase() === 'content-type')?.[1].split(';')[0]?.trim().toLowerCase()
  const language: CodeBlockLanguage = mime === 'text/html' || mime === 'application/xhtml+xml' ? 'html'
    : mime === 'application/xml' || mime === 'text/xml' || mime === 'image/svg+xml' ? 'xml'
    : mime === 'text/css' ? 'css'
    : mime === 'application/javascript' || mime === 'text/javascript' || mime === 'application/ecmascript' || mime === 'text/ecmascript' ? 'javascript'
    : 'text'
  return { code: response.body, language }
}

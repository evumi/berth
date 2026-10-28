import * as React from 'react'
import { Plus, Send, X } from 'lucide-react'
import { errorText, useT } from '@/i18n'
import { cn } from '@/lib/utils'
import type { DeployStatus } from '@/lib/types'
import { functionMethods, functionPath, invocationHeaders, invocationPath, workerApi, type RequestPair, type WorkerResponse } from '@/lib/worker'
import { Button } from '../ui/button'
import { Input, NativeSelect } from '../ui/input'
import { useWorkerText } from './text'
import { CodeEditor } from '../code-editor'
import { CodeBlock } from '../code-block'
import { workerResponseCode } from './response-code'

export function WorkerDebugger({ git = false, org, project, environment, file, source, canInvoke, deploymentStatus }: { git?: boolean; org: string; project: string; environment: string; file: string; source: string; canInvoke: boolean; deploymentStatus: DeployStatus | 'none' }) {
  const w = useWorkerText()
  const t = useT()
  const [method, setMethod] = React.useState('GET')
  const [path, setPath] = React.useState('/')
  const [tab, setTab] = React.useState<'query' | 'headers' | 'body'>('query')
  const [query, setQuery] = React.useState<RequestPair[]>([{ id: 0, key: '', value: '' }])
  const [headers, setHeaders] = React.useState<RequestPair[]>([{ id: 1, key: '', value: '' }])
  const nextRow = React.useRef(2)
  const [body, setBody] = React.useState('')
  const [running, setRunning] = React.useState(false)
  const [result, setResult] = React.useState<{ environment: string; response: WorkerResponse } | null>(null)
  const [failure, setFailure] = React.useState<{ environment: string; message: string } | null>(null)
  const methods = file.startsWith('functions/') ? functionMethods(source) : []
  const hasBody = method !== 'GET' && method !== 'HEAD'
  const response = result?.environment === environment ? result.response : undefined
  const error = failure?.environment === environment ? failure.message : undefined
  const formatted = response ? workerResponseCode(response) : undefined
  React.useEffect(() => { if (file.startsWith('functions/') && /\.[jt]s$/.test(file)) setPath(functionPath(file)) }, [file])

  async function invoke() {
    if (!environment || !canInvoke || running) return
    setFailure(null)
    let requestPath: string, requestHeaders: Record<string, string>
    try { requestPath = invocationPath(path, query) } catch { setFailure({ environment, message: w.invalidPath }); return }
    try { requestHeaders = invocationHeaders(headers) } catch { setFailure({ environment, message: w.invalidHeader }); return }
    setRunning(true)
    setResult(null)
    try {
      const response = await workerApi.invoke(org, project, { environment_id: environment, method, path: requestPath, headers: requestHeaders, body: hasBody ? body : '' })
      setResult({ environment, response })
    } catch (error) { setFailure({ environment, message: errorText(t, error) }) }
    finally { setRunning(false) }
  }
  const rows = tab === 'headers' ? headers : query
  const setRows = tab === 'headers' ? setHeaders : setQuery

  return <section className="flex h-full min-h-0 min-w-0 flex-col overflow-hidden bg-surface" aria-label={w.debug}>
    <div className="flex h-10 shrink-0 items-center justify-between gap-2 border-b border-border-light px-3 text-xs font-medium text-subtitle" data-testid="worker-debugger-heading"><span>{w.debug}</span><span className="truncate text-[10px] font-normal text-helper" title={`${w.latestDeployment}: ${t.statusHelp[deploymentStatus]}`}>{t.status[deploymentStatus]}</span></div>
    <div className="flex min-h-0 flex-1 flex-col overflow-auto">
    <form onSubmit={(e) => { e.preventDefault(); void invoke() }} className="flex shrink-0 flex-col gap-3 border-b border-border-light p-3">
      <div className="grid grid-cols-[92px_minmax(0,1fr)] gap-2">
        <label className="flex min-w-0 flex-col gap-1 text-[11px] text-description">{w.method}<NativeSelect aria-label={w.method} inputSize="sm" value={method} onChange={(e) => setMethod(e.target.value)} className="font-mono [&_[data-select-trigger]]:rounded-[6px] [&_[data-select-trigger]]:px-2 [&_[data-select-trigger]]:pr-6 [&_[data-select-trigger]]:text-xs [&>svg]:right-2">{['GET', 'POST', 'PUT', 'PATCH', 'DELETE', 'HEAD', 'OPTIONS'].map((m) => <option key={m}>{m}</option>)}</NativeSelect></label>
        <label className="flex min-w-0 flex-col gap-1 text-[11px] text-description">{w.path}<Input inputSize="sm" aria-label={w.path} className="rounded-[6px] px-2 font-mono text-xs" value={path} onChange={(e) => setPath(e.target.value)} /></label>
      </div>
      {methods.length > 0 && <p className="font-mono text-[10px] text-helper">{w.methodsHint}: {methods.join(' · ')}</p>}
      <div role="tablist" aria-label={w.request} className="flex gap-4 border-b border-border-light">
        {(['query', 'headers', 'body'] as const).map((key) => <button key={key} type="button" role="tab" aria-selected={tab === key} onClick={() => setTab(key)} className={cn('border-b-2 border-transparent pb-2 text-xs text-description', tab === key && 'border-primary text-title')}>{w[key]}</button>)}
      </div>
      {tab === 'body' ? <div className="flex flex-col gap-1 text-xs text-description"><span>{w.body}</span><CodeEditor aria-label={w.body} value={body} onChange={setBody} language="json" autoClose={false} minLines={5} maxLines={10} inputProps={{ disabled: !hasBody }} placeholder={hasBody ? '{ "message": "hello" }' : w.noBody} className="rounded-[6px]" testId="worker-request-body" /></div> : <div className="flex max-h-44 flex-col gap-2 overflow-y-auto">
        <div className="grid grid-cols-[minmax(0,1fr)_minmax(0,1fr)_32px] gap-1.5 text-[11px] text-helper"><span>{w.key}</span><span>{w.value}</span></div>
        {rows.map((row, index) => <div key={row.id} className="grid grid-cols-[minmax(0,1fr)_minmax(0,1fr)_32px] gap-1.5">
          <Input inputSize="sm" aria-label={`${w[tab]} ${w.key} ${index + 1}`} value={row.key} onChange={(e) => setRows((all) => all.map((r) => r.id === row.id ? { ...r, key: e.target.value } : r))} className="min-w-0 rounded-[6px] px-2 font-mono text-xs" />
          <Input inputSize="sm" aria-label={`${w[tab]} ${w.value} ${index + 1}`} value={row.value} onChange={(e) => setRows((all) => all.map((r) => r.id === row.id ? { ...r, value: e.target.value } : r))} className="min-w-0 rounded-[6px] px-2 font-mono text-xs" />
          <Button type="button" variant="ghost" size="icon-sm" className="rounded-[6px]" aria-label={w.removeRow} onClick={() => setRows((all) => all.filter((r) => r.id !== row.id))}><X /></Button>
        </div>)}
        <Button type="button" variant="ghost" size="sm" className="self-start rounded-[6px] px-2 text-xs" onClick={() => setRows((all) => [...all, { id: nextRow.current++, key: '', value: '' }])}><Plus />{w.addRow}</Button>
      </div>}
      <Button variant="primary" size="sm" type="submit" loading={running} disabled={!environment || !canInvoke} className="w-full rounded-[6px] text-xs"><Send />{w.send}</Button>
      <p className="text-[11px] leading-relaxed text-helper">{git ? w.gitDeployedOnly : w.deployedOnly}</p>
    </form>
    <div className="flex h-10 shrink-0 items-center gap-2 border-b border-border-light px-3 text-xs font-medium text-subtitle">
      <span className="mr-auto">{w.response}</span>
      {response && <><span className={cn('font-mono', response.status >= 200 && response.status < 400 ? 'text-success-fg' : 'text-danger-fg')}>{response.status || '—'}</span><span className="font-mono font-normal text-helper">{Math.round(response.duration_ms)} ms</span></>}
    </div>
    <div className="min-h-40 min-w-0 flex-1 overflow-auto p-3 text-xs">
      {error && <p role="alert" className="mb-3 text-danger-fg">{error}</p>}
      {response?.error && <p role="alert" className="mb-3 text-danger-fg">{response.error}</p>}
      {response?.truncated && <p className="mb-2 text-warning-fg">{w.truncated}</p>}
      {response?.headers && Object.keys(response.headers).length > 0 && <details className="mb-3 border-b border-border-light pb-3 text-helper"><summary className="cursor-pointer text-description">{w.headers}</summary><dl className="mt-2 space-y-1 font-mono text-[10px]">{Object.entries(response.headers).map(([key, value]) => <div key={key}><dt className="inline text-subtitle">{key}: </dt><dd className="inline break-all">{value}</dd></div>)}</dl></details>}
      {formatted ? <CodeBlock code={formatted.code} language={formatted.language} copy={false} wrap className="rounded-none bg-transparent" preClassName="px-0 py-0 text-xs" testId="worker-response-code" /> : !error && <p className="py-3 leading-relaxed text-helper">{running ? w.request + '…' : w.noResponse}</p>}
    </div>
    </div>
  </section>
}

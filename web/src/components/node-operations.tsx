import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Globe, Plus, X } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { BerthNode } from '@/lib/types'
import { confirmMatches } from '@/lib/node-ops'
import { formatBytes } from '@/lib/edge-cache'
import { isValidPanelBackend, MAX_PANEL_BACKENDS } from '@/lib/panel-backends'
import { fmtDateTime, fmtDuration, relTime, useLang, useT } from '@/i18n'
import { toastError } from './toast-error'
import { ErrorState } from './common'
import { SEC_BODY, SEC_HEAD } from './project-settings'
import { Badge } from './ui/badge'
import { Button } from './ui/button'
import { Card, CardBody, CardHeader } from './ui/card'
import { Dialog, DialogContent } from './ui/dialog'
import { Field, Input } from './ui/input'
import { Callout, toast } from './ui/feedback'

export function OfflineStatus({ node, onReport }: { node: BerthNode; onReport: () => void }) {
  const t = useT()
  if (!node.offline_state) return null
  return <button type="button" className="rounded-full focus-visible:outline-2 focus-visible:outline-offset-2" onClick={onReport} aria-label={t.nodes.offline.reportTitle(node.name)} data-testid={`node-offline-${node.id}`}>
    <Badge tone={node.offline_state === 'failed' ? 'danger' : node.offline_state === 'moving' ? 'progress' : 'neutral'}>{t.nodes.offline.state[node.offline_state]}</Badge>
  </button>
}

export function TakeOfflineDialog({ node, onClose }: { node: BerthNode; onClose: () => void }) {
  const t = useT()
  const qc = useQueryClient()
  const [step, setStep] = React.useState(1)
  const [typed, setTyped] = React.useState('')
  const [rejected, setRejected] = React.useState(false)
  const save = useMutation({
    mutationFn: () => api.offlineNode(node.id, typed),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: qk.nodes })
      toast(t.nodes.offline.started)
      onClose()
    },
    onError: (e) => {
      if (e instanceof ApiError && e.status === 422) setRejected(true)
      else toastError(t, e)
    },
  })
  return <Dialog open onOpenChange={(open) => !open && !save.isPending && onClose()}>
    <DialogContent title={t.nodes.offline.title(node.name)} description={step === 1 ? t.nodes.offline.body : t.nodes.offline.secondBody} dismissible={!save.isPending} className="sm:max-w-lg" footer={<>
      <Button disabled={save.isPending} onClick={onClose}>{t.common.cancel}</Button>
      {step === 1 ? <Button variant="danger" onClick={() => setStep(2)}>{t.nodes.offline.continue}</Button> : <Button variant="danger" loading={save.isPending} disabled={!confirmMatches(typed, node.name)} onClick={() => save.mutate()} data-testid="node-offline-confirm">{t.nodes.offline.take}</Button>}
    </>}>
      {step === 1 ? <Callout tone="warn">{t.nodes.offline.warning}</Callout> : <div className="flex flex-col gap-3">
        <Field label={t.nodes.offline.typeName(node.name)} htmlFor="offline-node-name" error={rejected ? t.nodes.offline.rejected : undefined}>
          <Input id="offline-node-name" className="font-mono" value={typed} autoComplete="off" spellCheck={false} disabled={save.isPending} onChange={(e) => { setTyped(e.target.value); setRejected(false) }} />
        </Field>
      </div>}
    </DialogContent>
  </Dialog>
}

export function OfflineReportDialog({ node, onClose }: { node: BerthNode | undefined; onClose: () => void }) {
  const t = useT()
  return <Dialog open={!!node} onOpenChange={(open) => !open && onClose()}>
    <DialogContent title={node ? t.nodes.offline.reportTitle(node.name) : ''} description={t.nodes.offline.reportBody} className="sm:max-w-xl" footer={<Button onClick={onClose}>{t.common.done}</Button>}>
      <div className="flex flex-col gap-3" aria-live="polite" data-testid="node-offline-report">
        {node?.offline_error && <Callout tone="danger">{node.offline_error}</Callout>}
        {node?.offline_report ? <>
          <Badge tone={node.offline_report.state === 'failed' ? 'danger' : node.offline_report.state === 'moving' ? 'progress' : 'neutral'} className="self-start">{t.nodes.offline.state[node.offline_report.state]}</Badge>
          {node.offline_report.items.length ? <ul className="divide-y divide-border-light rounded-lg bg-fill-weak">
            {node.offline_report.items.map((item) => <li key={`${item.org_id}/${item.service_id}/${item.environment_id}`} className="flex flex-col gap-1 p-3">
              <div className="flex flex-wrap items-center justify-between gap-2"><span className="break-all font-mono text-sm text-title">{item.service_name || item.service_id}</span><Badge tone={item.status === 'failed' ? 'danger' : item.status === 'moved' ? 'ok' : 'progress'}>{t.nodes.offline.itemState[item.status]}</Badge></div>
              <span className="break-all font-mono text-xs text-description">{item.environment_id}</span>
              {item.status === 'moving' && !!item.copied_bytes && <p className="font-desc text-xs text-description" data-testid="node-offline-copied">{t.nodes.offline.copied(formatBytes(item.copied_bytes))}</p>}
              {item.reason && <p className="font-desc text-sm text-danger-fg">{item.reason}</p>}
            </li>)}
          </ul> : <p className="font-desc text-sm text-description">{t.nodes.offline.empty}</p>}
        </> : <p className="font-desc text-sm text-description">{t.nodes.offline.noReport}</p>}
      </div>
    </DialogContent>
  </Dialog>
}

export function PanelBackendsCard() {
  const t = useT()
  const qc = useQueryClient()
  const query = useQuery({ ...q.panelBackends(), retry: false })
  const [rows, setRows] = React.useState<string[] | null>(null)
  const [rejected, setRejected] = React.useState(false)
  const saved = query.data?.backends ?? []
  const draft = rows ?? saved
  const cleaned = draft.map((r) => r.trim()).filter(Boolean)
  const invalid = cleaned.some((r) => !isValidPanelBackend(r)) || new Set(cleaned).size !== cleaned.length
  const dirty = cleaned.join('\n') !== saved.join('\n')
  const save = useMutation({
    mutationFn: () => api.putPanelBackends(cleaned),
    onSuccess: (value) => { qc.setQueryData(qk.panelBackends, value); setRows(null); setRejected(false); toast(t.nodes.backends.saved) },
    onError: (e) => { if (e instanceof ApiError && e.status === 422) setRejected(true); else toastError(t, e) },
  })
  const edit = (value: string[]) => { setRows(value); setRejected(false) }
  return <Card className="min-w-0" data-testid="panel-backends">
    <CardHeader className={SEC_HEAD} icon={<Globe />} title={t.nodes.backends.title} description={t.nodes.backends.body} />
    <CardBody className={`${SEC_BODY} flex flex-col gap-4`}>
    {query.isError ? <ErrorState error={query.error} onRetry={() => query.refetch()} /> : <>
      <div className="flex flex-col gap-2">{draft.map((row, i) => {
        const bad = !!row.trim() && (!isValidPanelBackend(row.trim()) || cleaned.filter((r) => r === row.trim()).length > 1)
        return <div key={i} className="flex flex-col gap-1"><div className="flex items-center gap-1">
          <Input inputSize="sm" className="font-mono text-sm" value={row} placeholder="https://panel.example.com:7000" aria-label={`${t.nodes.backends.origin} ${i + 1}`} aria-invalid={bad || undefined} autoComplete="off" spellCheck={false} disabled={save.isPending || query.isPending} onChange={(e) => edit(draft.map((r, j) => i === j ? e.target.value : r))} />
          <Button size="icon-sm" variant="danger-ghost" aria-label={t.nodes.backends.remove} disabled={save.isPending} onClick={() => edit(draft.filter((_, j) => i !== j))}><X /></Button>
        </div>{bad && <p role="alert" className="font-desc text-xs text-danger-fg">{t.nodes.backends.invalid}</p>}</div>
      })}</div>
      <div className="flex flex-wrap items-center justify-between gap-2"><Button size="sm" variant="ghost" className="-ml-2" disabled={draft.length >= MAX_PANEL_BACKENDS || save.isPending || query.isPending} onClick={() => edit([...draft, ''])}><Plus />{t.nodes.backends.add}</Button><span className="font-desc text-xs text-description">{t.nodes.panel.max(MAX_PANEL_BACKENDS)}</span></div>
      {rejected && <Callout tone="danger">{t.nodes.backends.rejected}</Callout>}
      <p className="font-desc text-xs text-description">{t.nodes.backends.hint}</p>
      <div className="flex justify-end"><Button variant="primary" loading={save.isPending} disabled={!dirty || invalid || query.isPending} onClick={() => save.mutate()}>{t.common.save}</Button></div>
    </>}
    </CardBody>
  </Card>
}

/** The node's control-connection history: a one-line summary that opens the recent drops. Nothing when there is none to report. */
export function NodeConnectivity({ node }: { node: BerthNode }) {
  const t = useT()
  const lang = useLang()
  const [open, setOpen] = React.useState(false)
  const c = node.connectivity
  if (!c || c.recent.length === 0) return null
  const hours = Math.max(1, Math.round(c.window_seconds / 3600))
  const last = c.recent[0]!
  const parts: string[] = []
  if (c.drops > 0) parts.push(t.nodes.connectivity.drops(c.drops, t.common.hours(hours)))
  if (c.away_since) parts.push(t.nodes.connectivity.awayNow(relTime(lang, c.away_since)))
  else if (!last.clean) parts.push(t.nodes.connectivity.lastAway(fmtDuration(t, last.away_seconds * 1000)))
  const summary = parts.length ? parts.join(' · ') : t.nodes.connectivity.view
  const warn = c.drops >= 3 || !!c.away_since
  return <>
    <button type="button" className={`text-left font-desc text-xs underline-offset-2 hover:underline focus-visible:outline-2 focus-visible:outline-offset-2 ${warn ? 'text-warning-fg' : 'text-description'}`} onClick={() => setOpen(true)} aria-label={`${t.nodes.connectivity.view}: ${summary}`} data-testid={`node-connectivity-${node.id}`}>{summary}</button>
    {open && <Dialog open onOpenChange={setOpen}>
      <DialogContent title={t.nodes.connectivity.title(node.name)} description={t.nodes.connectivity.body} className="sm:max-w-2xl" footer={<Button onClick={() => setOpen(false)}>{t.common.done}</Button>}>
        <ul className="divide-y divide-border-light rounded-lg bg-fill-weak" data-testid="node-connectivity-list">
          {c.recent.map((d) => <li key={d.left_at} className="flex flex-col gap-1 p-3">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <span className="font-desc text-sm text-title" title={fmtDateTime(lang, d.left_at)}>{relTime(lang, d.left_at)}</span>
              <span className="flex items-center gap-1.5">
                {d.clean && <Badge tone="neutral">{t.nodes.connectivity.restart}</Badge>}
                {!d.back_at && <Badge tone="warn">{t.nodes.connectivity.stillAway}</Badge>}
                {d.path && <Badge tone="outline">{t.nodes.control[d.path]}</Badge>}
              </span>
            </div>
            <p className="font-desc text-xs text-description">{t.nodes.connectivity.columns.away}: {fmtDuration(t, d.away_seconds * 1000)}{d.reason && <> · {t.nodes.connectivity.columns.reason}: <span className="break-all font-mono">{d.reason}</span></>}</p>
          </li>)}
        </ul>
      </DialogContent>
    </Dialog>}
  </>
}

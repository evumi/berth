import * as React from 'react'
import { SettingsSkeleton } from './settings-skeleton'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { NodeCleanupSettings as Settings, NodeCleanupState, NodeCleanupResult, OrphanVolume } from '@/lib/types'
import { cn, fmtBytes } from '@/lib/utils'
import { errorText, fmtDateTime, useLang, useT } from '@/i18n'
import { ErrorState } from './common'
import { SEC_BODY, SEC_FOOT, SEC_HEAD } from './project-settings'
import { toastError } from './toast-error'
import { Card, CardHeader, CardBody, CardFooter } from './ui/card'
import { Button } from './ui/button'
import { Field, Input, Checkbox, NativeSelect } from './ui/input'
import { TimeSelect } from './ui/time-select'
import { Switch } from './ui/menu'
import { Callout, toast } from './ui/feedback'
import { StatusPill } from './ui/badge'
import { Dialog, DialogContent } from './ui/dialog'

export function NodeCleanupSettings() {
  const state = useQuery(q.nodeCleanup())
  if (state.isPending) return <SettingsSkeleton />
  if (state.isError) return <ErrorState error={state.error} onRetry={() => state.refetch()} />
  return <CleanupForm state={state.data} />
}

function CleanupForm({ state }: { state: NodeCleanupState }) {
  const t = useT()
  const c = t.nodeCleanup
  const qc = useQueryClient()
  const nodes = useQuery({ ...q.nodes(), refetchInterval: false })
  const [draft, setDraft] = React.useState<Settings>(state.settings)
  const [weekly, setWeekly] = React.useState(state.settings.weekdays.length > 0)
  const previousSettings = React.useRef(state.settings)
  React.useEffect(() => {
    const previous = previousSettings.current
    previousSettings.current = state.settings
    if (JSON.stringify(draft) === JSON.stringify(previous)) {
      setDraft(state.settings)
      setWeekly(state.settings.weekdays.length > 0)
    }
  }, [state.settings, draft])
  const [deleting, setDeleting] = React.useState<{ node: string; volume: OrphanVolume } | null>(null)
  const patch = (value: Partial<Settings>) => setDraft((old) => ({ ...old, ...value }))
  const save = useMutation({
    mutationFn: () => api.putNodeCleanup(draft),
    onSuccess: (data) => {
      qc.setQueryData(qk.nodeCleanup, data)
      setDraft(data.settings)
      setWeekly(data.settings.weekdays.length > 0)
      toast(c.saved)
    },
  })
  const run = useMutation({
    mutationFn: api.runNodeCleanup,
    onSuccess: () => {
      // The accepted response has no state; start following the job immediately.
      qc.setQueryData<NodeCleanupState>(qk.nodeCleanup, (old) => old && { ...old, running: true })
      void qc.invalidateQueries({ queryKey: qk.nodeCleanup })
    },
    onError: (e) => toastError(t, e),
  })
  const dirty = JSON.stringify(draft) !== JSON.stringify(state.settings)
  const valid = Number.isInteger(draft.keep_deployments) && draft.keep_deployments >= 1 && draft.keep_deployments <= 20
    && Number.isInteger(draft.build_cache_keep_gb) && draft.build_cache_keep_gb >= 0 && draft.build_cache_keep_gb <= 1_048_576
    && Number.isInteger(draft.hour) && draft.hour >= 0 && draft.hour <= 23
    && Number.isInteger(draft.minute) && draft.minute >= 0 && draft.minute <= 59
    && Number.isInteger(draft.log_days) && draft.log_days >= 1 && draft.log_days <= 365
    && Number.isInteger(draft.log_mb) && draft.log_mb >= 1 && draft.log_mb <= 10240
    && (!weekly || draft.weekdays.length > 0)
  const locked = save.isPending || run.isPending || state.running
  const toggle = (key: 'enabled' | 'build_cache' | 'stopped_containers' | 'temp_dirs', label: string) => (
    <label className="flex cursor-pointer items-center justify-between gap-4 text-base text-title">
      <span>{label}</span><Switch checked={draft[key]} disabled={locked} onCheckedChange={(value) => patch({ [key]: value })} aria-label={label} />
    </label>
  )
  return <div className="flex flex-col gap-8">
    <form onSubmit={(e) => { e.preventDefault(); if (valid && dirty && !locked) save.mutate() }}>
      <Card>
        <CardHeader className={SEC_HEAD} title={c.title} description={c.subtitle} />
        <CardBody className={`${SEC_BODY} flex flex-col gap-5`}>
          {toggle('enabled', c.enabled)}
          <div className="grid gap-4 sm:grid-cols-2">
            <Field label={c.schedule} htmlFor="cleanup-frequency">
              <NativeSelect id="cleanup-frequency" value={weekly ? 'weekly' : 'daily'} disabled={locked} onChange={(e) => {
                const value = e.target.value === 'weekly'
                setWeekly(value)
                patch({ weekdays: value ? [1] : [] })
              }}><option value="daily">{c.daily}</option><option value="weekly">{c.weekdays}</option></NativeSelect>
            </Field>
            <Field label={c.time} htmlFor="cleanup-time" hint={c.timezone(state.timezone)}>
              <TimeSelect id="cleanup-time" required disabled={locked} value={`${String(draft.hour).padStart(2, '0')}:${String(draft.minute).padStart(2, '0')}`} onChange={(v) => {
                const [hour = 0, minute = 0] = v.split(':').map(Number)
                patch({ hour, minute })
              }} />
            </Field>
          </div>
          {weekly && <fieldset><legend className="mb-2 text-base font-medium text-title">{c.weekdays}</legend><div className="flex flex-wrap gap-x-5 gap-y-3">
            {c.days.map((day, index) => <label key={day} className="flex cursor-pointer items-center gap-2 text-sm text-body"><Checkbox checked={draft.weekdays.includes(index)} disabled={locked} onChange={(e) => patch({ weekdays: e.target.checked ? [...draft.weekdays, index].sort() : draft.weekdays.filter((d) => d !== index) })} />{day}</label>)}
          </div></fieldset>}
          <Field label={c.keep} hint={c.keepHint} htmlFor="cleanup-keep"><Input id="cleanup-keep" className="sm:max-w-48" type="number" min={1} max={20} step={1} required disabled={locked} value={draft.keep_deployments} onChange={(e) => patch({ keep_deployments: e.target.valueAsNumber })} /></Field>
          {toggle('build_cache', c.cache)}
          <Field label={c.cacheKeep} hint={c.cacheHint} htmlFor="cleanup-cache"><Input id="cleanup-cache" className="sm:max-w-48" type="number" min={0} max={1_048_576} step={1} required disabled={!draft.build_cache || locked} value={draft.build_cache_keep_gb} onChange={(e) => patch({ build_cache_keep_gb: e.target.valueAsNumber })} /></Field>
          {toggle('stopped_containers', c.stopped)}
          {toggle('temp_dirs', c.temp)}
          <div className="flex flex-col gap-2">
            <div className="grid gap-4 sm:grid-cols-2">
              <Field label={c.logDays} htmlFor="cleanup-log-days"><Input id="cleanup-log-days" type="number" min={1} max={365} step={1} required disabled={locked} value={draft.log_days} onChange={(e) => patch({ log_days: e.target.valueAsNumber })} /></Field>
              <Field label={c.logMb} htmlFor="cleanup-log-mb"><Input id="cleanup-log-mb" type="number" min={1} max={10240} step={1} required disabled={locked} value={draft.log_mb} onChange={(e) => patch({ log_mb: e.target.valueAsNumber })} /></Field>
            </div>
            <p className="font-desc text-sm text-description">{c.logHint}</p>
          </div>
          {save.error && <Callout tone="danger">{errorText(t, save.error)}</Callout>}
        </CardBody>
        <CardFooter className={cn(SEC_FOOT, 'justify-end')}><Button type="submit" variant="primary" size="sm" disabled={!dirty || !valid || locked} loading={save.isPending}>{t.common.save}</Button></CardFooter>
      </Card>
    </form>
    <Card>
      <CardHeader className={SEC_HEAD} title={c.results} description={c.runHint} actions={<Button variant="secondary" size="sm" disabled={locked || dirty} loading={state.running || run.isPending} onClick={() => run.mutate()}>{state.running ? c.running : c.run}</Button>} />
      <CardBody className={`${SEC_BODY} flex flex-col gap-4`} aria-live="polite" aria-busy={state.running}>
        {!state.results.length && <p className="font-desc text-sm text-description">{c.noResults}</p>}
        {state.results.map((result) => <NodeResult key={result.node_id} result={result} name={nodes.data?.items.find((n) => n.id === result.node_id)?.name ?? result.node_id} running={locked} onDelete={(volume) => setDeleting({ node: result.node_id, volume })} />)}
      </CardBody>
    </Card>
    {deleting && <DeleteVolume node={deleting.node} volume={deleting.volume} onClose={() => setDeleting(null)} />}
  </div>
}

function NodeResult({ result: r, name, running, onDelete }: { result: NodeCleanupResult; name: string; running: boolean; onDelete: (volume: OrphanVolume) => void }) {
  const t = useT()
  const c = t.nodeCleanup
  const lang = useLang()
  const rows = [[c.containers, r.containers_removed], [c.images, r.images_removed], [c.imageBytes, fmtBytes(r.image_bytes)], [c.cacheBytes, fmtBytes(r.build_cache_bytes)], [c.tempDirs, r.temp_dirs_removed], [c.tempBytes, fmtBytes(r.temp_bytes)], [c.logFiles, r.log_files_removed ?? 0], [c.logBytes, fmtBytes(r.log_bytes ?? 0)]] as const
  return <div className="flex min-w-0 flex-col gap-3 rounded-lg bg-fill-weak p-4">
    <div className="flex flex-wrap items-center justify-between gap-2"><h3 className="break-all font-medium text-title">{name}</h3><StatusPill tone={r.status === 'ok' ? 'live' : r.status === 'failed' ? 'failed' : 'idle'}>{c.status[r.status]}</StatusPill></div>
    <p className="font-desc text-xs text-description">{c.started}: {fmtDateTime(lang, r.started_at)} · {c.finished}: {fmtDateTime(lang, r.finished_at)}</p>
    {(r.status === 'ok' || r.status === 'failed') && <dl className="grid gap-x-6 gap-y-1 sm:grid-cols-2">{rows.map(([label, value]) => <div key={label} className="flex justify-between gap-3 text-sm"><dt className="text-description">{label}</dt><dd className="tabular-nums text-title">{value}</dd></div>)}</dl>}
    {r.error && <Callout tone="danger">{r.error}</Callout>}
    {r.warnings.map((warning, i) => <Callout key={i} tone="warn">{warning}</Callout>)}
    {r.orphan_volumes.length > 0 && <div className="flex flex-col gap-2 border-t border-border-light pt-3"><h4 className="font-medium text-title">{c.orphans}</h4><p className="font-desc text-sm text-description">{c.orphanHint}</p>
      {r.orphan_volumes.map((volume) => <div key={volume.name} className="flex flex-wrap items-center justify-between gap-3"><div className="min-w-0"><p className="break-all font-mono text-sm text-title">{volume.name}</p><p className="font-desc text-xs text-description">{volume.size_bytes < 0 ? c.unknownSize : fmtBytes(volume.size_bytes)} · {c.created}: {fmtDateTime(lang, volume.created_at)}</p></div><Button variant="danger-ghost" size="sm" disabled={running || r.status !== 'ok'} onClick={() => onDelete(volume)}>{t.common.delete}</Button></div>)}
    </div>}
  </div>
}

function DeleteVolume({ node, volume, onClose }: { node: string; volume: OrphanVolume; onClose: () => void }) {
  const t = useT()
  const qc = useQueryClient()
  const [typed, setTyped] = React.useState('')
  const del = useMutation({
    mutationFn: () => api.deleteNodeVolume(node, volume.name, typed),
    onSuccess: () => { toast(t.nodeCleanup.deleted); void qc.invalidateQueries({ queryKey: qk.nodeCleanup }); onClose() },
  })
  const ok = typed === volume.name && !del.isPending
  const submit = () => { if (ok) del.mutate() }
  return <Dialog open onOpenChange={(open) => { if (!open && !del.isPending) onClose() }}><DialogContent title={t.nodeCleanup.deleteTitle(volume.name)} description={t.nodeCleanup.deleteBody} dismissible={!del.isPending} footer={<><Button disabled={del.isPending} onClick={onClose}>{t.common.cancel}</Button><Button variant="danger" disabled={!ok} loading={del.isPending} onClick={submit}>{t.common.delete}</Button></>}>
    <form onSubmit={(e) => { e.preventDefault(); submit() }} className="flex flex-col gap-3"><Field label={t.common.typeToConfirm(volume.name)} htmlFor="cleanup-volume-confirm"><Input id="cleanup-volume-confirm" autoComplete="off" spellCheck={false} className="font-mono" value={typed} disabled={del.isPending} onChange={(e) => setTyped(e.target.value)} /></Field>{del.error && <Callout tone="danger">{errorText(t, del.error)}</Callout>}</form>
  </DialogContent></Dialog>
}

import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Check, DatabaseZap, HardDriveUpload, Loader2, TriangleAlert } from 'lucide-react'
import { ApiError, api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { RESTORE_STEPS, PITR_WINDOWS, inRanges, latestTarget, localMs, parseRanges, dayBounds, rangeDays, restoreStep, splitMs } from '@/lib/pitr'
import type { PitrBaseStatus, PitrRestore, PitrStatus, PitrView } from '@/lib/types'
import { cn, fmtBytes } from '@/lib/utils'
import { fmtDateTime, useLang, useT } from '@/i18n'
import { toastError } from '@/components/toast-error'
import { ErrorState } from '@/components/common'
import { ConfirmDialog } from '@/components/confirm'
import { SEC_BODY, SEC_HEAD } from '@/components/project-settings'
import { SettingsSkeleton } from '@/components/settings-skeleton'
import { StatusPill, type StatusTone } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardHeader } from '@/components/ui/card'
import { DatePicker } from '@/components/ui/date-picker'
import { TimeSelect } from '@/components/ui/time-select'
import { Field, Input, NativeSelect } from '@/components/ui/input'
import { Tooltip } from '@/components/ui/menu'
import { Callout, toast } from '@/components/ui/feedback'

const statusTone: Record<PitrStatus, StatusTone> = { disabled: 'idle', starting: 'building', streaming: 'live', retrying: 'pending', failed: 'failed' }
const baseTone: Record<PitrBaseStatus, StatusTone> = { running: 'building', succeeded: 'live', failed: 'failed', expired: 'idle' }

const isTerminal = (r: PitrRestore) => r.status === 'succeeded' || r.status === 'failed'

/**
 * Continuous archiving and restore-to-a-moment for a PostgreSQL database. A restore always makes
 * a new database service. Renders nothing for other database kinds (422 pitr_unsupported).
 */
export function DatabasePitrCard({ org, service, serviceName, environment, canWrite, isOwner, embedded = false }: { org: string; service: string; serviceName: string; environment: string; canWrite: boolean; isOwner: boolean; embedded?: boolean }) {
  const t = useT()
  const p = t.pitr
  const qc = useQueryClient()
  const key = qk.pitr(org, service, environment)
  const pitr = useQuery(q.pitr(org, service, environment))
  const [windowDays, setWindowDays] = React.useState(7)
  const [confirmOff, setConfirmOff] = React.useState(false)
  const [submitted, setSubmitted] = React.useState<PitrRestore>()
  const [finished, setFinished] = React.useState(false)
  const refreshAll = React.useCallback(() => {
    setFinished(true)
    void qc.invalidateQueries({ queryKey: ['org', org] })
  }, [qc, org])

  const set = (v: PitrView) => qc.setQueryData(key, v)
  const enable = useMutation({
    mutationFn: () => api.enablePitr(org, service, windowDays, environment),
    onSuccess: (v) => { set(v); toast(p.enabledToast) },
    onError: (e) => toastError(t, e),
  })
  const disable = useMutation({
    mutationFn: () => api.disablePitr(org, service, environment),
    onSuccess: (v) => { set(v); setConfirmOff(false); toast(p.disabledToast) },
    onError: (e) => toastError(t, e),
  })
  const base = useMutation({
    mutationFn: () => api.pitrBaseBackup(org, service, environment),
    onSuccess: () => { void qc.invalidateQueries({ queryKey: key }); toast(p.baseStarted) },
    onError: (e) => toastError(t, e),
  })

  if (pitr.isPending) return embedded ? <SettingsSkeleton variant="form" titled={false} /> : null
  if (pitr.isError) {
    if (pitr.error instanceof ApiError && pitr.error.code === 'pitr_unsupported') return null
    return <ErrorState error={pitr.error} onRetry={() => pitr.refetch()} />
  }
  const v = pitr.data
  if (!v) return null
  const active = v.restores.find((r) => !isTerminal(r)) ?? submitted
  const detail = v.status_detail

  return (
    <Card data-testid="database-pitr">
      <CardHeader
        className={SEC_HEAD}
        icon={embedded ? undefined : <DatabaseZap />}
        title={embedded ? undefined : p.title}
        description={p.subtitle}
        actions={
          v.enabled && (
            <>
              <Tooltip content={detail || p.status[v.status]}>
                <StatusPill tone={statusTone[v.status]}>{p.status[v.status]}</StatusPill>
              </Tooltip>
              {isOwner && <Button size="sm" onClick={() => setConfirmOff(true)}>{p.disable}</Button>}
            </>
          )
        }
      />
      <div className={cn(SEC_BODY, 'flex flex-col gap-6')}>
        {!v.enabled ? (
          <div className="flex flex-col gap-3">
            <p className="font-desc text-sm text-description">{p.disabledBody}</p>
            {isOwner ? (
              <form className="flex flex-col gap-2 sm:flex-row sm:items-end" onSubmit={(e) => { e.preventDefault(); enable.mutate() }}>
                <Field label={p.window} htmlFor="pitr-window" hint={p.windowHint} className="sm:w-48">
                  <NativeSelect id="pitr-window" value={String(windowDays)} onChange={(e) => setWindowDays(Number(e.target.value))}>
                    {PITR_WINDOWS.map((d) => <option key={d} value={d}>{p.windowDays(d)}</option>)}
                  </NativeSelect>
                </Field>
                <Button type="submit" variant="primary" loading={enable.isPending} className="sm:mb-6">{p.enable}</Button>
              </form>
            ) : (
              <p className="font-desc text-xs text-description">{p.ownerOnly}</p>
            )}
          </div>
        ) : (
          <>
            {detail && v.status !== 'streaming' && <Callout tone={v.status === 'failed' ? 'danger' : 'warn'}>{detail}</Callout>}
            <Overview v={v} />
            <Bases v={v} canWrite={canWrite} running={base.isPending} onRun={() => base.mutate()} />
            {isOwner && (!active || finished) && <RestoreForm org={org} service={service} serviceName={serviceName} environment={environment} v={v} onStarted={(r) => { setFinished(false); setSubmitted(r) }} />}
            {!isOwner && <p className="font-desc text-xs text-description">{p.ownerOnly}</p>}
            {active && <RestoreProgress key={active.id} org={org} service={service} restore={active} onDone={refreshAll} />}
          </>
        )}
      </div>
      <ConfirmDialog open={confirmOff} onOpenChange={setConfirmOff} danger title={p.disableTitle} body={p.disableBody} confirmLabel={p.disable} loading={disable.isPending} onConfirm={() => disable.mutate()} />
    </Card>
  )
}

function Row({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <div className="grid gap-1 sm:grid-cols-[8rem_1fr] sm:gap-4">
      <dt className="text-sm text-description">{label}</dt>
      <dd className="min-w-0 text-base text-title">{children}</dd>
    </div>
  )
}

function Overview({ v }: { v: PitrView }) {
  const p = useT().pitr
  const lang = useLang()
  const ranges = parseRanges(v.ranges)
  const at = (ms: number) => fmtDateTime(lang, new Date(ms).toISOString())
  return (
    <dl className="flex flex-col gap-2.5">
      <Row label={p.recoverable}>
        {ranges.length === 0 ? (
          <span className="font-desc text-sm text-description">{p.noRange}</span>
        ) : (
          <ul className="flex flex-col gap-0.5">
            {ranges.map((r) => (
              <li key={r.from} className="tabular-nums">{at(r.from)} – {at(r.to)}</li>
            ))}
          </ul>
        )}
        {v.gaps.length > 0 && (
          <ul className="mt-1 flex flex-col gap-0.5">
            {v.gaps.map((g) => (
              <li key={g.id} className="flex items-start gap-1.5 font-desc text-xs text-warning-fg">
                <TriangleAlert className="mt-px size-3.5 shrink-0" />
                {p.gapBetween(fmtDateTime(lang, g.from), fmtDateTime(lang, g.to))}
              </li>
            ))}
          </ul>
        )}
      </Row>
      <Row label={p.lag}><span className="tabular-nums">{p.lagValue(Math.round(v.lag_seconds), fmtBytes(v.lag_bytes))}</span></Row>
      <Row label={p.storage}><span className="tabular-nums">{fmtBytes(v.storage_bytes)}</span></Row>
    </dl>
  )
}

function Bases({ v, canWrite, running, onRun }: { v: PitrView; canWrite: boolean; running: boolean; onRun: () => void }) {
  const p = useT().pitr
  const lang = useLang()
  const rows = v.bases.slice(0, 5)
  const busy = running || v.bases.some((b) => b.status === 'running')
  return (
    <section className="flex flex-col gap-2" aria-labelledby="pitr-bases">
      <div className="flex items-center justify-between gap-3">
        <h4 id="pitr-bases" className="text-base font-medium text-title">{p.bases}</h4>
        {canWrite && (
          <Button size="sm" loading={busy} onClick={onRun}>
            {!busy && <HardDriveUpload />}
            {p.baseNow}
          </Button>
        )}
      </div>
      {rows.length === 0 ? (
        <p className="font-desc text-sm text-description">{p.noBases}</p>
      ) : (
        <ul className="flex flex-col divide-y divide-border-light border-t border-border-light">
          {rows.map((b) => (
            <li key={b.id} className="flex flex-wrap items-center justify-between gap-x-3 gap-y-1 py-2.5 text-sm">
              <span className="flex items-center gap-2">
                <StatusPill tone={baseTone[b.status]}>{p.baseStatus[b.status]}</StatusPill>
                <span className="text-subtitle">{p.baseTrigger[b.trigger] ?? b.trigger}</span>
              </span>
              <span className="tabular-nums text-description">
                {fmtDateTime(lang, b.started_at)}{b.size_bytes > 0 && ` · ${fmtBytes(b.size_bytes)}`}
              </span>
              {b.error && <span className="w-full text-xs text-danger-fg [overflow-wrap:anywhere]">{b.error}</span>}
            </li>
          ))}
        </ul>
      )}
    </section>
  )
}

function RestoreForm({ org, service, serviceName, environment, v, onStarted }: { org: string; service: string; serviceName: string; environment: string; v: PitrView; onStarted: (r: PitrRestore) => void }) {
  const t = useT()
  const p = t.pitr
  const lang = useLang()
  const days = rangeDays(v.ranges)
  const latest = latestTarget(v.ranges)
  const [date, setDate] = React.useState('')
  const [time, setTime] = React.useState('')
  const [name, setName] = React.useState('')
  // Start on the newest recoverable minute; the user only moves it back.
  React.useEffect(() => {
    if (date || latest === undefined) return
    const [d, tm] = splitMs(latest)
    setDate(d)
    setTime(tm)
  }, [date, latest])
  const ms = localMs(date, time)
  const valid = Number.isFinite(ms) && inRanges(ms, v.ranges)
  const bad = !!date && !!time && !valid
  const bounds = date ? dayBounds(v.ranges, date) : undefined
  const tz = React.useMemo(() => Intl.DateTimeFormat().resolvedOptions().timeZone, [])
  const start = useMutation({
    mutationFn: () => api.pitrRestore(org, service, { target_time: new Date(ms).toISOString().replace('.000Z', 'Z'), name: name.trim() || undefined }, environment),
    onSuccess: (r) => { onStarted(r); toast(p.restoreStarted) },
    onError: (e) => toastError(t, e),
  })
  if (!days) return null
  return (
    <section className="flex flex-col gap-3 border-t border-border-light pt-5" aria-labelledby="pitr-restore">
      <div>
        <h4 id="pitr-restore" className="text-base font-medium text-title">{p.restoreTitle}</h4>
        <p className="font-desc text-xs text-description">{p.restoreNote}</p>
      </div>
      <form className="flex flex-col gap-3" onSubmit={(e) => { e.preventDefault(); if (valid) start.mutate() }}>
        <div className="grid gap-3 sm:grid-cols-[11rem_8rem_1fr]">
          <Field label={p.date} htmlFor="pitr-date">
            <DatePicker id="pitr-date" lang={lang} labels={t.common.datePicker} value={date} min={days.min} max={days.max} onChange={setDate} aria-invalid={bad} />
          </Field>
          <Field label={p.time} htmlFor="pitr-time">
            <TimeSelect id="pitr-time" step={5} value={time} min={bounds?.min} max={bounds?.max} onChange={setTime} aria-invalid={bad || undefined} className="tabular-nums" />
          </Field>
          <Field label={p.name} htmlFor="pitr-name">
            <Input id="pitr-name" value={name} maxLength={63} placeholder={p.namePlaceholder(serviceName)} onChange={(e) => setName(e.target.value)} />
          </Field>
        </div>
        <p className={cn('font-desc text-xs', bad ? 'text-danger-fg' : 'text-description')} role={bad ? 'alert' : undefined}>
          {bad ? p.outOfRange : p.localTime(tz)}
        </p>
        <div>
          <Button type="submit" variant="primary" disabled={!valid} loading={start.isPending}>{p.restoreButton}</Button>
        </div>
      </form>
    </section>
  )
}

function RestoreProgress({ org, service, restore, onDone }: { org: string; service: string; restore: PitrRestore; onDone: () => void }) {
  const p = useT().pitr
  const lang = useLang()
  const live = useQuery({ ...q.pitrRestore(org, service, restore.id), initialData: restore, initialDataUpdatedAt: 0 })
  const r = live.data
  const done = isTerminal(r)
  const was = React.useRef(done)
  React.useEffect(() => {
    if (done && !was.current) onDone()
    was.current = done
  }, [done, onDone])
  const step = restoreStep(r.status)
  return (
    <section className="flex flex-col gap-3 rounded-lg bg-fill-weak p-4" aria-live="polite" data-testid="pitr-restore-progress">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h4 className="text-base font-medium text-title">{p.restoreTo(fmtDateTime(lang, r.target_time))}</h4>
        {r.status === 'succeeded' && (
          <Button size="sm" variant="primary" asChild>
            <Link to="/o/$org/services/$service" params={{ org, service: r.new_service_id }}>{p.openNew}</Link>
          </Button>
        )}
      </div>
      <ol className="flex flex-wrap items-center gap-x-4 gap-y-1 text-sm">
        {RESTORE_STEPS.map((s, i) => {
          const state = r.status === 'failed' ? 'todo' : r.status === 'succeeded' || i < step ? 'done' : i === step ? 'now' : 'todo'
          return (
            <li key={s} className={cn('flex items-center gap-1.5', state === 'now' ? 'font-medium text-title' : state === 'done' ? 'text-subtitle' : 'text-helper')} aria-current={state === 'now' ? 'step' : undefined}>
              {state === 'done' ? <Check className="size-3.5" /> : state === 'now' ? <Loader2 className="size-3.5 animate-spin" /> : <span className="size-3.5 rounded-full border border-border" />}
              {p.steps[s as keyof typeof p.steps]}
            </li>
          )
        })}
      </ol>
      {r.status === 'replaying' && r.replayed_until && <p className="font-desc text-xs text-description">{p.replayedUntil(fmtDateTime(lang, r.replayed_until))}</p>}
      {r.status === 'failed' && <Callout tone="danger" title={p.restoreFailed}>{r.error}</Callout>}
    </section>
  )
}

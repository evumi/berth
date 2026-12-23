import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Ellipsis, Eye, Pause, Pencil, Play, Plus, Radar, Trash2 } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import {
  MONITOR_INTERVALS,
  fmtPercent,
  monitorErrorField,
  monitorForm,
  monitorInput,
  monitorTone,
  sparklinePath,
  uptimeBars,
  uptimeTone,
  validateMonitorForm,
  type MonitorField,
  type MonitorForm,
  type UptimeMonitor,
} from '@/lib/alerts'
import type { List } from '@/lib/types'
import { cn } from '@/lib/utils'
import { errorText, fmtDateTime, relTime, useLang, useT } from '@/i18n'
import type { Messages } from '@/i18n/zh'
import { toastError } from '@/components/toast-error'
import { can, useOrgRole } from '@/components/shell'
import { Dot, ErrorState, Mono, RowStat, Segmented } from '@/components/common'
import { ConfirmDialog } from '@/components/confirm'
import { ListSkeleton } from '@/components/loading-skeleton'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Field, Input } from '@/components/ui/input'
import { Menu, MenuContent, MenuItem, MenuTrigger, Switch } from '@/components/ui/menu'
import { Callout, EmptyState, Skeleton, toast } from '@/components/ui/feedback'

// Full uptime reads as plain text; only a shortfall is colored.
const TONE_TEXT = { ok: 'text-title', warn: 'text-warning-fg', danger: 'text-danger-fg', neutral: 'text-description' } as const

/** A monitor's status: the dot carries the color, the label stays neutral. */
export function MonitorStatusBadge({ m }: { m: Pick<UptimeMonitor, 'status'> }) {
  const t = useT()
  return (
    <span className="inline-flex shrink-0 items-center gap-1.5 whitespace-nowrap text-sm text-body" data-status={m.status}>
      <Dot tone={monitorTone(m.status)} pulse={m.status === 'down'} />
      {t.uptime.status[m.status] ?? m.status}
    </span>
  )
}

/** Average latency of each 30-minute bucket over 24 h; decorative, the numbers sit beside it. */
export function Sparkline({ m, className }: { m: UptimeMonitor; className?: string }) {
  const t = useT()
  const w = 96
  const h = 24
  const d = sparklinePath(m.series ?? [], w, h)
  return (
    <svg viewBox={`0 0 ${w} ${h}`} width={w} height={h} className={cn('shrink-0 overflow-visible text-subtitle', className)} role="img" aria-label={t.uptime.sparkLabel(m.name)}>
      <line x1="0" x2={w} y1={h - 0.5} y2={h - 0.5} stroke="var(--border-light)" strokeWidth="1" />
      {d && <path d={d} fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinejoin="round" strokeLinecap="round" vectorEffect="non-scaling-stroke" />}
    </svg>
  )
}

/** 48 half-hour bars; color by share of passed checks. */
export function UptimeBars({ m }: { m: UptimeMonitor }) {
  const t = useT()
  const lang = useLang()
  const bars = uptimeBars(m.series ?? [])
  return (
    <div>
      <div className="flex h-8 items-stretch gap-[2px]" role="img" aria-label={t.uptime.barsLabel}>
        {bars.map((b) => {
          const time = fmtDateTime(lang, new Date(b.at).toISOString())
          const ok = b.ratio === null ? 0 : Math.round(b.ratio * b.total)
          return (
            <span
              key={b.at}
              title={b.ratio === null ? t.uptime.barEmpty(time) : t.uptime.barTitle(time, ok, b.total)}
              className={cn(
                'min-w-0 flex-1 rounded-[2px]',
                b.ratio === null ? 'bg-fill' : b.ratio >= 1 ? 'bg-success-fg' : b.ratio >= 0.9 ? 'bg-warning-fg' : 'bg-danger-fg',
              )}
            />
          )
        })}
      </div>
      <p className="mt-1 font-desc text-xs text-description">{t.uptime.barsLabel}</p>
    </div>
  )
}

function UptimeStat({ label, pct }: { label: string; pct: number | null }) {
  return (
    <div className="min-w-0">
      <div className="font-desc text-xs text-description">{label}</div>
      <div className={cn('text-base font-medium tabular-nums', TONE_TEXT[uptimeTone(pct)])}>{fmtPercent(pct)}</div>
    </div>
  )
}

function lastCheckText(t: Messages, lang: ReturnType<typeof useLang>, m: UptimeMonitor): string {
  if (!m.last_checked_at) return t.uptime.never
  const parts = [relTime(lang, m.last_checked_at)]
  if (m.last_error) parts.push(t.uptime.errorClass[m.last_error] ?? m.last_error)
  else if (m.last_status_code) parts.push(`${m.last_status_code} · ${t.uptime.latencyMs(m.last_latency_ms)}`)
  return parts.join(' · ')
}

// ---------- add / edit ----------

export interface MonitorPrefill {
  name?: string
  url: string
  service_id?: string
  environment_id?: string
  /** Shown in the dialog: what the monitor will be linked to. */
  linkedLabel?: string
}

export function MonitorDialog({
  org,
  monitor,
  prefill,
  onClose,
  onSaved,
}: {
  org: string
  monitor?: UptimeMonitor
  prefill?: MonitorPrefill
  onClose: () => void
  onSaved?: (m: UptimeMonitor) => void
}) {
  const t = useT()
  const qc = useQueryClient()
  const editing = !!monitor
  const [form, setForm] = React.useState<MonitorForm>(() => monitorForm(monitor ?? prefill))
  const [touched, setTouched] = React.useState<Partial<Record<MonitorField, boolean>>>({})
  const [submitted, setSubmitted] = React.useState(false)
  const [serverError, setServerError] = React.useState<unknown>(null)
  const errors = validateMonitorForm(form)
  const invalid = Object.keys(errors).length > 0

  const save = useMutation({
    mutationFn: () => {
      const input = monitorInput(form)
      return monitor ? api.updateMonitor(org, monitor.id, input) : api.createMonitor(org, input)
    },
    onSuccess: (m) => {
      void qc.invalidateQueries({ queryKey: qk.monitors(org) })
      toast(editing ? t.uptime.saved : t.uptime.created)
      onSaved?.(m)
      onClose()
    },
    onError: (e) => setServerError(e),
  })

  const set = (patch: Partial<MonitorForm>, field?: MonitorField) => {
    setForm((f) => ({ ...f, ...patch }))
    if (field) setTouched((x) => ({ ...x, [field]: true }))
    setServerError(null)
  }
  const serverField = serverError instanceof ApiError && serverError.code === 'invalid' ? monitorErrorField(serverError.field) : serverError ? 'other' : undefined
  const serverText = (() => {
    if (!serverError) return undefined
    const text = errorText(t, serverError)
    // A URL that resolves to a private address gets the plain explanation first.
    if (serverError instanceof ApiError && serverError.field === 'url' && /private|non-public|not public|local|loopback|metadata|mesh|reserved/i.test(serverError.message))
      return `${t.uptime.errors.blocked} ${t.errors.detail(serverError.message)}`
    return text
  })()
  const err = (f: MonitorField) => {
    if (serverField === f) return serverText
    const e = errors[f]
    return e && (touched[f] || submitted) ? t.uptime.errors[e] : undefined
  }
  const submit = () => {
    setSubmitted(true)
    if (!invalid && !save.isPending) save.mutate()
  }
  const linked = prefill?.linkedLabel

  return (
    <Dialog open onOpenChange={(o) => !o && !save.isPending && onClose()}>
      <DialogContent
        title={editing ? t.uptime.dialog.editTitle : t.uptime.dialog.addTitle}
        description={editing ? undefined : t.uptime.dialog.firstProbe}
        className="sm:max-w-lg"
        footer={
          <>
            <Button onClick={onClose} disabled={save.isPending}>
              {t.common.cancel}
            </Button>
            <Button variant="primary" loading={save.isPending} disabled={submitted && invalid} onClick={submit}>
              {editing ? t.common.save : t.common.add}
            </Button>
          </>
        }
      >
        <form
          className="flex flex-col gap-4"
          noValidate
          onSubmit={(e) => {
            e.preventDefault()
            submit()
          }}
        >
          {linked && <Callout>{t.uptime.dialog.linkedTo(linked)}</Callout>}
          <Field label={t.uptime.dialog.url} htmlFor="mon-url" hint={t.uptime.dialog.urlHint} error={err('url')}>
            <Input
              id="mon-url"
              type="url"
              inputMode="url"
              autoComplete="off"
              spellCheck={false}
              placeholder="https://example.com/health"
              value={form.url}
              onChange={(e) => set({ url: e.target.value })}
              onBlur={() => setTouched((x) => ({ ...x, url: true }))}
              aria-invalid={!!err('url')}
              className="font-mono"
              autoFocus={!editing && !prefill}
            />
          </Field>
          <Field label={t.uptime.dialog.name} htmlFor="mon-name" optional={t.common.optional} hint={t.uptime.dialog.nameHint} error={err('name')}>
            <Input id="mon-name" value={form.name} maxLength={100} onChange={(e) => set({ name: e.target.value }, 'name')} aria-invalid={!!err('name')} />
          </Field>
          <div className="grid gap-4 sm:grid-cols-2">
            <div className="flex min-w-0 flex-col gap-1.5">
              <span id="mon-method-label" className="text-base font-medium text-title">
                {t.uptime.dialog.method}
              </span>
              <Segmented
                aria-label={t.uptime.dialog.method}
                value={form.method}
                onChange={(v) => set({ method: v }, 'keyword')}
                options={[
                  { value: 'GET', label: 'GET' },
                  { value: 'HEAD', label: 'HEAD' },
                ]}
                className="self-start"
              />
              <p className="font-desc text-xs text-description">{t.uptime.dialog.methodHint}</p>
            </div>
            <div className="flex min-w-0 flex-col gap-1.5">
              <span className="text-base font-medium text-title">{t.uptime.dialog.interval}</span>
              <Segmented
                aria-label={t.uptime.dialog.interval}
                value={String(form.interval)}
                onChange={(v) => set({ interval: Number(v) }, 'timeout_seconds')}
                options={MONITOR_INTERVALS.map((s) => ({ value: String(s), label: t.uptime.intervals[s] ?? `${s}s` }))}
                className="self-start"
              />
            </div>
          </div>
          <div className="grid gap-4 sm:grid-cols-2">
            <Field label={t.uptime.dialog.timeout} htmlFor="mon-timeout" hint={t.uptime.dialog.timeoutHint} error={err('timeout_seconds')}>
              <Input
                id="mon-timeout"
                inputMode="numeric"
                value={form.timeout}
                onChange={(e) => set({ timeout: e.target.value }, 'timeout_seconds')}
                aria-invalid={!!err('timeout_seconds')}
              />
            </Field>
            <Field label={t.uptime.dialog.failures} htmlFor="mon-failures" hint={t.uptime.dialog.failuresHint} error={err('failures_before_alert')}>
              <Input
                id="mon-failures"
                inputMode="numeric"
                value={form.failures}
                onChange={(e) => set({ failures: e.target.value }, 'failures_before_alert')}
                aria-invalid={!!err('failures_before_alert')}
              />
            </Field>
          </div>
          <fieldset className="flex min-w-0 flex-col gap-1.5">
            <legend className="mb-1.5 text-base font-medium text-title">{t.uptime.dialog.expected}</legend>
            <div className="flex items-center gap-2">
              <Input
                inputMode="numeric"
                aria-label={t.uptime.dialog.statusMin}
                value={form.statusMin}
                onChange={(e) => set({ statusMin: e.target.value }, 'status_min')}
                aria-invalid={!!err('status_min')}
                className="w-24"
              />
              <span aria-hidden className="text-description">
                –
              </span>
              <Input
                inputMode="numeric"
                aria-label={t.uptime.dialog.statusMax}
                value={form.statusMax}
                onChange={(e) => set({ statusMax: e.target.value }, 'status_max')}
                aria-invalid={!!err('status_max')}
                className="w-24"
              />
            </div>
            {err('status_min') || err('status_max') ? (
              <p className="font-desc text-xs text-danger-fg" role="alert">
                {err('status_min') ?? err('status_max')}
              </p>
            ) : (
              <p className="font-desc text-xs text-description">{t.uptime.dialog.expectedHint}</p>
            )}
          </fieldset>
          <Field label={t.uptime.dialog.keyword} htmlFor="mon-keyword" optional={t.common.optional} hint={t.uptime.dialog.keywordHint} error={err('keyword')}>
            <Input
              id="mon-keyword"
              value={form.keyword}
              disabled={form.method === 'HEAD' && !form.keyword}
              onChange={(e) => set({ keyword: e.target.value }, 'keyword')}
              aria-invalid={!!err('keyword')}
            />
          </Field>
          <label className="flex items-center justify-between gap-4">
            <span className="min-w-0">
              <span className="block text-base font-medium text-title">{t.uptime.dialog.enabled}</span>
              <span className="block font-desc text-xs text-description">{t.uptime.dialog.enabledHint}</span>
            </span>
            <Switch checked={form.enabled} onCheckedChange={(v) => set({ enabled: v })} aria-label={t.uptime.dialog.enabled} />
          </label>
          {serverField === 'other' && <Callout tone="danger">{serverText}</Callout>}
          <button type="submit" hidden aria-hidden tabIndex={-1} />
        </form>
      </DialogContent>
    </Dialog>
  )
}

// ---------- details ----------

function MonitorDetailsDialog({ org, monitor, onClose }: { org: string; monitor: UptimeMonitor; onClose: () => void }) {
  const t = useT()
  const lang = useLang()
  const detail = useQuery(q.monitor(org, monitor.id))
  const m = detail.data ?? monitor
  const checks = detail.data?.checks ?? []
  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}>
      <DialogContent title={m.name} description={<Mono className="break-all">{`${m.method} ${m.url}`}</Mono>} className="sm:max-w-2xl">
        <div className="flex flex-col gap-4">
          <div className="flex flex-wrap items-center gap-x-6 gap-y-3">
            <MonitorStatusBadge m={m} />
            <UptimeStat label={t.uptime.uptime24h} pct={m.uptime_24h} />
            <UptimeStat label={t.uptime.uptime7d} pct={m.uptime_7d} />
            <div>
              <div className="font-desc text-xs text-description">{t.uptime.avgLatency}</div>
              <div className="text-base font-medium tabular-nums text-title">{m.avg_latency_ms_24h === null ? '—' : t.uptime.latencyMs(m.avg_latency_ms_24h)}</div>
            </div>
          </div>
          {(m.status === 'degraded' || m.status === 'down') && (
            <p className="font-desc text-sm text-description">{t.uptime.consecutive(m.consecutive_failures, m.failures_before_alert)}</p>
          )}
          <UptimeBars m={m} />
          <section aria-labelledby="mon-checks-title" className="min-w-0">
            <h3 id="mon-checks-title" className="mb-2 text-base font-medium text-title">
              {t.uptime.checks.title}
            </h3>
            {detail.isPending ? (
              <div className="space-y-2">
                <Skeleton className="h-4 w-full" />
                <Skeleton className="h-4 w-3/4" />
              </div>
            ) : detail.isError ? (
              <ErrorState error={detail.error} onRetry={() => void detail.refetch()} />
            ) : checks.length === 0 ? (
              <p className="font-desc text-sm text-description">{t.uptime.checks.empty}</p>
            ) : (
              <ul className="flex max-h-72 flex-col divide-y divide-border-light overflow-y-auto rounded-md border border-border-light" tabIndex={0} aria-label={t.uptime.checks.title}>
                {checks.map((c) => (
                  <li key={c.at} className="flex flex-wrap items-center gap-x-3 gap-y-0.5 px-3 py-2 font-desc text-sm">
                    <span className="w-28 shrink-0 tabular-nums text-description">{fmtDateTime(lang, c.at)}</span>
                    <Badge tone={c.ok ? 'ok' : 'danger'}>{c.ok ? t.uptime.checks.ok : t.uptime.checks.failed}</Badge>
                    <span className="tabular-nums text-subtitle">{c.status_code || '—'}</span>
                    <span className="tabular-nums text-description">{t.uptime.latencyMs(c.latency_ms)}</span>
                    {c.error_class && <span className="min-w-0 text-danger-fg">{t.uptime.errorClass[c.error_class] ?? c.error_class}</span>}
                  </li>
                ))}
              </ul>
            )}
          </section>
        </div>
      </DialogContent>
    </Dialog>
  )
}

// ---------- the org page ----------

export function UptimeMonitorsPanel({ org, adding, onAddingChange }: { org: string; adding: boolean; onAddingChange: (v: boolean) => void }) {
  const t = useT()
  const lang = useLang()
  const qc = useQueryClient()
  const canWrite = can(useOrgRole(org), 'member')
  const monitors = useQuery(q.monitors(org))
  const [editing, setEditing] = React.useState<UptimeMonitor | null>(null)
  const [viewing, setViewing] = React.useState<UptimeMonitor | null>(null)
  const [removing, setRemoving] = React.useState<UptimeMonitor | null>(null)
  const listKey = q.monitors(org).queryKey

  const toggle = useMutation({
    mutationFn: (m: UptimeMonitor) => api.updateMonitor(org, m.id, { enabled: !m.enabled }),
    onSuccess: (m) => {
      qc.setQueryData(listKey, (old: List<UptimeMonitor> | undefined) => (old ? { ...old, items: old.items.map((x) => (x.id === m.id ? m : x)) } : old))
      void qc.invalidateQueries({ queryKey: qk.monitors(org) })
      toast(m.enabled ? t.uptime.resumed(m.name) : t.uptime.paused(m.name))
    },
    onError: (e) => toastError(t, e),
  })
  const del = useMutation({
    mutationFn: (m: UptimeMonitor) => api.deleteMonitor(org, m.id),
    onSuccess: (_v, m) => {
      qc.setQueryData(listKey, (old: List<UptimeMonitor> | undefined) => (old ? { ...old, items: old.items.filter((x) => x.id !== m.id) } : old))
      void qc.invalidateQueries({ queryKey: qk.monitors(org) })
      toast(t.uptime.deleted)
    },
    onError: (e) => toastError(t, e),
    onSettled: () => setRemoving(null),
  })

  const items = monitors.data?.items ?? []
  return (
    <div className="flex flex-col gap-4">
      {!canWrite && <Callout>{t.uptime.memberOnly}</Callout>}
      {monitors.isPending ? (
        <Card>
          <ListSkeleton rows={4} />
        </Card>
      ) : monitors.isError ? (
        <ErrorState error={monitors.error} onRetry={() => void monitors.refetch()} />
      ) : items.length === 0 ? (
        <Card>
          <EmptyState
            icon={Radar}
            title={t.uptime.emptyTitle}
            body={t.uptime.emptyBody}
            action={
              canWrite && (
                <Button variant="primary" onClick={() => onAddingChange(true)}>
                  <Plus />
                  {t.uptime.add}
                </Button>
              )
            }
          />
        </Card>
      ) : (
        <ul className="flex flex-col divide-y divide-border-light" aria-label={t.uptime.title}>
          {items.map((m) => (
            <li key={m.id} className="flex min-w-0 items-center gap-4 py-4 first:pt-0 last:pb-0" data-testid="uptime-monitor" data-status={m.status}>
              <div className="min-w-0 flex-1">
                <button
                  type="button"
                  className="max-w-full truncate rounded-xs text-left text-base font-medium text-title underline-offset-4 hover:underline"
                  onClick={() => setViewing(m)}
                >
                  {m.name}
                </button>
                <p className="mt-1 flex min-w-0 items-center gap-1.5 text-sm">
                  <MonitorStatusBadge m={m} />
                  <span className="min-w-0 truncate text-description">{lastCheckText(t, lang, m)}</span>
                </p>
                <p className="mt-1 flex min-w-0 items-baseline gap-1.5 text-xs text-description">
                  <span className="shrink-0">{t.uptime.every(t.uptime.intervals[m.interval_seconds] ?? `${m.interval_seconds}s`)}</span>
                  <code className="min-w-0 truncate font-mono" title={m.url}>
                    {m.method !== 'GET' ? `${m.method} ` : ''}
                    {m.url}
                  </code>
                </p>
                {/* Phones have no room for the figures on the right. */}
                <p className="mt-1 text-xs tabular-nums text-description sm:hidden">
                  {t.uptime.uptime24h} {fmtPercent(m.uptime_24h)} · {t.uptime.uptime7d} {fmtPercent(m.uptime_7d)}
                </p>
              </div>
              <dl className="hidden shrink-0 gap-6 sm:flex">
                <RowStat label={t.uptime.uptime24h} className="w-20" valueClassName={TONE_TEXT[uptimeTone(m.uptime_24h)]}>{fmtPercent(m.uptime_24h)}</RowStat>
                <RowStat label={t.uptime.uptime7d} className="w-20" valueClassName={TONE_TEXT[uptimeTone(m.uptime_7d)]}>{fmtPercent(m.uptime_7d)}</RowStat>
                <RowStat label={t.uptime.avgLatency} className="w-20" valueClassName={m.avg_latency_ms_24h === null ? 'text-description' : undefined}>
                  {m.avg_latency_ms_24h === null ? '—' : t.uptime.latencyMs(m.avg_latency_ms_24h)}
                </RowStat>
              </dl>
              <Sparkline m={m} className="max-lg:hidden" />
              <div className="flex shrink-0 items-center gap-1">
                <Menu>
                  <MenuTrigger asChild>
                    <Button size="icon-sm" variant="ghost" aria-label={t.uptime.actions(m.name)} title={t.uptime.actions(m.name)}>
                      <Ellipsis />
                    </Button>
                  </MenuTrigger>
                  <MenuContent align="end">
                    <MenuItem onSelect={() => setViewing(m)}>
                      <Eye />
                      {t.uptime.details}
                    </MenuItem>
                    {canWrite && (
                      <>
                        <MenuItem onSelect={() => setEditing(m)}>
                          <Pencil />
                          {t.uptime.edit}
                        </MenuItem>
                        <MenuItem onSelect={() => toggle.mutate(m)} disabled={toggle.isPending}>
                          {m.enabled ? <Pause /> : <Play />}
                          {m.enabled ? t.uptime.pause : t.uptime.resume}
                        </MenuItem>
                        <MenuItem className="text-danger-fg data-[highlighted]:bg-danger-bg [&_svg]:text-danger-fg" onSelect={() => setRemoving(m)}>
                          <Trash2 />
                          {t.uptime.delete}
                        </MenuItem>
                      </>
                    )}
                  </MenuContent>
                </Menu>
              </div>
            </li>
          ))}
        </ul>
      )}

      {(adding || editing) && (
        <MonitorDialog
          key={editing?.id ?? 'new'}
          org={org}
          monitor={editing ?? undefined}
          onClose={() => {
            setEditing(null)
            onAddingChange(false)
          }}
        />
      )}
      {viewing && <MonitorDetailsDialog org={org} monitor={viewing} onClose={() => setViewing(null)} />}
      <ConfirmDialog
        open={!!removing}
        onOpenChange={(o) => !o && setRemoving(null)}
        title={t.uptime.deleteTitle}
        body={removing ? t.uptime.deleteBody(removing.name) : ''}
        danger
        confirmLabel={t.common.delete}
        loading={del.isPending}
        onConfirm={() => removing && del.mutate(removing)}
      />
    </div>
  )
}

// ---------- the service pages ----------

/** Uptime of monitors pointing at a service's domains (metrics tab). Renders nothing until it knows. */
export function ServiceUptimeCard({ org, service, environment }: { org: string; service: string; environment: string }) {
  const t = useT()
  const lang = useLang()
  const monitors = useQuery(q.serviceMonitors(org, service, environment))
  if (monitors.isPending) return <ListSkeleton rows={2} />
  // The list is an extra; a failure here must not get in the way of the metrics.
  if (monitors.isError) return null
  const items = monitors.data.items
  return (
    <section className="flex min-w-0 flex-col gap-4" aria-label={t.uptime.summary.title} data-testid="service-uptime">
      {/* The tab names this list: it opens with what it shows and the way to all monitors. */}
      <div className="flex flex-wrap items-baseline justify-between gap-x-4 gap-y-1">
        <p className="min-w-0 font-desc text-sm text-description">{t.uptime.summary.description}</p>
        <Link to="/o/$org/uptime" params={{ org }} className="shrink-0 rounded-xs font-desc text-sm text-subtitle underline-offset-4 hover:underline">
          {t.uptime.summary.viewAll}
        </Link>
      </div>
      {items.length === 0 ? (
        <p className="font-desc text-sm text-description">
          {t.uptime.summary.empty}{' '}
          <Link to="/o/$org/services/$service/domains" params={{ org, service }} search={{ env: environment }} className="text-title underline underline-offset-4">
            {t.uptime.summary.addFromDomains}
          </Link>
        </p>
      ) : (
        <ul className="flex flex-col divide-y divide-border-light">
          {items.map((m) => (
            <li key={m.id} className="flex min-w-0 items-center gap-4 py-4 first:pt-0 last:pb-0">
              <div className="min-w-0 flex-1">
                <div className="truncate text-base font-medium text-title">{m.name}</div>
                <p className="mt-1 flex min-w-0 items-center gap-1.5 text-sm">
                  <MonitorStatusBadge m={m} />
                  <span className="min-w-0 truncate text-description">{lastCheckText(t, lang, m)}</span>
                </p>
                <p className="mt-1 text-xs tabular-nums text-description sm:hidden">
                  {t.uptime.uptime24h} {fmtPercent(m.uptime_24h)} · {t.uptime.uptime7d} {fmtPercent(m.uptime_7d)}
                </p>
              </div>
              <dl className="hidden shrink-0 gap-6 sm:flex">
                <RowStat label={t.uptime.uptime24h} className="w-20" valueClassName={TONE_TEXT[uptimeTone(m.uptime_24h)]}>{fmtPercent(m.uptime_24h)}</RowStat>
                <RowStat label={t.uptime.uptime7d} className="w-20" valueClassName={TONE_TEXT[uptimeTone(m.uptime_7d)]}>{fmtPercent(m.uptime_7d)}</RowStat>
              </dl>
              <Sparkline m={m} className="max-lg:hidden" />
            </li>
          ))}
        </ul>
      )}
    </section>
  )
}

/** Monitors of one service/environment, for the domains tab's "Monitored" marks. */
export function useServiceMonitors(org: string, service: string, environment: string, enabled = true) {
  return useQuery({ ...q.serviceMonitors(org, service, environment), enabled })
}

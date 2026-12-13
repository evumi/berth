import * as React from 'react'
import { createFileRoute, Link } from '@tanstack/react-router'
import { useQuery } from '@tanstack/react-query'
import { colorLegend, defineChart, lineY } from '@tanstack/charts'
import { scaleLinear } from '@tanstack/charts/scales/linear'
import { crosshair } from '@tanstack/charts/crosshair'
import { Chart } from '@tanstack/charts/react'
import { Activity, ArrowDownUp, Cpu, Gauge, MemoryStick } from 'lucide-react'
import { q } from '@/lib/queries'
import { timeTooltip } from '@/lib/chart-tooltip'
import { httpMetricSeries } from '@/lib/metrics'
import type { InstanceMetrics, ReplicaPoint, ScaleEvent, ServiceMetricRollupPoint } from '@/lib/types'
import { cn, fmtBytes, fmtCpu, fmtMem, shortId } from '@/lib/utils'
import { fmtDateTime, localeFor, relTime, useLang, useT, type Lang } from '@/i18n'
import { useTelemetryText } from '@/i18n/telemetry'
import { Badge } from '@/components/ui/badge'
import { useServiceEnv } from '@/components/service-ctx'
import { ServiceUptimeCard } from '@/components/uptime'
import { ScaleEvents } from '@/components/autoscale'
import { Segmented } from '@/components/common'
import { Card } from '@/components/ui/card'
import { Button } from '@/components/ui/button'
import { tabCls, tabListCls } from '@/components/ui/tabs'
import { Callout, EmptyState, Skeleton } from '@/components/ui/feedback'

export const Route = createFileRoute('/o/$org/services/$service/metrics')({
  // ?view=probes and ?view=scaling open those sub-tabs; the monitoring view drops the parameter.
  validateSearch: (s: Record<string, unknown>): { view?: 'probes' | 'scaling' } => (s.view === 'probes' || s.view === 'scaling' ? { view: s.view } : {}),
  component: MetricsTab,
})

const RANGES = {
  '1h': 3600e3,
  '6h': 6 * 3600e3,
  '24h': 24 * 3600e3,
  '7d': 7 * 24 * 3600e3,
  '30d': 30 * 24 * 3600e3,
  '90d': 90 * 24 * 3600e3,
  '1y': 365 * 24 * 3600e3,
  '3y': 1095 * 24 * 3600e3,
} as const
type Range = keyof typeof RANGES

interface Row {
  t: number
  series: string
  v: number
}

function MetricsTab() {
  const t = useT()
  const { org, svc, env } = useServiceEnv()
  // A database has neither probes nor replicas to scale: it shows the charts alone.
  const database = svc.source.type === 'database'
  const search = Route.useSearch()
  const view = database ? 'monitor' : (search.view ?? 'monitor')
  const [range, setRange] = React.useState<Range>('1h')
  // The charts' time range sits at the end of the tab row, where a view's own controls go.
  const ranges = view === 'monitor' && (
    <div className="-mx-1 max-w-full overflow-x-auto px-1 scrollbar-none">
      <Segmented
        size="sm"
        aria-label={t.metrics.rangeLabel}
        value={range}
        onChange={setRange}
        overflowAfter="90d"
        options={(Object.keys(RANGES) as Range[]).map((r) => ({ value: r, label: t.metrics.range[r] ?? r }))}
      />
    </div>
  )
  return (
    <div className="flex flex-col gap-4">
      {database ? (
        <div className="flex justify-end">{ranges}</div>
      ) : (
        <div className="flex min-w-0 flex-col gap-3 sm:flex-row sm:items-end sm:gap-4">
          <nav aria-label={t.metrics.views.label} className={tabListCls + ' sm:flex-1'}>
            {(['monitor', 'probes', 'scaling'] as const).map((v) => {
              const active = v === view
              return (
                <Link
                  key={v}
                  to="/o/$org/services/$service/metrics"
                  params={{ org, service: svc.id }}
                  search={{ ...(v === 'monitor' ? {} : { view: v }), ...(env.kind === 'production' ? {} : { env: env.id }) }}
                  replace
                  aria-current={active ? 'page' : undefined}
                  className={tabCls(active)}
                >
                  {t.metrics.views[v]}
                </Link>
              )
            })}
          </nav>
          {ranges && <div className="shrink-0 max-sm:self-end sm:pb-1">{ranges}</div>}
        </div>
      )}
      {view === 'probes' ? (
        <ServiceUptimeCard org={org} service={svc.id} environment={env.id} />
      ) : view === 'scaling' ? (
        <ScaleEvents org={org} service={svc.id} environment={env.id} />
      ) : (
        <MonitorView range={range} />
      )}
    </div>
  )
}

function MonitorView({ range }: { range: Range }) {
  const t = useT()
  const telT = useTelemetryText()
  const lang = useLang()
  const { org, svc, env } = useServiceEnv()
  // Ceil to the minute so 7d / 90d requests stay inside their expected hot tier boundaries.
  const [clock, setClock] = React.useState(Date.now)
  React.useEffect(() => { const timer = setInterval(() => setClock(Date.now()), 30_000); return () => clearInterval(timer) }, [])
  const since = new Date(Math.ceil((clock - RANGES[range]) / 60e3) * 60e3).toISOString()
  const m = useQuery(q.metrics(org, svc.id, env.id, since))
  const isDatabase = svc.source.type === 'database'
  const domains = useQuery({ ...q.domains(org, svc.id, env.id), enabled: !isDatabase })
  // Database external ports use TCP; only domain-backed HTTP ingress has these counters.
  const hasHTTPIngress = !isDatabase && domains.data?.items.some((d) => svc.public || d.storage_endpoint)
  const items = m.data?.items ?? []
  const rollupSeries = m.data?.series ?? []
  const isRollup = rollupSeries.length > 0
  const resolutionSeconds = m.data?.resolution_seconds ?? 3600
  const replicaPoints = m.data?.replicas ?? []
  const scaleEvents = m.data?.scale_events ?? []
  const has = items.some((i) => i.points.length > 1) || rollupSeries.length > 0
  const rows = React.useMemo(() => {
    const r = isRollup ? rollupToRows(rollupSeries, resolutionSeconds, telT.rollupAvg, telT.rollupMax) : toRows(items)
    return { ...r, net: r.net.map((x) => ({ ...x, series: x.series === 'rx' ? t.metrics.rx : t.metrics.tx })) }
  }, [items, isRollup, rollupSeries, resolutionSeconds, t, telT.rollupAvg, telT.rollupMax])
  const replicaRows = React.useMemo(() => {
    if (replicaPoints.length > 0) return toReplicaStepRows(replicaPoints, t.metrics.replicas)
    if (!isRollup) return []
    return rollupSeries
      .map((p) => ({ t: Date.parse(p.at), series: t.metrics.replicas, v: Math.round(p.replicas_max || p.replicas_avg) }))
      .filter((p) => !Number.isNaN(p.t))
  }, [replicaPoints, isRollup, rollupSeries, t.metrics.replicas])
  const latestReplicas = replicaPoints.length
    ? replicaPoints[replicaPoints.length - 1]!.replicas
    : isRollup
      ? Math.round(rollupSeries[rollupSeries.length - 1]!.replicas_max || rollupSeries[rollupSeries.length - 1]!.replicas_avg)
      : svc.replicas
  const latest = isRollup ? rollupSummary(rollupSeries, resolutionSeconds) : summary(items)

  return (
    <div className="flex flex-col gap-6">
      {m.isPlaceholderData && <span role="status" className="sr-only">{t.metrics.updating}</span>}
      {hasHTTPIngress && <HTTPMetricsSection org={org} service={svc.id} environment={env.id} since={since} />}
      {m.isPending ? (
        <div className="grid gap-3 lg:grid-cols-2">
          {[0, 1, 2].map((i) => (
            <div key={i} className={cn('rounded-lg bg-fill-weak p-4', i === 2 && 'lg:col-span-2')}>
              <Skeleton className="h-3.5 w-24" />
              <Skeleton className="mt-3 h-5 w-32" />
              <Skeleton className="mt-4 h-44 w-full rounded-md" />
            </div>
          ))}
        </div>
      ) : !has ? (
        <Card>
          <EmptyState icon={Activity} title={t.metrics.emptyTitle} body={t.metrics.emptyBody} />
        </Card>
      ) : (
        <div className="grid gap-3 lg:grid-cols-2">
          <MetricCard
            icon={<Cpu />}
            title={t.metrics.cpu}
            headline={`${fmtCpu(latest.cpu)} ${t.metrics.cores}`}
            sub={`/ ${fmtCpu(svc.resources.cpu_milli * Math.max(1, isRollup ? latestReplicas : items.length))}`}
            rows={rows.cpu}
            lang={lang}
            kind="cpu"
            label={t.metrics.cpu}
            legend={isRollup || items.length > 1}
          />
          <MetricCard
            icon={<MemoryStick />}
            title={t.metrics.memory}
            headline={fmtMem(latest.mem)}
            sub={`/ ${fmtMem(svc.resources.memory_mb * Math.max(1, isRollup ? latestReplicas : items.length))}`}
            rows={rows.mem}
            lang={lang}
            kind="mem"
            label={t.metrics.memory}
            legend={isRollup || items.length > 1}
          />
          <MetricCard
            icon={<ArrowDownUp />}
            className="lg:col-span-2"
            title={t.metrics.network}
            headline={`↓ ${fmtBytes(latest.rx)}/s  ↑ ${fmtBytes(latest.tx)}/s`}
            rows={rows.net}
            lang={lang}
            kind="net"
            label={t.metrics.network}
            legend
          />
          {!isDatabase && replicaRows.length > 1 && (
            <ReplicaOverlayCard
              className="lg:col-span-2"
              title={t.metrics.replicas}
              headline={t.metrics.replicasCount(latestReplicas)}
              sub={svc.autoscale ? `${svc.autoscale.min}–${svc.autoscale.max}` : undefined}
              rows={replicaRows}
              events={scaleEvents}
              lang={lang}
              label={t.metrics.replicas}
              markersLabel={t.metrics.scaleMarkers}
            />
          )}
        </div>
      )}
    </div>
  )
}

function HTTPMetricsSection({ org, service, environment, since }: { org: string; service: string; environment: string; since: string }) {
  const t = useT()
  const lang = useLang()
  const query = useQuery(q.httpMetrics(org, service, environment, since))
  const data = query.data
  const points = data?.points ?? []
  const statuses = new Map<string, number>()
  let total = 0
  let serverErrors = 0
  for (const p of points) {
    total += p.requests
    for (const [code, count] of Object.entries(p.statuses)) {
      statuses.set(code, (statuses.get(code) ?? 0) + count)
      if (code.startsWith('5')) serverErrors += count
    }
  }
  const codes = [...statuses].filter(([, count]) => count > 0).sort(([a], [b]) => Number(a) - Number(b))
  const fmt = new Intl.NumberFormat(localeFor(lang), { maximumFractionDigits: 2 })
  const percent = (v: number) => total ? `${fmt.format(v / total * 100)}%` : '0%'
  const { rows, gaps } = httpMetricSeries(points, data?.resolution_seconds ?? 60)
  const httpSpanMs = points.length >= 2 ? Math.abs(Date.parse(points[points.length - 1]!.at) - Date.parse(points[0]!.at)) : 0
  const isDailyHTTP = (data?.resolution_seconds ?? 60) >= 86400
  const gapTime = new Intl.DateTimeFormat(
    lang === 'en' ? 'en-GB' : localeFor(lang),
    isDailyHTTP
      ? { year: '2-digit', month: 'numeric', day: 'numeric' }
      : {
          ...(httpSpanMs > 200 * 24 * 3600e3 ? { year: '2-digit' as const } : {}),
          month: 'numeric',
          day: 'numeric',
          hour: '2-digit',
          minute: '2-digit',
          hour12: false,
        },
  )
  return <section className="flex flex-col gap-3 border-b border-border-light pb-6" aria-label={t.metrics.http}>
    <div>
      <h3 className="text-base font-medium text-title">{t.metrics.http}</h3>
      <p className="mt-0.5 font-desc text-xs text-description">{t.metrics.httpScope}</p>
    </div>
    {query.isError ? <Callout tone="danger" action={<Button size="sm" variant="secondary" onClick={() => query.refetch()}>{t.metrics.retry}</Button>}>{t.metrics.httpError}</Callout>
      : query.isPending ? <div className="rounded-lg bg-fill-weak p-4"><Skeleton className="h-44 w-full rounded-md" /></div>
      : points.length === 0 ? <Card><EmptyState icon={Activity} title={t.metrics.httpEmpty} body={t.metrics.httpEmptyBody} /></Card>
      : <>
        {query.isPlaceholderData && <p role="status" className="font-desc text-xs text-description">{t.metrics.updating}</p>}
        {data?.stale && <p role="status" className="font-desc text-xs text-description">{t.metrics.httpStale}</p>}
        {gaps.length > 0 && <details className="rounded-lg bg-fill-weak px-3.5 py-2.5 font-desc text-xs text-description">
          <summary className="cursor-pointer font-medium text-subtitle">{t.metrics.httpGaps(gaps.length)}</summary>
          <p className="mt-2">{t.metrics.httpGapsBody}</p>
          <ul className="mt-2 max-h-32 overflow-auto font-mono tabular-nums">
            {gaps.map((gap) => <li key={gap.from}>{gapTime.format(gap.from)}{gap.to > gap.from ? ` – ${gapTime.format(gap.to)}` : ''}</li>)}
          </ul>
        </details>}
        <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
          {[[t.metrics.latestQPS, data?.stale ? '—' : fmt.format(points[points.length - 1]!.qps)], [t.metrics.requests, fmt.format(total)], [t.metrics.serverErrors, percent(serverErrors)]].map(([label, value]) =>
            <div key={label} className="rounded-lg bg-fill-weak p-4"><div className="font-desc text-xs text-description">{label}</div><div className="mt-1.5 text-2xl font-medium tabular-nums text-title">{value}</div></div>)}
        </div>
        <div className="grid gap-3 lg:grid-cols-2">
          <MetricCard icon={<Activity />} title={t.metrics.qps} headline="" sub={t.metrics.httpWindow(data!.resolution_seconds)} rows={rows} lang={lang} kind="qps" label={t.metrics.qps} legend={false} />
          <div className="min-w-0 rounded-lg bg-fill-weak p-4">
            <h4 className="text-sm font-medium text-subtitle">{t.metrics.statusCodes}</h4>
            <div className="my-4 flex h-2 overflow-hidden rounded-full bg-fill" aria-hidden="true">
              {codes.map(([code, count]) => <span key={code} style={{ width: `${count / total * 100}%`, background: statusColor(code) }} />)}
            </div>
            <div className="max-h-56 overflow-auto scrollbar-thin">
              <table className="w-full text-sm tabular-nums">
                <thead><tr className="font-desc text-xs text-description"><th className="pb-2 text-left font-normal">{t.metrics.status}</th><th className="pb-2 text-right font-normal">{t.metrics.requests}</th><th className="pb-2 text-right font-normal">{t.metrics.share}</th></tr></thead>
                <tbody>{codes.map(([code, count]) => <tr key={code} className="border-t border-border-light"><td className="py-2 font-mono"><span className="mr-2 inline-block size-2 rounded-full" style={{ background: statusColor(code) }} />{code}</td><td className="text-right">{fmt.format(count)}</td><td className="text-right text-description">{percent(count)}</td></tr>)}</tbody>
              </table>
            </div>
          </div>
        </div>
      </>}
  </section>
}

function statusColor(code: string) {
  return ({ '1': 'var(--text-helper)', '2': 'var(--success)', '3': 'var(--info)', '4': 'var(--warning)', '5': 'var(--danger)' } as Record<string, string>)[code[0]!] ?? 'var(--text-helper)'
}

function toRows(items: InstanceMetrics[]) {
  const cpu: Row[] = []
  const mem: Row[] = []
  const rx = new Map<number, number>()
  const tx = new Map<number, number>()
  for (const ins of items) {
    const name = shortId(ins.instance_id)
    ins.points.forEach((p, i) => {
      const at = Date.parse(p.at)
      cpu.push({ t: at, series: name, v: p.cpu_milli })
      mem.push({ t: at, series: name, v: p.memory_mb })
      // net_*_bytes are bytes moved since the previous point (docs/API.md); show a per-second rate.
      const prev = ins.points[i - 1]
      const secs = prev ? Math.max(1, (at - Date.parse(prev.at)) / 1000) : 60
      rx.set(at, (rx.get(at) ?? 0) + p.net_rx_bytes / secs)
      tx.set(at, (tx.get(at) ?? 0) + p.net_tx_bytes / secs)
    })
  }
  const net: Row[] = [
    ...[...rx].map(([t, v]) => ({ t, series: 'rx', v })),
    ...[...tx].map(([t, v]) => ({ t, series: 'tx', v })),
  ].sort((a, b) => a.t - b.t)
  return { cpu, mem, net }
}

function summary(items: InstanceMetrics[]) {
  let cpu = 0
  let mem = 0
  let rx = 0
  let tx = 0
  for (const ins of items) {
    const p = ins.points[ins.points.length - 1]
    const prev = ins.points[ins.points.length - 2]
    if (!p) continue
    const secs = prev ? Math.max(1, (Date.parse(p.at) - Date.parse(prev.at)) / 1000) : 60
    cpu += p.cpu_milli
    mem += p.memory_mb
    rx += p.net_rx_bytes / secs
    tx += p.net_tx_bytes / secs
  }
  return { cpu, mem, rx, tx }
}

function rollupToRows(series: ServiceMetricRollupPoint[], resolutionSeconds: number, avgLabel: string, maxLabel: string) {
  const cpu: Row[] = []
  const mem: Row[] = []
  const net: Row[] = []
  const secs = Math.max(1, resolutionSeconds || 3600)
  for (const p of series) {
    const at = Date.parse(p.at)
    if (Number.isNaN(at)) continue
    cpu.push({ t: at, series: avgLabel, v: p.cpu_milli_avg })
    cpu.push({ t: at, series: maxLabel, v: p.cpu_milli_max })
    mem.push({ t: at, series: avgLabel, v: p.memory_mb_avg })
    mem.push({ t: at, series: maxLabel, v: p.memory_mb_max })
    net.push({ t: at, series: 'rx', v: p.net_rx_bytes / secs })
    net.push({ t: at, series: 'tx', v: p.net_tx_bytes / secs })
  }
  return { cpu, mem, net }
}

function rollupSummary(series: ServiceMetricRollupPoint[], resolutionSeconds: number) {
  const last = series[series.length - 1]
  if (!last) return { cpu: 0, mem: 0, rx: 0, tx: 0 }
  const secs = Math.max(1, resolutionSeconds || 3600)
  return {
    cpu: last.cpu_milli_avg,
    mem: last.memory_mb_avg,
    rx: last.net_rx_bytes / secs,
    tx: last.net_tx_bytes / secs,
  }
}

const FORMATS = {
  qps: (v: number) => `${new Intl.NumberFormat('en', { maximumFractionDigits: 2 }).format(v)}/s`,
  cpu: (v: number) => fmtCpu(v),
  mem: (v: number) => fmtMem(Math.round(v)),
  net: (v: number) => `${fmtBytes(v)}/s`,
  replicas: (v: number) => String(Math.round(v)),
}

/** Expand replica time points into a stepped curve (horizontal holds, vertical jumps). */
function toReplicaStepRows(points: ReplicaPoint[], series: string): Row[] {
  const rows: Row[] = []
  let prev: number | null = null
  for (const p of points) {
    const t = Date.parse(p.at)
    if (Number.isNaN(t)) continue
    if (prev !== null && prev !== p.replicas) {
      rows.push({ t, series, v: prev })
    }
    rows.push({ t, series, v: p.replicas })
    prev = p.replicas
  }
  return rows
}

function ReplicaOverlayCard({
  title,
  headline,
  sub,
  rows,
  events,
  lang,
  label,
  markersLabel,
  className,
}: {
  title: string
  headline: string
  sub?: string
  rows: Row[]
  events: ScaleEvent[]
  lang: Lang
  label: string
  markersLabel: string
  className?: string
}) {
  const span = rows.length ? rows[rows.length - 1]!.t - rows[0]!.t : 0
  const maxY = Math.max(2, ...rows.map((r) => r.v))
  const definition = React.useMemo(
    () =>
      defineChart({
        marks: [
          lineY(rows, { x: 't', y: 'v', z: 'series', strokeWidth: 2, stroke: '#0f766e' }),
          crosshair({ x: true, y: false }),
        ],
        scales: {
          x: { scale: scaleLinear, axis: { ticks: { count: 5, format: timeFmt(lang, span), size: 0 } } },
          y: { scale: scaleLinear().domain([0, maxY]), nice: true, grid: true, axis: { ticks: { count: 4, format: FORMATS.replicas, size: 0 } } },
        },
        focus: 'group-x',
        tooltip: timeTooltip(lang, FORMATS.replicas, label, span),
      }),
    [rows, lang, span, maxY, label],
  )
  return (
    <div className={cn('min-w-0 rounded-lg bg-fill-weak', className)} data-testid="metrics-replicas-card">
      <div className="flex flex-col gap-1 px-4 pb-1 pt-3.5">
        <span className="inline-flex items-center gap-1.5 text-sm font-medium text-subtitle [&_svg]:size-3.5 [&_svg]:text-description">
          <Gauge />
          {title}
        </span>
        <span className="min-w-0">
          <span className="whitespace-pre text-2xl font-medium tabular-nums text-title">{headline}</span>
          {sub && <span className="ml-1.5 font-desc text-xs tabular-nums text-description">{sub}</span>}
        </span>
      </div>
      <div className="chart-host px-2 pb-3 sm:px-3" style={chartVars}>
        <Chart definition={definition} height={170} initialWidth={560} ariaLabel={label} />
      </div>
      {events.length > 0 && (
        <div className="border-t border-border-light px-4 py-3">
          <div className="mb-1.5 text-xs font-medium text-description">{markersLabel}</div>
          <ul className="flex flex-wrap gap-2">
            {events.slice(0, 8).map((ev) => (
              <li key={ev.id} className="inline-flex items-center gap-1.5 rounded-md bg-surface px-2 py-1 text-xs" title={`${fmtDateTime(lang, ev.at)} · ${ev.reason}`}>
                <Badge tone={ev.blocked ? 'warn' : 'neutral'}>
                  {ev.from} → {ev.to}
                </Badge>
                <span className="text-description">{relTime(lang, ev.at)}</span>
                {ev.reason && <span className="max-w-48 truncate text-body">{ev.reason}</span>}
              </li>
            ))}
          </ul>
        </div>
      )}
    </div>
  )
}

function timeFmt(lang: Lang, spanMs: number) {
  const day = spanMs > 36 * 3600e3
  const multiYear = spanMs > 200 * 24 * 3600e3
  const f = new Intl.DateTimeFormat(
    lang === 'en' ? 'en-GB' : localeFor(lang),
    day
      ? multiYear
        ? { year: '2-digit', month: 'numeric', day: 'numeric' }
        : { month: 'numeric', day: 'numeric' }
      : { hour: '2-digit', minute: '2-digit', hour12: false },
  )
  return (v: number) => f.format(v)
}

// The chart tooltip in the app's popover style.
const chartVars = {
  '--ts-chart-tooltip-background': 'var(--surface-strong)',
  '--ts-chart-tooltip-border': '0.5px solid var(--border-light)',
  '--ts-chart-tooltip-border-radius': 'var(--r-sm)',
  '--ts-chart-tooltip-color': 'var(--text-body)',
  '--ts-chart-tooltip-font': '400 12px/16px var(--font-description)',
  '--ts-chart-tooltip-shadow': 'var(--shadow-popover)',
  '--ts-chart-tooltip-active-row-background': 'var(--fill-weak)',
  '--ts-chart-crosshair-label-halo': 'var(--surface-medium)',
  '--ts-chart-crosshair-marker-fill': 'var(--surface-medium)',
} as React.CSSProperties

function MetricCard({
  icon,
  title,
  headline,
  sub,
  rows,
  lang,
  kind,
  label,
  legend,
  className,
}: {
  icon: React.ReactNode
  title: string
  headline: string
  sub?: string
  rows: Row[]
  lang: Lang
  kind: keyof typeof FORMATS
  label: string
  legend: boolean
  className?: string
}) {
  const { minT, span, singleTimestamp } = React.useMemo(() => {
    if (rows.length === 0) return { minT: 0, span: 0, singleTimestamp: false }
    let lo = Infinity
    let hi = -Infinity
    for (const r of rows) {
      if (r.t < lo) lo = r.t
      if (r.t > hi) hi = r.t
    }
    const s = Math.max(0, hi - lo)
    return { minT: lo, span: s, singleTimestamp: s === 0 }
  }, [rows])
  const definition = React.useMemo(
    () =>
      defineChart({
        marks: [
          lineY(rows, {
            x: 't',
            y: 'v',
            z: 'series',
            strokeWidth: 2,
            points: singleTimestamp,
            ...(kind === 'qps' ? { stroke: 'var(--chart-1)' } : {}),
          }),
          crosshair({ x: true, y: false }),
        ],
        scales: {
          x: {
            scale: singleTimestamp
              ? scaleLinear().domain([minT - 12 * 3600e3, minT + 12 * 3600e3])
              : scaleLinear,
            axis: { ticks: { count: 5, format: timeFmt(lang, span), size: 0 } },
          },
          y: { scale: kind === 'qps' ? scaleLinear().domain([0, Math.max(1, ...rows.map((r) => r.v))]) : scaleLinear, nice: true, grid: true, axis: { ticks: { count: 4, format: FORMATS[kind], size: 0 } } },
        },
        color: legend ? { legend: colorLegend({}) } : undefined,
        focus: 'group-x',
        tooltip: timeTooltip(lang, FORMATS[kind], kind === 'qps' ? label : undefined, span),
      }),
    [rows, lang, minT, span, singleTimestamp, kind, legend, label],
  )
  return (
    <div className={cn('min-w-0 rounded-lg bg-fill-weak', className)}>
      <div className="flex flex-col gap-1 px-4 pb-1 pt-3.5">
        <span className="inline-flex items-center gap-1.5 text-sm font-medium text-subtitle [&_svg]:size-3.5 [&_svg]:text-description">
          {icon}
          {title}
        </span>
        {(headline || sub) && (
          <span className="min-w-0">
            {headline && <span className="whitespace-pre text-2xl font-medium tabular-nums text-title">{headline}</span>}
            {sub && <span className={cn('font-desc text-xs tabular-nums text-description', headline && 'ml-1.5')}>{sub}</span>}
          </span>
        )}
      </div>
      <div className="chart-host px-2 pb-3 sm:px-3" style={chartVars}>
        <Chart definition={definition} height={200} initialWidth={560} ariaLabel={label} />
      </div>
    </div>
  )
}

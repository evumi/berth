import * as React from 'react'
import { createFileRoute } from '@tanstack/react-router'
import { useQuery } from '@tanstack/react-query'
import { colorLegend, defineChart, lineY } from '@tanstack/charts'
import { scaleLinear } from '@tanstack/charts/scales/linear'
import { crosshair } from '@tanstack/charts/crosshair'
import { Chart } from '@tanstack/charts/react'
import { Activity, ArrowDownUp, Cpu, MemoryStick } from 'lucide-react'
import { q } from '@/lib/queries'
import { timeTooltip } from '@/lib/chart-tooltip'
import type { InstanceMetrics } from '@/lib/types'
import { fmtBytes, fmtCpu, fmtMem, shortId } from '@/lib/utils'
import { useLang, useT, type Lang } from '@/i18n'
import { useServiceEnv } from '@/components/service-ctx'
import { Segmented } from '@/components/common'
import { Card } from '@/components/ui/card'
import { EmptyState, Skeleton } from '@/components/ui/feedback'

export const Route = createFileRoute('/o/$org/services/$service/metrics')({
  component: MetricsTab,
})

const RANGES = { '1h': 3600e3, '6h': 6 * 3600e3, '24h': 24 * 3600e3, '7d': 7 * 24 * 3600e3 } as const
type Range = keyof typeof RANGES

interface Row {
  t: number
  series: string
  v: number
}

function MetricsTab() {
  const t = useT()
  const lang = useLang()
  const { org, svc, env } = useServiceEnv()
  const [range, setRange] = React.useState<Range>('1h')
  // Round to the minute so the query key is stable between renders.
  const since = React.useMemo(() => new Date(Math.floor((Date.now() - RANGES[range]) / 60e3) * 60e3).toISOString(), [range])
  const m = useQuery(q.metrics(org, svc.id, env.id, since))
  const items = m.data?.items ?? []
  const has = items.some((i) => i.points.length > 1)
  const rows = React.useMemo(() => {
    const r = toRows(items)
    return { ...r, net: r.net.map((x) => ({ ...x, series: x.series === 'rx' ? t.metrics.rx : t.metrics.tx })) }
  }, [items, t])
  const latest = summary(items)

  return (
    <div className="flex flex-col gap-3">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <h2 className="text-lg font-medium text-title">{t.metrics.title}</h2>
        <Segmented
          size="sm"
          value={range}
          onChange={setRange}
          options={(Object.keys(RANGES) as Range[]).map((r) => ({ value: r, label: t.metrics.range[r] ?? r }))}
        />
      </div>
      {m.isPending ? (
        <div className="grid gap-3 lg:grid-cols-2">
          {[0, 1, 2].map((i) => (
            <Card key={i} className="p-4">
              <Skeleton className="h-3.5 w-24" />
              <Skeleton className="mt-3 h-5 w-32" />
              <div className="mt-4 h-44 w-full animate-skeleton rounded-md bg-fill-weak" />
            </Card>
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
            sub={`/ ${fmtCpu(svc.resources.cpu_milli * Math.max(1, items.length))}`}
            rows={rows.cpu}
            lang={lang}
            kind="cpu"
            label={t.metrics.cpu}
            legend={items.length > 1}
          />
          <MetricCard
            icon={<MemoryStick />}
            title={t.metrics.memory}
            headline={fmtMem(latest.mem)}
            sub={`/ ${fmtMem(svc.resources.memory_mb * Math.max(1, items.length))}`}
            rows={rows.mem}
            lang={lang}
            kind="mem"
            label={t.metrics.memory}
            legend={items.length > 1}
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
        </div>
      )}
    </div>
  )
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

const FORMATS = {
  cpu: (v: number) => fmtCpu(v),
  mem: (v: number) => fmtMem(Math.round(v)),
  net: (v: number) => `${fmtBytes(v)}/s`,
}

function timeFmt(lang: Lang, spanMs: number) {
  const day = spanMs > 36 * 3600e3
  const f = new Intl.DateTimeFormat(lang === 'zh' ? 'zh-CN' : 'en-GB', day ? { month: 'numeric', day: 'numeric' } : { hour: '2-digit', minute: '2-digit', hour12: false })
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
  const span = rows.length ? rows[rows.length - 1]!.t - rows[0]!.t : 0
  const definition = React.useMemo(
    () =>
      defineChart({
        marks: [
          lineY(rows, { x: 't', y: 'v', z: 'series', strokeWidth: 2 }),
          crosshair({ x: true, y: false }),
        ],
        scales: {
          x: { scale: scaleLinear, axis: { ticks: { count: 5, format: timeFmt(lang, span), size: 0 } } },
          y: { scale: scaleLinear, nice: true, grid: true, axis: { ticks: { count: 4, format: FORMATS[kind], size: 0 } } },
        },
        color: legend ? { legend: colorLegend({}) } : undefined,
        focus: 'group-x',
        tooltip: timeTooltip(lang, FORMATS[kind]),
      }),
    [rows, lang, span, kind, legend],
  )
  return (
    <Card className={className}>
      <div className="flex flex-col gap-1 px-4 pb-1 pt-3.5">
        <span className="inline-flex items-center gap-1.5 text-sm font-medium text-subtitle [&_svg]:size-3.5 [&_svg]:text-description">
          {icon}
          {title}
        </span>
        <span className="min-w-0">
          <span className="whitespace-pre text-2xl font-medium tabular-nums text-title">{headline}</span>
          {sub && <span className="ml-1.5 font-desc text-xs tabular-nums text-description">{sub}</span>}
        </span>
      </div>
      <div className="chart-host px-2 pb-3 sm:px-3" style={chartVars}>
        <Chart definition={definition} height={200} initialWidth={560} ariaLabel={label} />
      </div>
    </Card>
  )
}

import * as React from 'react'
import { useQuery } from '@tanstack/react-query'
import { areaY, colorLegend, defineChart, stack } from '@tanstack/charts'
import { scaleLinear } from '@tanstack/charts/scales/linear'
import { crosshair } from '@tanstack/charts/crosshair'
import { Chart } from '@tanstack/charts/react'
import { MemoryStick } from 'lucide-react'
import { Skeleton } from '@/components/ui/feedback'
import { q } from '@/lib/queries'
import { timeTooltip } from '@/lib/chart-tooltip'
import type { BerthNode, NodeMemory } from '@/lib/types'
import { cn, fmtMem } from '@/lib/utils'
import { localeFor, useLang, useT, type Lang } from '@/i18n'
import { Segmented } from '@/components/common'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Tooltip } from '@/components/ui/menu'
import { Callout, EmptyState } from '@/components/ui/feedback'

/*
 * Node memory by owner. Up to nine parts fold into four groups so the stack keeps to the app's
 * validated categorical order (--chart-1..4, adjacent pairs checked for CVD in both themes);
 * the table under the chart lists every part the node reports.
 */
const GROUPS = ['workloads', 'builds', 'berth', 'other'] as const
type Group = (typeof GROUPS)[number]
const GROUP_COLOR: Record<Group, string> = {
  workloads: 'var(--chart-1)',
  builds: 'var(--chart-2)',
  berth: 'var(--chart-3)',
  other: 'var(--chart-4)',
}

type Part = 'workloads' | 'buildkit' | 'agent' | 'panel' | 'ingress' | 'proxies' | 'registry' | 'headscale' | 'other'
/** `mb` is null for a part the node does not report: it gets no row rather than a misleading 0. */
const PARTS: { part: Part; group: Group; mb: (m: NodeMemory) => number | null }[] = [
  { part: 'workloads', group: 'workloads', mb: (m) => m.workloads_mb },
  { part: 'buildkit', group: 'builds', mb: (m) => m.buildkit_mb },
  { part: 'agent', group: 'berth', mb: (m) => m.agent_mb },
  { part: 'panel', group: 'berth', mb: (m) => m.panel_mb },
  { part: 'ingress', group: 'berth', mb: (m) => m.ingress_mb },
  { part: 'proxies', group: 'berth', mb: (m) => m.proxies_mb },
  { part: 'registry', group: 'berth', mb: (m) => m.registry_mb },
  { part: 'headscale', group: 'berth', mb: (m) => m.headscale_mb ?? null },
  { part: 'other', group: 'other', mb: (m) => m.other_mb },
]

function groups(m: NodeMemory): Record<Group, number> {
  const g: Record<Group, number> = { workloads: 0, builds: 0, berth: 0, other: 0 }
  for (const p of PARTS) g[p.group] += p.mb(m) ?? 0
  return g
}

/** The node's current memory as one bar: a segment per group on a track of total memory. */
export function NodeMemoryBar({ node, onOpen }: { node: BerthNode; onOpen: () => void }) {
  const t = useT()
  const m = node.memory
  if (!m) return null
  const total = m.total_mb || node.memory_mb || m.used_mb
  const g = groups(m)
  return (
    <Tooltip
      content={
        <span className="flex flex-col gap-0.5 tabular-nums">
          {m.detailed ? (
            GROUPS.map((k) => (
              <span key={k} className="flex items-center gap-2">
                <Swatch group={k} />
                <span className="flex-1">{t.nodeMemory.groups[k]}</span>
                <span>{fmtMem(g[k])}</span>
              </span>
            ))
          ) : (
            <span>{t.nodeMemory.outdated}</span>
          )}
          <span className="mt-0.5 flex gap-2 border-t border-border-light pt-1">
            <span className="flex-1">{t.nodeMemory.used}</span>
            <span>
              {fmtMem(m.used_mb)} {t.nodeMemory.of(fmtMem(total))}
            </span>
          </span>
        </span>
      }
    >
      <button
        type="button"
        onClick={onOpen}
        aria-label={t.nodeMemory.open(node.name)}
        className="group mt-1.5 flex w-full max-w-36 flex-col gap-1 rounded-sm text-left outline-none focus-visible:ring-2 focus-visible:ring-focus"
        data-testid="node-memory-bar"
      >
        <span className="flex h-1.5 w-full gap-px overflow-hidden rounded-full bg-fill">
          {m.detailed ? (
            GROUPS.map((k) =>
              g[k] > 0 ? <span key={k} className="h-full" style={{ width: `${(g[k] / total) * 100}%`, background: GROUP_COLOR[k] }} /> : null,
            )
          ) : (
            <span className="h-full bg-description" style={{ width: `${(m.used_mb / total) * 100}%` }} />
          )}
        </span>
        <span className="font-desc text-[11px] tabular-nums text-description group-hover:text-subtitle">
          {t.nodeMemory.used} {fmtMem(m.used_mb)} {t.nodeMemory.of(fmtMem(total))}
        </span>
      </button>
    </Tooltip>
  )
}

function Swatch({ group }: { group: Group }) {
  return <span aria-hidden className="size-2 shrink-0 rounded-[2px]" style={{ background: GROUP_COLOR[group] }} />
}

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

/** Memory history of one node: a stacked area per group and a table of every part. */
export function NodeMemoryDialog({ node, onClose }: { node: BerthNode | null; onClose: () => void }) {
  const t = useT()
  return (
    <Dialog open={!!node} onOpenChange={(o) => !o && onClose()}>
      <DialogContent title={node ? t.nodeMemory.title(node.name) : ''} description={t.nodeMemory.body} className="sm:max-w-3xl">
        {node && <NodeMemoryView node={node} />}
      </DialogContent>
    </Dialog>
  )
}

function NodeMemoryView({ node }: { node: BerthNode }) {
  const t = useT()
  const lang = useLang()
  const [range, setRange] = React.useState<Range>('1h')
  // Ceil to the minute so 7d / 90d requests stay inside their expected hot tier boundaries.
  const since = React.useMemo(() => new Date(Math.ceil((Date.now() - RANGES[range]) / 60e3) * 60e3).toISOString(), [range])
  const res = useQuery(q.nodeMetrics(node.id, since))
  const points = res.data?.points ?? []
  const latest = points[points.length - 1] ?? node.memory ?? undefined
  const total = latest?.total_mb || node.memory_mb

  return (
    <div className="flex flex-col gap-4" data-testid="node-memory">
      <div className="flex flex-wrap items-end justify-between gap-3">
        <div className="flex flex-col gap-0.5">
          <span className="inline-flex items-center gap-1.5 text-sm font-medium text-subtitle [&_svg]:size-3.5 [&_svg]:text-description">
            <MemoryStick />
            {t.nodeMemory.used}
          </span>
          <span>
            <span className="text-2xl font-medium tabular-nums text-title">{latest ? fmtMem(latest.used_mb) : '—'}</span>
            {total > 0 && <span className="ml-1.5 font-desc text-xs tabular-nums text-description">{t.nodeMemory.of(fmtMem(total))}</span>}
          </span>
        </div>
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
      </div>
      {latest && !latest.detailed && <Callout tone="warn">{t.nodeMemory.outdated}</Callout>}
      {res.isPending ? (
        <Skeleton className="h-52 w-full rounded-md" />
      ) : points.length < 2 ? (
        <EmptyState icon={MemoryStick} title={t.nodeMemory.noData} body={t.nodeMemory.noDataBody} />
      ) : (
        <MemoryChart points={points} total={total} lang={lang} label={t.nodeMemory.title(node.name)} />
      )}
      {latest?.detailed && <PartsTable m={latest} />}
    </div>
  )
}

interface Row {
  t: number
  series: string
  v: number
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

// The chart tooltip in the app's popover style (as on the service metrics tab).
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

// Whole-GB ticks (fmtMem counts 1 GB as 1024 MB): about four steps from 0 to the node's memory.
function memTicks(total: number): { values: number[] } | { count: number } {
  if (total < 2048) return { count: 4 }
  const gb = total / 1024
  const step = [1, 2, 4, 8, 16, 32, 64, 128, 256].find((s) => gb / s <= 4) ?? 512
  const values: number[] = []
  for (let v = 0; v <= gb + 1e-9; v += step) values.push(v * 1024)
  return { values }
}

function MemoryChart({ points, total, lang, label }: { points: NodeMemory[]; total: number; lang: Lang; label: string }) {
  const t = useT()
  // Points from an older agent carry no breakdown: alone they chart as one "used" area; next to
  // detailed points (the agent was updated in this range) they are left out of the stack.
  const detailed = points.some((p) => p.detailed)
  const names = React.useMemo(() => (detailed ? GROUPS.map((g) => t.nodeMemory.groups[g]!) : [t.nodeMemory.used]), [detailed, t])
  const rows = React.useMemo(() => {
    const out: Row[] = []
    for (const p of points) {
      const at = Date.parse(p.at)
      if (!detailed) {
        out.push({ t: at, series: names[0]!, v: p.used_mb })
      } else if (p.detailed) {
        const g = groups(p)
        GROUPS.forEach((k, i) => out.push({ t: at, series: names[i]!, v: g[k] }))
      }
    }
    return out
  }, [points, names, detailed])
  const span = rows.length ? rows[rows.length - 1]!.t - rows[0]!.t : 0
  const definition = React.useMemo(
    () =>
      defineChart({
        marks: [
          areaY(rows, { x: 't', y: 'v', color: 'series', layout: stack({ order: names }), fillOpacity: 0.85 }),
          crosshair({ x: true, y: false }),
        ],
        scales: {
          x: { scale: scaleLinear, axis: { ticks: { count: 5, format: timeFmt(lang, span), size: 0 } } },
          y: {
            // Up to the node's memory, so headroom shows; nice ticks when the total is unknown.
            scale: total > 0 ? scaleLinear().domain([0, total]) : scaleLinear,
            nice: total <= 0,
            grid: true,
            axis: { ticks: { ...memTicks(total), format: (v: number) => fmtMem(Math.round(v)), size: 0 } },
          },
        },
        color: detailed
          ? { domain: names, range: GROUPS.map((g) => GROUP_COLOR[g]), legend: colorLegend({}) }
          : { domain: names, range: ['var(--chart-1)'] },
        focus: 'group-x',
        tooltip: timeTooltip(lang, (v: number) => fmtMem(Math.round(v)), undefined, span),
      }),
    [rows, names, detailed, lang, span, total],
  )
  return (
    <div className="chart-host -mx-1" style={chartVars}>
      <Chart definition={definition} height={220} initialWidth={680} ariaLabel={label} />
    </div>
  )
}

export function PartsTable({ m }: { m: NodeMemory }) {
  const t = useT()
  const parts = PARTS.flatMap(({ part, group, mb }) => {
    const v = mb(m)
    return v === null ? [] : [{ part, group, v }]
  })
  return (
    <table className="w-full text-sm" data-testid="node-memory-parts">
      <thead>
        <tr className="border-b border-border-light font-desc text-xs text-description">
          <th className="py-1.5 text-left font-normal">{t.nodeMemory.component}</th>
          <th className="py-1.5 text-right font-normal">{t.nodeMemory.current}</th>
          <th className="w-20 py-1.5 text-right font-normal">{t.nodeMemory.share}</th>
        </tr>
      </thead>
      <tbody className="tabular-nums">
        {parts.map(({ part, group, v }, i) => {
          const first = parts[i - 1]?.group !== group
          return (
            <tr key={part} className={cn(first && i > 0 && 'border-t border-border-light')}>
              <td className="py-1.5">
                <span className="flex items-center gap-2">
                  <Swatch group={group} />
                  <span className="text-title" title={part === 'other' ? t.nodeMemory.otherHint : undefined}>
                    {t.nodeMemory.parts[part]}
                  </span>
                  {first && group === 'berth' && <span className="font-desc text-xs text-description">{t.nodeMemory.groups.berth}</span>}
                </span>
              </td>
              <td className="py-1.5 text-right text-subtitle">{fmtMem(v)}</td>
              <td className="py-1.5 text-right font-desc text-xs text-description">{m.used_mb > 0 ? `${Math.round((v / m.used_mb) * 100)}%` : '—'}</td>
            </tr>
          )
        })}
      </tbody>
    </table>
  )
}

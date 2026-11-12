import * as React from 'react'
import { useQuery } from '@tanstack/react-query'
import { Cpu, Globe, HardDrive, MemoryStick, Server } from 'lucide-react'
import { useNodeChartText } from '@/i18n/node-charts'
import { q } from '@/lib/queries'
import {
  HEALTH_ORDER,
  appendSamples,
  cpuReading,
  diskReading,
  healthCounts,
  level,
  memoryReading,
  nodeHealth,
  pct,
  sumReadings,
  type Level,
  type NodeHealth,
  type Reading,
  type UsageSample,
} from '@/lib/node-usage'
import type { BerthNode } from '@/lib/types'
import { cn, fmtMem } from '@/lib/utils'
import { Tooltip } from '@/components/ui/menu'

/*
 * Charts of the nodes page, drawn as plain SVG: a status donut, threshold-coloured meters and
 * sparklines. Every chart carries its numbers as visible text too, so nothing is colour-only.
 */

const HEALTH_COLOR: Record<NodeHealth, string> = {
  healthy: 'var(--success)',
  attention: 'var(--warning)',
  joining: 'var(--chart-1)',
  offline: 'var(--danger)',
}

const LEVEL_COLOR: Record<Level, string> = {
  ok: 'var(--success)',
  warn: 'var(--warning)',
  critical: 'var(--danger)',
}

const LEVEL_TEXT: Record<Level, string> = {
  ok: 'text-title',
  warn: 'text-warning-fg',
  critical: 'text-danger-fg',
}

type Kind = 'cpu' | 'memory' | 'disk'

// Online as the donut buckets count it: a node taken offline is in the Offline bucket.
const onlineCount = (c: Record<NodeHealth, number>) => c.healthy + c.attention

/** Status donut: one arc per health bucket, the online share in the middle. */
export function StatusDonut({ nodes, size = 112 }: { nodes: BerthNode[]; size?: number }) {
  const t = useNodeChartText()
  const counts = healthCounts(nodes)
  const total = nodes.length
  const r = 40, stroke = 12, c = 2 * Math.PI * r
  const present = HEALTH_ORDER.filter((h) => counts[h] > 0)
  const gap = present.length > 1 ? 2 : 0
  let offset = 0
  const arcs = present.map((h) => {
    const len = (counts[h] / total) * c
    // A short arc keeps a visible sliver rather than vanishing into the gap.
    const arc = { h, dash: Math.max(1.5, len - gap), offset }
    offset += len
    return arc
  })
  const label = t.statusChart(HEALTH_ORDER.map((h) => `${t.health[h]} ${counts[h]}`).join(', '))
  const online = onlineCount(counts)
  return (
    <svg viewBox="0 0 100 100" width={size} height={size} role="img" aria-label={label} className="shrink-0" data-testid="node-status-donut">
      <circle cx="50" cy="50" r={r} fill="none" stroke="var(--fill)" strokeWidth={stroke} />
      <g transform="rotate(-90 50 50)">
        {arcs.map((a) => (
          <circle
            key={a.h}
            cx="50"
            cy="50"
            r={r}
            fill="none"
            stroke={HEALTH_COLOR[a.h]}
            strokeWidth={stroke}
            strokeDasharray={`${a.dash} ${c - a.dash}`}
            strokeDashoffset={-a.offset}
            data-health={a.h}
          />
        ))}
      </g>
      <text x="50" y="49" textAnchor="middle" className="fill-title tabular-nums" style={{ fontSize: 22, fontWeight: 500 }}>
        {online}
      </text>
      <text x="50" y="64" textAnchor="middle" className="fill-description tabular-nums" style={{ fontSize: 10 }}>
        / {total}
      </text>
    </svg>
  )
}

/** The top of the page: the status donut with its legend and the cluster's summed usage. */
export function NodeOverview({ nodes }: { nodes: BerthNode[] }) {
  const t = useNodeChartText()
  const counts = healthCounts(nodes)
  const online = onlineCount(counts)
  const ingress = nodes.filter((n) => n.ingress).length
  const cpu = sumReadings(nodes.map(cpuReading))
  const mem = sumReadings(nodes.map(memoryReading))
  const disk = sumReadings(nodes.map(diskReading))
  return (
    <div className="grid gap-3 lg:grid-cols-[minmax(0,5fr)_minmax(0,7fr)]" data-testid="node-summary">
      <section className="flex flex-col gap-3 rounded-lg border border-border-light bg-surface-medium p-4" aria-labelledby="node-status-title">
        <div className="flex items-center justify-between gap-2">
          <h3 id="node-status-title" className="text-md font-medium text-title">{t.statusTitle}</h3>
          <span className="font-desc text-sm tabular-nums text-description">{t.online(online, nodes.length)}</span>
        </div>
        <div className="flex flex-wrap items-center gap-x-6 gap-y-3">
          <StatusDonut nodes={nodes} />
          <ul className="flex min-w-40 flex-1 flex-col gap-1.5" data-testid="node-status-legend">
            {HEALTH_ORDER.map((h) => (
              <li key={h} className="flex items-center gap-2 text-sm">
                <span aria-hidden className="size-2.5 shrink-0 rounded-full" style={{ background: HEALTH_COLOR[h], opacity: counts[h] ? 1 : 0.35 }} />
                <Tooltip content={t.healthHint[h]}>
                  <span tabIndex={0} className={cn('flex-1 rounded-sm outline-none focus-visible:ring-2 focus-visible:ring-focus', counts[h] ? 'text-subtitle' : 'text-description')}>
                    {t.health[h]}
                  </span>
                </Tooltip>
                <span className="tabular-nums font-medium text-title" data-testid={`node-health-${h}`}>{counts[h]}</span>
              </li>
            ))}
          </ul>
        </div>
        <dl className="grid grid-cols-2 gap-2 border-t border-border-light pt-3 text-sm">
          <div className="flex items-center gap-1.5 text-subtitle [&_svg]:size-3.5 [&_svg]:text-description">
            <Server aria-hidden />
            <dt>{t.total}</dt>
            <dd className="ml-auto tabular-nums font-medium text-title">{nodes.length}</dd>
          </div>
          <div className="flex items-center gap-1.5 text-subtitle [&_svg]:size-3.5 [&_svg]:text-description">
            <Globe aria-hidden />
            <dt>{t.ingress}</dt>
            <dd className="ml-auto tabular-nums font-medium text-title">{ingress}</dd>
          </div>
        </dl>
      </section>
      <section className="flex flex-col gap-3 rounded-lg border border-border-light bg-surface-medium p-4" aria-labelledby="node-fleet-title" data-testid="node-fleet-usage">
        <div>
          <h3 id="node-fleet-title" className="text-md font-medium text-title">{t.fleetTitle}</h3>
          <p className="mt-0.5 font-desc text-xs text-description">{t.fleetHint}</p>
        </div>
        <div className="flex flex-col gap-4">
          <Meter kind="cpu" reading={cpu} size="lg" />
          <Meter kind="memory" reading={mem} size="lg" />
          <Meter kind="disk" reading={disk} size="lg" />
        </div>
      </section>
    </div>
  )
}

const KIND_ICON: Record<Kind, React.ReactNode> = { cpu: <Cpu aria-hidden />, memory: <MemoryStick aria-hidden />, disk: <HardDrive aria-hidden /> }

function useDetail() {
  const t = useNodeChartText()
  return (kind: Kind, r: Reading) => (kind === 'cpu' ? t.of(t.cpus(r.used), t.cpus(r.total)) : t.of(fmtSize(r.used), fmtSize(r.total)))
}

// fmtMem with a TB step: data disks run to terabytes.
function fmtSize(mb: number): string {
  return mb >= 1024 * 1024 ? `${(mb / 1024 / 1024).toFixed(1)} TB` : fmtMem(Math.round(mb))
}

/** A labelled bar with the percentage and absolute values as text; colour follows the thresholds. */
export function Meter({ kind, reading, size = 'sm', empty }: { kind: Kind; reading: Reading | null; size?: 'sm' | 'lg'; empty?: string }) {
  const t = useNodeChartText()
  const detail = useDetail()
  const label = t[kind]
  const p = reading ? pct(reading) : 0
  const rounded = Math.round(p)
  const lv = level(rounded) // the colour agrees with the number shown
  return (
    <div className="flex min-w-0 flex-col gap-1" data-testid={`meter-${kind}`} data-level={reading ? lv : 'unknown'}>
      <div className="flex min-w-0 items-baseline gap-1.5">
        <span className="inline-flex shrink-0 items-center gap-1 text-xs text-subtitle [&_svg]:size-3.5 [&_svg]:text-description">
          {KIND_ICON[kind]}
          {label}
        </span>
        {reading ? (
          <>
            <span className={cn('ml-auto font-medium tabular-nums', size === 'lg' ? 'text-base' : 'text-sm', LEVEL_TEXT[lv])}>{rounded}%</span>
            {size === 'lg' && <span className="truncate font-desc text-xs tabular-nums text-description">{detail(kind, reading)}</span>}
          </>
        ) : (
          <span className="ml-auto truncate font-desc text-xs text-description">{empty ?? t.noData}</span>
        )}
      </div>
      <div
        // A meter needs a value; without one the track is decoration and the text above says why.
        {...(reading
          ? { role: 'meter', 'aria-label': label, 'aria-valuemin': 0, 'aria-valuemax': 100, 'aria-valuenow': rounded, 'aria-valuetext': t.meter(label, rounded, t.level[lv], detail(kind, reading)) }
          : { 'aria-hidden': true })}
        className={cn('relative w-full overflow-hidden rounded-full bg-fill', size === 'lg' ? 'h-2.5' : 'h-1.5')}
      >
        {reading && <span className="absolute inset-y-0 left-0 rounded-full transition-[width] duration-500" style={{ width: `${p}%`, background: LEVEL_COLOR[lv] }} />}
        {/* threshold marks at 70 % and 90 % */}
        <span aria-hidden className="absolute inset-y-0 left-[70%] w-px bg-surface-medium opacity-80" />
        <span aria-hidden className="absolute inset-y-0 left-[90%] w-px bg-surface-medium opacity-80" />
      </div>
      {size === 'sm' && reading && <span className="truncate font-desc text-[11px] tabular-nums text-description">{detail(kind, reading)}</span>}
    </div>
  )
}

/** A 0–100 % area sparkline. Null samples (no reading) break the line. */
export function Sparkline({ values, label, color = 'var(--chart-1)' }: { values: (number | null)[]; label: string; color?: string }) {
  const t = useNodeChartText()
  const known = values.filter((v): v is number => v != null)
  const w = 120, h = 28
  if (known.length < 2) return null
  const x = (i: number) => (values.length === 1 ? w : (i / (values.length - 1)) * w)
  const y = (v: number) => h - 1 - (v / 100) * (h - 2)
  // Contiguous runs of known values become one path each.
  const runs: [number, number][][] = []
  let cur: [number, number][] = []
  values.forEach((v, i) => {
    if (v == null) {
      if (cur.length) runs.push(cur)
      cur = []
    } else cur.push([x(i), y(v)])
  })
  if (cur.length) runs.push(cur)
  const aria = t.trend(label, Math.round(Math.min(...known)), Math.round(Math.max(...known)), Math.round(known[known.length - 1]!))
  return (
    <svg viewBox={`0 0 ${w} ${h}`} preserveAspectRatio="none" className="h-7 w-full overflow-visible" role="img" aria-label={aria} data-testid="sparkline">
      <line x1="0" x2={w} y1={y(70)} y2={y(70)} stroke="var(--chart-grid)" strokeDasharray="2 2" vectorEffect="non-scaling-stroke" />
      {runs.map((run, i) => {
        const line = run.map(([px, py], j) => `${j ? 'L' : 'M'}${px.toFixed(2)},${py.toFixed(2)}`).join('')
        const area = `${line}L${run[run.length - 1]![0].toFixed(2)},${h}L${run[0]![0].toFixed(2)},${h}Z`
        return (
          <g key={i}>
            <path d={area} fill={color} opacity={0.14} />
            <path d={line} fill="none" stroke={color} strokeWidth={1.5} strokeLinejoin="round" strokeLinecap="round" vectorEffect="non-scaling-stroke" />
          </g>
        )
      })}
    </svg>
  )
}

/** Keeps a rolling history of each node's CPU and disk from the polled list (they are not stored). */
export function useUsageHistory(nodes: BerthNode[]): Record<string, UsageSample[]> {
  const [history, setHistory] = React.useState<Record<string, UsageSample[]>>({})
  React.useEffect(() => setHistory((h) => appendSamples(h, nodes)), [nodes])
  return history
}

/** One card row per node: CPU, memory and disk meters with their trends. */
export function NodeUsageList({ nodes, onOpenMemory }: { nodes: BerthNode[]; onOpenMemory: (n: BerthNode) => void }) {
  const t = useNodeChartText()
  const history = useUsageHistory(nodes)
  return (
    <section className="flex flex-col gap-3" aria-labelledby="node-usage-title" data-testid="node-usage">
      <div>
        <h3 id="node-usage-title" className="text-md font-medium text-title">{t.usageTitle}</h3>
        <p className="mt-0.5 font-desc text-xs text-description">{t.usageHint}</p>
      </div>
      <ul className="grid gap-2 md:grid-cols-2">
        {nodes.map((n) => (
          <NodeUsageRow key={n.id} node={n} samples={history[n.id] ?? []} onOpenMemory={() => onOpenMemory(n)} />
        ))}
      </ul>
    </section>
  )
}

function NodeUsageRow({ node: n, samples, onOpenMemory }: { node: BerthNode; samples: UsageSample[]; onOpenMemory: () => void }) {
  const t = useNodeChartText()
  const h = nodeHealth(n)
  const live = h === 'healthy' || h === 'attention'
  const disk = diskReading(n)
  return (
    <li className="flex min-w-0 flex-col gap-3 rounded-lg border border-border-light bg-surface-medium p-3" data-testid={`node-usage-${n.id}`}>
      <div className="flex min-w-0 items-center gap-2">
        <span aria-hidden className="size-2 shrink-0 rounded-full" style={{ background: HEALTH_COLOR[h] }} />
        <span className="truncate font-mono text-sm font-medium text-title">{n.name}</span>
        <span className="ml-auto shrink-0 font-desc text-xs text-description">{t.health[h]}</span>
      </div>
      {!live ? (
        <p className="font-desc text-xs text-description">{t.noLive}</p>
      ) : (
        <div className="grid gap-3 sm:grid-cols-3">
          <div className="flex min-w-0 flex-col gap-1">
            <Meter kind="cpu" reading={cpuReading(n)} />
            <TrendOrHint values={samples.map((s) => s.cpu)} label={t.cpu} />
          </div>
          <div className="flex min-w-0 flex-col gap-1">
            <Meter kind="memory" reading={memoryReading(n)} />
            <MemoryTrend node={n} />
            {n.memory && (
              <button
                type="button"
                onClick={onOpenMemory}
                aria-label={t.openMemory(n.name)}
                className="self-start rounded-sm font-desc text-[11px] text-description underline-offset-2 outline-none hover:text-subtitle hover:underline focus-visible:ring-2 focus-visible:ring-focus"
                data-testid="node-usage-memory-open"
              >
                {t.breakdown}
              </button>
            )}
          </div>
          <div className="flex min-w-0 flex-col gap-1">
            <Meter kind="disk" reading={disk} empty={n.usage && n.usage.disk_total_mb <= 0 ? t.noDisk : undefined} />
            {disk && <TrendOrHint values={samples.map((s) => s.disk)} label={t.disk} />}
          </div>
        </div>
      )}
    </li>
  )
}

function TrendOrHint({ values, label }: { values: (number | null)[]; label: string }) {
  const t = useNodeChartText()
  if (values.filter((v) => v != null).length < 2) return <span className="flex h-7 items-end font-desc text-[11px] text-description">{t.collecting}</span>
  return <Sparkline values={values} label={label} />
}

/** The last hour of memory from the stored node metrics (one point a minute). */
function MemoryTrend({ node }: { node: BerthNode }) {
  const t = useNodeChartText()
  const res = useQuery({ ...q.nodeMetricsLastHour(node.id), enabled: !!node.memory })
  const values = React.useMemo(
    () =>
      (res.data?.points ?? []).map((p) => {
        const total = p.total_mb || node.memory_mb
        return total > 0 ? pct({ used: p.used_mb, total }) : null
      }),
    [res.data, node.memory_mb],
  )
  if (values.filter((v) => v != null).length < 2) return <span className="flex h-7 items-end font-desc text-[11px] text-description">{node.memory ? t.collecting : ''}</span>
  return <Sparkline values={values} label={t.memory} />
}

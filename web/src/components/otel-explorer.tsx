import * as React from 'react'
import { useQuery } from '@tanstack/react-query'
import { Activity, AlertTriangle, Clock, Filter, RotateCcw, Search } from 'lucide-react'
import { fmtDateTime, localeFor, relTime, useLang, useT, type Lang } from '@/i18n'
import { useOTelText } from '@/i18n/otel'
import {
  OTEL_RANGES,
  OTEL_SDK_SNIPPETS,
  fmtDurationMs,
  fmtErrorRate,
  otelAPI,
  otelRangeWindow,
  traceErrorCount,
  traceOperation,
  type OTelDataStatus,
  type OTelOperationStats,
  type OTelRange,
  type OTelRedBucket,
  type OTelSnippetId,
  type OTelTraceSummary,
} from '@/lib/otel'
import { qk } from '@/lib/queries'
import { cn } from '@/lib/utils'
import { CodeBlock } from './code-block'
import { Dot, ErrorState, Mono, Segmented } from './common'
import { OTelWaterfallDrawer } from './otel-waterfall'
import { SEC_BODY, SEC_HEAD } from './project-settings'
import { toastError } from './toast-error'
import { Badge, Chip } from './ui/badge'
import { Button } from './ui/button'
import { Card, CardBody, CardHeader } from './ui/card'
import { DataTable, columnHelper } from './ui/data-table'
import { EmptyState, Skeleton } from './ui/feedback'
import { IconInput, Input, NativeSelect } from './ui/input'

export function OTelDataStatusBadge({ status }: { status: OTelDataStatus }) {
  const t = useOTelText()
  const label = t.dataStatus[status] ?? status
  const tone =
    status === 'receiving'
      ? 'ok'
      : status === 'rate_limited'
        ? 'warn'
        : status === 'plugin_offline'
          ? 'danger'
          : status === 'idle'
            ? 'neutral'
            : 'outline'
  return (
    <Badge tone={tone} data-testid={`otel-status-${status}`}>
      {status === 'receiving' && <Dot tone="ok" pulse />}
      {status === 'rate_limited' && <Dot tone="warn" />}
      {status === 'plugin_offline' && <Dot tone="danger" />}
      {label}
    </Badge>
  )
}

// ---------- SVG RED Charts ----------

function formatOtelBucketLabel(iso: string, spanMs: number, resolutionSeconds: number | undefined, lang: Lang): string {
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return ''
  const locale = localeFor(lang)
  const isDaily = (resolutionSeconds ?? 0) >= 86400
  if (spanMs > 200 * 86_400_000) {
    return d.toLocaleDateString(locale, { year: '2-digit', month: '2-digit', day: '2-digit', ...(isDaily ? { timeZone: 'UTC' } : {}) })
  }
  if (isDaily || spanMs > 48 * 3_600_000) {
    return d.toLocaleDateString(locale, { month: '2-digit', day: '2-digit', ...(isDaily ? { timeZone: 'UTC' } : {}) })
  }
  return d.toLocaleTimeString(locale, { hour: '2-digit', minute: '2-digit' })
}

type RedVolumeBin = OTelRedBucket & { endBucket?: string }

function RedVolumeChart({ series, resolutionSeconds, lang }: { series: OTelRedBucket[]; resolutionSeconds?: number; lang: Lang }) {
  const buckets = React.useMemo<RedVolumeBin[]>(() => {
    if (series.length <= 150) return series
    const stepN = Math.ceil(series.length / 120)
    const out: RedVolumeBin[] = []
    for (let i = 0; i < series.length; i += stepN) {
      const slice = series.slice(i, i + stepN)
      let requests = 0
      let errors = 0
      for (const s of slice) {
        requests += s.requests
        errors += s.errors
      }
      out.push({
        ...slice[0]!,
        endBucket: slice.length > 1 ? slice[slice.length - 1]!.bucket : undefined,
        requests,
        errors,
        error_rate: requests > 0 ? errors / requests : 0,
      })
    }
    return out
  }, [series])

  const maxReq = Math.max(1, ...buckets.map((s) => s.requests))
  const spanMs = series.length >= 2 ? Math.abs(Date.parse(series[series.length - 1]!.bucket) - Date.parse(series[0]!.bucket)) : 0
  const binLabel = (b: RedVolumeBin) => {
    const start = formatOtelBucketLabel(b.bucket, spanMs, resolutionSeconds, lang)
    if (!b.endBucket) return start
    const end = formatOtelBucketLabel(b.endBucket, spanMs, resolutionSeconds, lang)
    return start === end ? start : `${start} – ${end}`
  }
  const w = 520
  const h = 136
  const padL = 8
  const padR = 8
  const padT = 10
  const padB = 20
  const plotW = w - padL - padR
  const plotH = h - padT - padB
  const step = plotW / Math.max(1, buckets.length)
  const barW = Math.max(1.5, Math.min(18, step * 0.68))

  return (
    <svg viewBox={`0 0 ${w} ${h}`} className="h-36 w-full select-none" role="img" aria-label="Requests and errors">
      {[0, 0.5, 1].map((f) => {
        const y = padT + plotH * (1 - f)
        return <line key={f} x1={padL} x2={w - padR} y1={y} y2={y} stroke="var(--border-light)" strokeWidth="1" />
      })}
      <g>
        {buckets.map((b, i) => {
          const x = padL + i * step + (step - barW) / 2
          const reqH = (b.requests / maxReq) * plotH
          const yReq = padT + plotH - reqH
          const timeStr = binLabel(b)
          return (
            <rect key={b.bucket} x={x} y={yReq} width={barW} height={Math.max(1, reqH)} rx={2} fill="var(--info)" fillOpacity={0.78}>
              <title>{`${timeStr}\nRequests: ${b.requests.toLocaleString()}\nErrors: ${b.errors.toLocaleString()} (${fmtErrorRate(b.error_rate)})`}</title>
            </rect>
          )
        })}
      </g>
      <g>
        {buckets.map((b, i) => {
          if (b.errors <= 0) return null
          const x = padL + i * step + (step - barW) / 2
          const errH = (b.errors / maxReq) * plotH
          const yErr = padT + plotH - errH
          const timeStr = binLabel(b)
          return (
            <rect key={`${b.bucket}-err`} x={x} y={yErr} width={barW} height={Math.max(2, errH)} rx={1.5} fill="var(--danger)">
              <title>{`${timeStr}\nErrors: ${b.errors.toLocaleString()}`}</title>
            </rect>
          )
        })}
      </g>
      {series.length > 0 && (
        <>
          <text x={padL} y={h - 4} fontSize="10" fill="var(--text-helper)" className="font-mono">
            {formatOtelBucketLabel(series[0]!.bucket, spanMs, resolutionSeconds, lang)}
          </text>
          <text x={w - padR} y={h - 4} textAnchor="end" fontSize="10" fill="var(--text-helper)" className="font-mono">
            {formatOtelBucketLabel(series[series.length - 1]!.bucket, spanMs, resolutionSeconds, lang)}
          </text>
        </>
      )}
    </svg>
  )
}

function LatencyChart({ series, resolutionSeconds, lang }: { series: OTelRedBucket[]; resolutionSeconds?: number; lang: Lang }) {
  const maxMs = Math.max(1, ...series.map((s) => Math.max(s.p99_ms, s.p95_ms, s.p50_ms)))
  const spanMs = series.length >= 2 ? Math.abs(Date.parse(series[series.length - 1]!.bucket) - Date.parse(series[0]!.bucket)) : 0
  const w = 520
  const h = 136
  const padL = 8
  const padR = 8
  const padT = 10
  const padB = 20
  const plotW = w - padL - padR
  const plotH = h - padT - padB
  const xAt = (i: number) => (series.length <= 1 ? padL + plotW / 2 : padL + (i / (series.length - 1)) * plotW)
  const yAt = (ms: number) => padT + plotH - (ms / maxMs) * plotH
  const linePath = (pick: (b: OTelRedBucket) => number) =>
    series.map((b, i) => `${i === 0 ? 'M' : 'L'}${xAt(i).toFixed(1)},${yAt(pick(b)).toFixed(1)}`).join(' ')

  return (
    <svg viewBox={`0 0 ${w} ${h}`} className="h-36 w-full select-none" role="img" aria-label="Latency percentiles">
      {[0, 0.5, 1].map((f) => {
        const y = padT + plotH * (1 - f)
        return <line key={f} x1={padL} x2={w - padR} y1={y} y2={y} stroke="var(--border-light)" strokeWidth="1" />
      })}
      {series.length === 1 && (() => {
        const b = series[0]!
        const cx = xAt(0)
        const timeStr = formatOtelBucketLabel(b.bucket, spanMs, resolutionSeconds, lang)
        const tip = `${timeStr}\nP50: ${fmtDurationMs(b.p50_ms)}\nP95: ${fmtDurationMs(b.p95_ms)}\nP99: ${fmtDurationMs(b.p99_ms)}`
        return (
          <>
            <circle cx={cx} cy={yAt(b.p99_ms)} r={3.5} fill="var(--danger)"><title>{tip}</title></circle>
            <circle cx={cx} cy={yAt(b.p95_ms)} r={3.5} fill="var(--warning)"><title>{tip}</title></circle>
            <circle cx={cx} cy={yAt(b.p50_ms)} r={3.5} fill="var(--info)"><title>{tip}</title></circle>
            <text x={padL} y={h - 4} fontSize="10" fill="var(--text-helper)" className="font-mono">0 ms</text>
            <text x={w - padR} y={h - 4} textAnchor="end" fontSize="10" fill="var(--text-helper)" className="font-mono">max {fmtDurationMs(maxMs)}</text>
          </>
        )
      })()}
      {series.length > 1 && (
        <>
          <path d={linePath((b) => b.p99_ms)} fill="none" stroke="var(--danger)" strokeWidth="1.6" strokeDasharray="3 2" />
          <path d={linePath((b) => b.p95_ms)} fill="none" stroke="var(--warning)" strokeWidth="2" />
          <path d={linePath((b) => b.p50_ms)} fill="none" stroke="var(--info)" strokeWidth="2" />
          {series.map((b, i) => {
            const stride = Math.max(1, Math.ceil(series.length / 120))
            if (i % stride !== 0 && i !== series.length - 1) return null
            const timeStr = formatOtelBucketLabel(b.bucket, spanMs, resolutionSeconds, lang)
            return (
              <circle key={b.bucket} cx={xAt(i)} cy={yAt(b.p95_ms)} r={3} fill="var(--warning)" fillOpacity={0.01}>
                <title>{`${timeStr}\nP50: ${fmtDurationMs(b.p50_ms)}\nP95: ${fmtDurationMs(b.p95_ms)}\nP99: ${fmtDurationMs(b.p99_ms)}`}</title>
              </circle>
            )
          })}
          <text x={padL} y={h - 4} fontSize="10" fill="var(--text-helper)" className="font-mono">
            0 ms
          </text>
          <text x={w - padR} y={h - 4} textAnchor="end" fontSize="10" fill="var(--text-helper)" className="font-mono">
            max {fmtDurationMs(maxMs)}
          </text>
        </>
      )}
    </svg>
  )
}

// ---------- RED Dashboard + Top Operations ----------

const opCol = columnHelper<OTelOperationStats>()

export function OTelRedDashboard({
  org,
  serviceId,
  environmentId,
  range,
  onRangeChange,
  selectedOperation,
  onSelectOperation,
}: {
  org: string
  serviceId: string
  environmentId: string
  range: OTelRange
  onRangeChange?: (r: OTelRange) => void
  selectedOperation: string
  onSelectOperation: (op: string) => void
}) {
  const lang = useLang()
  const ot = useOTelText()
  const t = ot.explorer
  const [clock, setClock] = React.useState(Date.now)
  React.useEffect(() => {
    const timer = setInterval(() => setClock(Date.now()), 30_000)
    return () => clearInterval(timer)
  }, [])
  const { from, to } = React.useMemo(() => otelRangeWindow(range, clock), [range, clock])

  const red = useQuery({
    queryKey: qk.otelRed(org, serviceId, environmentId, from, to),
    queryFn: () => otelAPI.serviceRed(org, serviceId, { environment_id: environmentId, from, to }),
  })

  const data = red.data
  const maxShare = Math.max(0.01, ...(data?.operations ?? []).map((o) => o.time_share))
  const opColumns = React.useMemo(
    () => [
      opCol.accessor('operation', {
        id: 'operation',
        header: () => t.opColName,
        cell: (c) => (
          <span className="block truncate font-mono text-sm font-medium text-title" title={c.getValue()}>
            {c.getValue()}
          </span>
        ),
      }),
      opCol.accessor('requests', {
        id: 'requests',
        header: () => t.opColReqs,
        cell: (c) => <span className="font-mono text-sm tabular-nums text-body">{c.getValue().toLocaleString()}</span>,
      }),
      opCol.accessor('error_rate', {
        id: 'error_rate',
        header: () => t.opColErr,
        cell: (c) => {
          const r = c.getValue()
          return (
            <span
              className={cn(
                'font-mono text-sm tabular-nums',
                r >= 0.05 ? 'font-semibold text-danger-fg' : r > 0.01 ? 'text-warning-fg' : 'text-description',
              )}
            >
              {fmtErrorRate(r)}
            </span>
          )
        },
      }),
      opCol.accessor('p50_ms', {
        id: 'p50_ms',
        header: () => t.opColP50,
        cell: (c) => <span className="font-mono text-sm tabular-nums text-body">{fmtDurationMs(c.getValue())}</span>,
      }),
      opCol.accessor('p95_ms', {
        id: 'p95_ms',
        header: () => t.opColP95,
        cell: (c) => <span className="font-mono text-sm tabular-nums text-body">{fmtDurationMs(c.getValue())}</span>,
      }),
      opCol.accessor('p99_ms', {
        id: 'p99_ms',
        header: () => t.opColP99,
        cell: (c) => <span className="font-mono text-sm tabular-nums text-body">{fmtDurationMs(c.getValue())}</span>,
      }),
      opCol.accessor('time_share', {
        id: 'time_share',
        header: () => t.opColShare,
        cell: (c) => {
          const share = c.getValue()
          const pct = Math.min(100, (share / maxShare) * 100)
          return (
            <div className="flex min-w-32 items-center gap-2.5">
              <div className="h-1.5 flex-1 overflow-hidden rounded-full bg-fill">
                <div className="h-full rounded-full bg-primary" style={{ width: `${Math.max(4, pct)}%` }} />
              </div>
              <span className="w-9 text-right font-mono text-xs tabular-nums text-description">
                {Math.round(share * 100)}%
              </span>
            </div>
          )
        },
      }),
    ],
    [t, maxShare],
  )

  return (
    <div className="flex flex-col gap-5" data-testid="otel-red-dashboard">
      {/* Range toolbar */}
      {(selectedOperation || onRangeChange) && (
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div className="flex items-center gap-2">
            {selectedOperation && (
              <Badge tone="accent" className="gap-1.5">
                <span className="max-w-56 truncate font-mono">{selectedOperation}</span>
                <button
                  type="button"
                  aria-label={t.clearOpFilter}
                  className="underline hover:opacity-80"
                  onClick={() => onSelectOperation('')}
                >
                  ×
                </button>
              </Badge>
            )}
          </div>
          {onRangeChange && (
            <div className="-mx-1 overflow-x-auto px-1 scrollbar-none">
              <Segmented<OTelRange>
                size="sm"
                aria-label={t.rangeLabel}
                value={range}
                onChange={onRangeChange}
                overflowAfter="90d"
                options={OTEL_RANGES.map((r) => ({ value: r, label: ot.ranges[r] ?? r }))}
              />
            </div>
          )}
        </div>
      )}

      {red.isError ? (
        <ErrorState error={red.error} onRetry={() => red.refetch()} />
      ) : red.isPending ? (
        <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-5">
          {[0, 1, 2, 3, 4].map((i) => (
            <div key={i} className="rounded-lg border border-border-light bg-surface p-4">
              <Skeleton className="h-3.5 w-20" />
              <Skeleton className="mt-2.5 h-7 w-24" />
            </div>
          ))}
        </div>
      ) : !data || (data.total_requests === 0 && data.series.length === 0) ? (
        <Card>
          <EmptyState icon={Activity} title={t.noRedData} />
        </Card>
      ) : (
        <>
          {/* KPI Summary Cards */}
          <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-5">
            <KpiCard label={t.kpiRequests} value={data.total_requests.toLocaleString()} />
            <KpiCard
              label={t.kpiErrorRate}
              value={fmtErrorRate(data.error_rate)}
              sub={t.kpiErrorsSub(data.total_errors)}
              tone={data.error_rate >= 0.05 ? 'danger' : data.error_rate > 0.01 ? 'warn' : undefined}
            />
            <KpiCard label={t.kpiP50} value={fmtDurationMs(data.p50_ms)} />
            <KpiCard label={t.kpiP95} value={fmtDurationMs(data.p95_ms)} />
            <KpiCard label={t.kpiP99} value={fmtDurationMs(data.p99_ms)} />
          </div>

          {/* RED Charts */}
          <div className="grid gap-3 lg:grid-cols-2">
            <div className="rounded-lg border border-border-light bg-surface p-4">
              <div className="mb-2 flex items-center justify-between gap-2">
                <h3 className="text-sm font-medium text-title">{t.redChartTitle}</h3>
                <div className="flex items-center gap-3 font-desc text-xs text-description">
                  <span className="inline-flex items-center gap-1">
                    <span className="size-2 rounded-xs bg-info" aria-hidden />
                    {t.kpiRequests}
                  </span>
                  <span className="inline-flex items-center gap-1">
                    <span className="size-2 rounded-xs bg-danger" aria-hidden />
                    {t.filterError}
                  </span>
                </div>
              </div>
              <RedVolumeChart series={data.series} resolutionSeconds={data.resolution_seconds} lang={lang} />
            </div>

            <div className="rounded-lg border border-border-light bg-surface p-4">
              <div className="mb-2 flex items-center justify-between gap-2">
                <h3 className="text-sm font-medium text-title">{t.latencyChartTitle}</h3>
                <div className="flex items-center gap-3 font-mono text-[11px] text-description">
                  <span className="inline-flex items-center gap-1">
                    <span className="h-0.5 w-3 bg-info" aria-hidden />
                    P50
                  </span>
                  <span className="inline-flex items-center gap-1">
                    <span className="h-0.5 w-3 bg-warning" aria-hidden />
                    P95
                  </span>
                  <span className="inline-flex items-center gap-1">
                    <span className="h-0.5 w-3 bg-danger" aria-hidden />
                    P99
                  </span>
                </div>
              </div>
              <LatencyChart series={data.series} resolutionSeconds={data.resolution_seconds} lang={lang} />
            </div>
          </div>

          {/* Top Operations Table */}
          {data.operations.length > 0 && (
            <Card>
              <CardHeader
                className={SEC_HEAD}
                title={t.topOpsTitle}
                description={t.topOpsHint}
                actions={
                  selectedOperation ? (
                    <Button size="sm" variant="ghost" onClick={() => onSelectOperation('')}>
                      {t.clearOpFilter}
                    </Button>
                  ) : undefined
                }
              />
              <CardBody className={SEC_BODY}>
                <div data-testid="otel-top-operations">
                  <DataTable
                    columns={opColumns}
                    data={data.operations}
                    getRowId={(op) => op.operation}
                    onRowClick={(op) => onSelectOperation(selectedOperation === op.operation ? '' : op.operation)}
                    rowClassName={(op) =>
                      selectedOperation === op.operation
                        ? '[&>td]:bg-fill [&>td:first-child]:rounded-l-md [&>td:last-child]:rounded-r-md'
                        : undefined
                    }
                    meta={{
                      operation: { className: 'w-full max-w-0' },
                      requests: { className: 'text-right whitespace-nowrap' },
                      error_rate: { className: 'text-right whitespace-nowrap' },
                      p50_ms: { hideOnMobile: true, className: 'text-right whitespace-nowrap' },
                      p95_ms: { className: 'text-right whitespace-nowrap' },
                      p99_ms: { hideOnMobile: true, className: 'text-right whitespace-nowrap' },
                      time_share: { className: 'w-44 whitespace-nowrap' },
                    }}
                  />
                </div>
              </CardBody>
            </Card>
          )}
        </>
      )}
    </div>
  )
}

function KpiCard({
  label,
  value,
  sub,
  tone,
}: {
  label: string
  value: string
  sub?: string
  tone?: 'danger' | 'warn'
}) {
  return (
    <div className="rounded-lg border border-border-light bg-surface p-4">
      <div className="font-desc text-xs text-description">{label}</div>
      <div
        className={cn(
          'mt-1.5 text-2xl font-medium tracking-[-0.02em] tabular-nums',
          tone === 'danger' ? 'text-danger-fg' : tone === 'warn' ? 'text-warning-fg' : 'text-title',
        )}
      >
        {value}
      </div>
      {sub && <div className="mt-0.5 font-desc text-xs tabular-nums text-description">{sub}</div>}
    </div>
  )
}

// ---------- Axiom-style Trace Filter Bar + Trace List + Waterfall Drawer ----------

export function OTelTraceExplorer({
  org,
  scope,
  projectId,
  serviceId,
  environmentId,
  range,
  slowThresholdMs = 500,
  services = [],
  operationFilter,
  onOperationFilterChange,
  hideTitle = false,
}: {
  org: string
  scope: 'service' | 'project'
  projectId?: string
  serviceId?: string
  environmentId?: string
  range: OTelRange
  slowThresholdMs?: number
  services?: { id: string; name: string }[]
  operationFilter?: string
  onOperationFilterChange?: (op: string) => void
  hideTitle?: boolean
}) {
  const T = useT()
  const lang = useLang()
  const t = useOTelText().explorer

  const [nowTick, setNowTick] = React.useState(Date.now)
  React.useEffect(() => {
    const timer = setInterval(() => setNowTick(Date.now()), 30_000)
    return () => clearInterval(timer)
  }, [])

  const [quick, setQuick] = React.useState<'all' | 'error' | 'slow'>('all')
  const [pickedService, setPickedService] = React.useState('')
  const [minMs, setMinMs] = React.useState('')
  const [httpStatus, setHttpStatus] = React.useState('')
  const [localOp, setLocalOp] = React.useState('')
  const [traceSearch, setTraceSearch] = React.useState('')
  const [extraPages, setExtraPages] = React.useState<OTelTraceSummary[]>([])
  const [loadingMore, setLoadingMore] = React.useState(false)
  const [hasMore, setHasMore] = React.useState(true)
  const [openTraceId, setOpenTraceId] = React.useState<string | null>(null)

  const op = operationFilter !== undefined ? operationFilter : localOp
  const setOp = onOperationFilterChange ?? setLocalOp

  const parsedMinMs = minMs.trim() === '' ? NaN : Number(minMs)
  const effectiveMinMs =
    Number.isFinite(parsedMinMs) && parsedMinMs >= 0
      ? parsedMinMs
      : quick === 'slow'
        ? slowThresholdMs
        : undefined
  const effectiveStatus = quick === 'error' ? 'error' : undefined
  const parsedHttpStatus = httpStatus.trim() === '' ? NaN : Number(httpStatus)
  const effectiveHttpStatus =
    Number.isInteger(parsedHttpStatus) && parsedHttpStatus >= 100 && parsedHttpStatus <= 599
      ? parsedHttpStatus
      : undefined
  const { from, to } = React.useMemo(() => otelRangeWindow(range, nowTick), [range, nowTick])

  const queryParams = React.useMemo(
    () => ({
      environment_id: environmentId || undefined,
      ...(scope === 'project' && pickedService ? { service_id: pickedService } : {}),
      status: effectiveStatus,
      operation: op.trim() || undefined,
      http_status: effectiveHttpStatus,
      min_duration_ms: effectiveMinMs,
      trace_id: traceSearch.trim() || undefined,
      from,
      to,
      limit: 50,
    }),
    [environmentId, scope, pickedService, effectiveStatus, op, effectiveHttpStatus, effectiveMinMs, traceSearch, from, to],
  )
  const queryKeyStr = JSON.stringify(queryParams)

  React.useEffect(() => {
    setExtraPages([])
    setHasMore(true)
  }, [queryKeyStr])

  const tracesQuery = useQuery({
    queryKey:
      scope === 'service'
        ? qk.otelServiceTraces(org, serviceId!, queryKeyStr)
        : qk.otelProjectTraces(org, projectId!, queryKeyStr),
    queryFn: () =>
      scope === 'service'
        ? otelAPI.serviceTraces(org, serviceId!, queryParams)
        : otelAPI.projectTraces(org, projectId!, queryParams),
  })

  const firstItems = tracesQuery.data?.items ?? []
  const items = React.useMemo(() => {
    const seen = new Set<string>()
    const merged: OTelTraceSummary[] = []
    for (const tr of [...firstItems, ...extraPages]) {
      if (!seen.has(tr.trace_id)) {
        seen.add(tr.trace_id)
        merged.push(tr)
      }
    }
    return merged
  }, [firstItems, extraPages])

  const maxDuration = Math.max(1, ...items.map((x) => x.duration_ms))

  const loadOlder = async () => {
    const last = items[items.length - 1]
    if (!last?.id || loadingMore) return
    setLoadingMore(true)
    try {
      const next =
        scope === 'service'
          ? await otelAPI.serviceTraces(org, serviceId!, { ...queryParams, before_id: last.id })
          : await otelAPI.projectTraces(org, projectId!, { ...queryParams, before_id: last.id })
      if (next.items.length > 0) setExtraPages((prev) => [...prev, ...next.items])
      setHasMore(next.items.length >= 50)
    } catch (e) {
      toastError(T, e)
    } finally {
      setLoadingMore(false)
    }
  }

  const resetAll = () => {
    setQuick('all')
    setPickedService('')
    setMinMs('')
    setHttpStatus('')
    setOp('')
    setTraceSearch('')
  }

  const hasFilters = quick !== 'all' || !!pickedService || !!minMs || !!httpStatus || !!op || !!traceSearch

  const quickFilter = (
    <Segmented<'all' | 'error' | 'slow'>
      size="sm"
      aria-label={t.tracesTitle}
      value={quick}
      onChange={setQuick}
      options={[
        { value: 'all', label: t.filterAll },
        { value: 'error', label: t.filterError },
        { value: 'slow', label: `${t.filterSlow} ≥${slowThresholdMs}ms` },
      ]}
    />
  )

  return (
    <Card data-testid="otel-trace-explorer">
      {!hideTitle && <CardHeader className={SEC_HEAD} icon={<Filter />} title={t.tracesTitle} actions={quickFilter} />}
      <CardBody className={cn('flex flex-col gap-4', hideTitle ? 'py-0' : SEC_BODY)}>
        {/* Filter bar */}
        <div className="flex flex-wrap items-center gap-2">
          {hideTitle && quickFilter}
          {scope === 'project' && services.length > 0 && (
            <NativeSelect
              inputSize="sm"
              aria-label={t.allServices}
              value={pickedService}
              onChange={(e) => setPickedService(e.target.value)}
              className="w-40"
            >
              <option value="">{t.allServices}</option>
              {services.map((s) => (
                <option key={s.id} value={s.id}>
                  {s.name}
                </option>
              ))}
            </NativeSelect>
          )}
          <IconInput
            inputSize="sm"
            icon={<Search />}
            placeholder={t.operationPlaceholder}
            value={op}
            onChange={(e) => setOp(e.target.value)}
            className="w-48 font-mono"
          />
          <Input
            inputSize="sm"
            type="number"
            inputMode="numeric"
            min={0}
            placeholder={t.minMsPlaceholder}
            value={minMs}
            onChange={(e) => setMinMs(e.target.value)}
            className="w-32 font-mono"
          />
          <Input
            inputSize="sm"
            type="number"
            inputMode="numeric"
            min={100}
            max={599}
            placeholder={t.httpStatusPlaceholder}
            value={httpStatus}
            onChange={(e) => setHttpStatus(e.target.value)}
            className="w-32 font-mono"
          />
          <Input
            inputSize="sm"
            placeholder={t.traceIdPlaceholder}
            value={traceSearch}
            onChange={(e) => setTraceSearch(e.target.value)}
            className="w-52 font-mono"
          />
          {hasFilters && (
            <Button size="sm" variant="ghost" onClick={resetAll}>
              <RotateCcw />
              {t.resetFilters}
            </Button>
          )}
        </div>

        {/* Trace list */}
        {tracesQuery.isError ? (
          <ErrorState error={tracesQuery.error} onRetry={() => tracesQuery.refetch()} />
        ) : tracesQuery.isPending ? (
          <div className="flex flex-col gap-2">
            {[0, 1, 2, 3].map((i) => (
              <Skeleton key={i} className="h-12 w-full rounded-md" />
            ))}
          </div>
        ) : items.length === 0 ? (
          <EmptyState icon={Clock} title={t.noTracesTitle} body={t.noTracesBody} />
        ) : (
          <>
            <ul className="divide-y divide-border-light border-y border-border-light" data-testid="otel-trace-list">
              {items.map((tr) => {
                const errs = traceErrorCount(tr)
                const isErr = tr.status === 'error' || errs > 0
                const barPct = Math.max(3, Math.min(100, (tr.duration_ms / maxDuration) * 100))
                return (
                  <li key={tr.trace_id}>
                    <button
                      type="button"
                      onClick={() => setOpenTraceId(tr.trace_id)}
                      className="flex w-full flex-wrap items-center gap-x-4 gap-y-2 px-1 py-3 text-left transition-colors hover:bg-fill-weak"
                    >
                      <div className="flex min-w-0 flex-1 items-start gap-2.5">
                        <Dot tone={isErr ? 'danger' : 'ok'} className="mt-2" />
                        <div className="min-w-0 flex-1">
                          <div className="flex flex-wrap items-center gap-2">
                            <span className="truncate font-mono text-sm font-medium text-title">
                              {traceOperation(tr)}
                            </span>
                            {scope === 'project' && tr.service_name && <Chip mono>{tr.service_name}</Chip>}
                            {tr.http_status ? (
                              <Badge tone={tr.http_status >= 500 ? 'danger' : tr.http_status >= 400 ? 'warn' : 'neutral'}>
                                {tr.http_status}
                              </Badge>
                            ) : (
                              <Badge tone={isErr ? 'danger' : 'ok'}>{isErr ? 'ERROR' : 'OK'}</Badge>
                            )}
                          </div>
                          <div className="mt-1 flex flex-wrap items-center gap-x-3 gap-y-0.5 font-desc text-xs text-description">
                            <Mono className="text-[11px]">{tr.trace_id.slice(0, 16)}</Mono>
                            {tr.request_id && (
                              <Chip mono title={tr.request_id} data-testid="otel-trace-request-id">
                                req:{tr.request_id}
                              </Chip>
                            )}
                            <span>{t.spansCount(tr.span_count)}</span>
                            {errs > 0 && (
                              <span className="inline-flex items-center gap-1 font-medium text-danger-fg">
                                <AlertTriangle className="size-3" aria-hidden />
                                {t.errorsCount(errs)}
                              </span>
                            )}
                            {tr.error_message && (
                              <span className="max-w-md truncate font-mono text-danger-fg">{tr.error_message}</span>
                            )}
                          </div>
                        </div>
                      </div>

                      {/* Duration bar + timestamp */}
                      <div className="flex shrink-0 items-center gap-4">
                        <div className="flex w-32 flex-col items-end gap-1">
                          <span className="font-mono text-xs font-medium tabular-nums text-title">
                            {fmtDurationMs(tr.duration_ms)}
                          </span>
                          <div className="h-1.5 w-full overflow-hidden rounded-full bg-fill">
                            <div
                              className={cn(
                                'h-full rounded-full',
                                isErr ? 'bg-danger' : tr.duration_ms >= slowThresholdMs ? 'bg-warning' : 'bg-info',
                              )}
                              style={{ width: `${barPct}%` }}
                            />
                          </div>
                        </div>
                        <span
                          className="w-24 text-right font-desc text-xs text-description"
                          title={fmtDateTime(lang, tr.started_at)}
                        >
                          {relTime(lang, tr.started_at)}
                        </span>
                      </div>
                    </button>
                  </li>
                )
              })}
            </ul>
            {hasMore && firstItems.length >= 50 && items[items.length - 1]?.id && (
              <div className="flex justify-center">
                <Button size="sm" variant="outline" loading={loadingMore} onClick={() => void loadOlder()}>
                  {t.loadMore}
                </Button>
              </div>
            )}
          </>
        )}
      </CardBody>

      <OTelWaterfallDrawer
        org={org}
        traceId={openTraceId}
        defaultServiceId={serviceId}
        environmentId={environmentId}
        onClose={() => setOpenTraceId(null)}
      />
    </Card>
  )
}

// ---------- Phase 3 Service Dependency Map ----------

export { OTelServiceMapView } from './otel-service-map'

// ---------- SDK Quickstart Card ----------

export function OTelSdkQuickstart() {
  const t = useOTelText().project
  const [langId, setLangId] = React.useState<OTelSnippetId>('go')
  const active = OTEL_SDK_SNIPPETS.find((s) => s.id === langId) ?? OTEL_SDK_SNIPPETS[0]

  return (
    <Card data-testid="otel-sdk-quickstart">
      <CardHeader className={SEC_HEAD} description={t.quickstartBody} />
      <CardBody className={`${SEC_BODY} flex flex-col gap-3`}>
        <CodeBlock
          code={active.code}
          language={active.lang}
          tabs={
            <Segmented<OTelSnippetId>
              size="sm"
              aria-label={t.quickstartTitle}
              value={langId}
              onChange={setLangId}
              options={OTEL_SDK_SNIPPETS.map((s) => ({ value: s.id, label: s.label }))}
              className="border-transparent bg-transparent"
            />
          }
        />
        <p className="font-desc text-xs text-description">{t.quickstartNote}</p>
      </CardBody>
    </Card>
  )
}

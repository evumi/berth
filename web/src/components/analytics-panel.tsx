import * as React from 'react'
import { keepPreviousData, useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { areaY, defineChart, lineY, type ChartCurve, type ChartPoint, type ChartTooltipContent } from '@tanstack/charts'
import { scaleLinear } from '@tanstack/charts/scales/linear'
import { crosshair } from '@tanstack/charts/crosshair'
import { tooltip } from '@tanstack/charts/tooltip'
import { Chart } from '@tanstack/charts/react'
import { ChartNoAxesColumn, ExternalLink, RefreshCw, Unplug } from 'lucide-react'
import { analyticsBase, analyticsFetch, browserTimezone, connectOutcome } from '@/lib/analytics'
import {
  AnalyticsClientError,
  calendarDate,
  createHostClient,
  fillOverviewSeries,
  parseSeriesTimestamp,
  resolveAnalyticsRange,
  resolveTimeXAxis,
  validTimezone,
  type AnalyticsRangePreset,
  type BreakdownDimension,
  type HostClient,
  type HostState,
  type OverviewSeriesPoint,
  type ReportInterval,
  type ReportScope,
} from '@/lib/analytics-client'
import type { TimeRow } from '@/lib/chart-tooltip'
import { cn, safeHttpUrl } from '@/lib/utils'
import { localeFor, useLang, useT, type Lang } from '@/i18n'
import { ErrorState, Segmented } from '@/components/common'
import { AnalyticsSkeleton } from '@/components/loading-skeleton'
import {
  AnalyticsOnboarding,
  AnalyticsReconnect,
  SitePicker,
  analyticsStateKey,
  needsOnboarding,
  useAnalyticsState,
  useAvailableDomains,
  useUnbindAnalytics,
} from '@/components/analytics-collection'
import { SEC_BODY, SEC_HEAD } from '@/components/project-settings'
import { toastError } from '@/components/toast-error'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardHeader } from '@/components/ui/card'
import { Callout, EmptyState, Skeleton } from '@/components/ui/feedback'
import { Field, Input, NativeSelect } from '@/components/ui/input'

type SeriesMetric = 'visitors' | 'visits' | 'pageviews'

const RANGE_PRESETS: AnalyticsRangePreset[] = ['today', '24h', '7d', '30d', '90d', '180d', '1y', '3y']
const EMPTY_SERIES: OverviewSeriesPoint[] = []

// Same popover tooltip & crosshair chrome as the rest of Berth.
const chartVars = {
  '--ts-chart-tooltip-background': 'var(--surface-strong)',
  '--ts-chart-tooltip-border': '0.5px solid var(--border-light)',
  '--ts-chart-tooltip-border-radius': 'var(--r-sm)',
  '--ts-chart-tooltip-color': 'var(--text-body)',
  '--ts-chart-tooltip-font': '400 12px/16px var(--font-description)',
  '--ts-chart-tooltip-shadow': 'var(--shadow-popover)',
  '--ts-chart-tooltip-active-row-background': 'var(--fill-weak)',
  '--ts-chart-crosshair-label-halo': 'var(--surface)',
  '--ts-chart-crosshair-marker-fill': 'var(--surface)',
} as React.CSSProperties

/** Fritsch-Carlson monotone cubic Hermite spline: smooth curve without inventing overshoots. */
function monotonePath(points: readonly (readonly [number, number])[]): string {
  const n = points.length
  if (n === 0) return ''
  if (n === 1) return `M${points[0]![0].toFixed(2)},${points[0]![1].toFixed(2)}`
  if (n === 2) {
    return `M${points[0]![0].toFixed(2)},${points[0]![1].toFixed(2)}L${points[1]![0].toFixed(2)},${points[1]![1].toFixed(2)}`
  }
  const dx = new Array<number>(n - 1)
  const slopes = new Array<number>(n - 1)
  for (let i = 0; i < n - 1; i++) {
    dx[i] = points[i + 1]![0] - points[i]![0]
    slopes[i] = dx[i] !== 0 ? (points[i + 1]![1] - points[i]![1]) / dx[i]! : 0
  }
  const tangents = new Array<number>(n)
  tangents[0] = slopes[0]!
  tangents[n - 1] = slopes[n - 2]!
  for (let i = 1; i < n - 1; i++) {
    const s0 = slopes[i - 1]!
    const s1 = slopes[i]!
    if (s0 * s1 <= 0) {
      tangents[i] = 0
    } else {
      const w0 = dx[i]! + 2 * dx[i - 1]!
      const w1 = 2 * dx[i]! + dx[i - 1]!
      tangents[i] = (w0 + w1) / (w0 / s0 + w1 / s1)
    }
  }
  let d = `M${points[0]![0].toFixed(2)},${points[0]![1].toFixed(2)}`
  for (let i = 0; i < n - 1; i++) {
    const [x0, y0] = points[i]!
    const [x1, y1] = points[i + 1]!
    const h = (x1 - x0) / 3
    d += `C${(x0 + h).toFixed(2)},${(y0 + tangents[i]! * h).toFixed(2)},${(x1 - h).toFixed(2)},${(y1 - tangents[i + 1]! * h).toFixed(2)},${x1.toFixed(2)},${y1.toFixed(2)}`
  }
  return d
}

const monotoneXCurve: ChartCurve = {
  line: monotonePath,
  area: (top, bottom) => {
    if (top.length === 0) return ''
    let d = monotonePath(top)
    for (let i = bottom.length - 1; i >= 0; i--) {
      const [bx, by] = bottom[i]!
      d += `L${bx.toFixed(2)},${by.toFixed(2)}`
    }
    return `${d}Z`
  },
}

function formatCount(n: number | null | undefined, lang: Lang): string {
  if (n == null || !Number.isFinite(n)) return '—'
  return new Intl.NumberFormat(localeFor(lang)).format(Math.round(n))
}

function formatCompact(n: number): string {
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(1).replace(/\.0$/, '')}M`
  if (n >= 1_000) return `${(n / 1_000).toFixed(1).replace(/\.0$/, '')}k`
  return String(Math.round(n))
}

function formatPercent(n: number | null | undefined): string {
  if (n == null || !Number.isFinite(n)) return '—'
  const rounded = Math.round(n * 10) / 10
  return `${rounded}%`
}

function formatDuration(seconds: number | null | undefined): string {
  if (seconds == null || !Number.isFinite(seconds) || seconds < 0) return '—'
  const total = Math.round(seconds)
  const mins = Math.floor(total / 60)
  const secs = total % 60
  if (mins >= 60) {
    const hrs = Math.floor(mins / 60)
    const remMins = mins % 60
    return remMins > 0 ? `${hrs}h ${remMins}m` : `${hrs}h`
  }
  if (mins > 0) return secs > 0 ? `${mins}m ${secs}s` : `${mins}m`
  return `${secs}s`
}

function isDayInterval(interval: ReportInterval | undefined, spanMs: number): boolean {
  if (interval === 'day' || interval === 'month') return true
  if (interval === 'hour' || interval === 'minute') return spanMs > 48 * 3600_000
  return spanMs > 36 * 3600_000
}

function timeAxisFmt(lang: Lang, spanMs: number, interval?: ReportInterval, timezone?: string) {
  const day = isDayInterval(interval, spanMs)
  const multiYear = spanMs > 200 * 86_400_000
  const tz = validTimezone(timezone)
  const fmt = new Intl.DateTimeFormat(
    lang === 'en' ? 'en-GB' : localeFor(lang),
    day
      ? multiYear
        ? { year: '2-digit', month: 'numeric', ...(interval === 'month' ? {} : { day: 'numeric' }), ...(tz ? { timeZone: tz } : {}) }
        : { month: 'numeric', day: 'numeric', ...(tz ? { timeZone: tz } : {}) }
      : { hour: '2-digit', minute: '2-digit', hourCycle: 'h23', ...(tz ? { timeZone: tz } : {}) },
  )
  return (v: number) => fmt.format(v)
}

function formatRangeSummary(lang: Lang, start: number, end: number, interval?: ReportInterval, timezone?: string): string {
  const spanMs = Math.max(0, end - start)
  const locale = localeFor(lang)
  const tz = validTimezone(timezone)
  if (!isDayInterval(interval, spanMs)) {
    const fmt = new Intl.DateTimeFormat(locale, {
      month: 'short',
      day: 'numeric',
      hour: '2-digit',
      minute: '2-digit',
      hourCycle: 'h23',
      ...(tz ? { timeZone: tz } : {}),
    })
    return `${fmt.format(start)} – ${fmt.format(end)}`
  }
  const endInclusive = Math.max(start, end - 1)
  const startDay = calendarDate(start, tz)
  const endDay = calendarDate(endInclusive, tz)
  const sameYear = startDay.slice(0, 4) === endDay.slice(0, 4)
  const fmt = new Intl.DateTimeFormat(
    locale,
    sameYear
      ? { month: 'short', day: 'numeric', ...(tz ? { timeZone: tz } : {}) }
      : { year: 'numeric', month: 'short', day: 'numeric', ...(tz ? { timeZone: tz } : {}) },
  )
  if (startDay === endDay) return fmt.format(start)
  return `${fmt.format(start)} – ${fmt.format(endInclusive)}`
}

function analyticsTooltip(lang: Lang, spanMs: number, metricLabel: string, interval?: ReportInterval, timezone?: string) {
  const day = isDayInterval(interval, spanMs)
  const multiYear = spanMs > 200 * 86_400_000
  const tz = validTimezone(timezone)
  const fmt = new Intl.DateTimeFormat(
    localeFor(lang),
    day
      ? {
          ...(multiYear ? { year: 'numeric' as const } : {}),
          month: 'short',
          ...(interval === 'month' ? {} : { day: 'numeric' as const }),
          ...(tz ? { timeZone: tz } : {}),
        }
      : { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit', hourCycle: 'h23', ...(tz ? { timeZone: tz } : {}) },
  )
  return {
    use: tooltip,
    content: (points: readonly ChartPoint[]): ChartTooltipContent => {
      const first = points[0]
      if (!first) return { rows: [] }
      return {
        title: fmt.format((first.datum as TimeRow).t),
        rows: [
          {
            label: metricLabel,
            value: formatCount((first.datum as TimeRow).v, lang),
            color: 'var(--chart-1)',
          },
        ],
      }
    },
  }
}

function AnalyticsConnect({
  state,
  onConnect,
}: {
  state: HostState
  onConnect: (input: { providerId?: string; url?: string; returnTo: string; dataDomain?: string }) => Promise<void>
}) {
  const t = useT()
  const r = t.analyticsReport
  const { availableDomains, selectedDomain, setSelectedDomain } = useAvailableDomains(state)
  const [customUrl, setCustomUrl] = React.useState('')
  const [urlError, setUrlError] = React.useState<string | null>(null)
  const [outcome] = React.useState(() => connectOutcome(window.location.href))
  React.useEffect(() => {
    if (outcome.result !== null) window.history.replaceState(window.history.state, '', outcome.href)
  }, [outcome])

  const connect = useMutation({
    mutationFn: (input: { providerId?: string; url?: string }) =>
      onConnect({
        ...input,
        returnTo: connectOutcome(window.location.href).href,
        ...(selectedDomain ? { dataDomain: selectedDomain } : {}),
      }),
    onError: (e) => toastError(t, e),
  })

  const reset = connect.reset
  React.useEffect(() => {
    const restored = (e: PageTransitionEvent) => {
      if (e.persisted) reset()
    }
    window.addEventListener('pageshow', restored)
    return () => window.removeEventListener('pageshow', restored)
  }, [reset])

  const canManage = state.capabilities.manage
  const notice =
    outcome.result === 'cancelled'
      ? r.connectCancelled
      : outcome.result === 'failed'
        ? r.connectFailed
        : null

  const submitCustom = (e: React.FormEvent) => {
    e.preventDefault()
    const trimmed = customUrl.trim()
    let parsed: URL
    try {
      parsed = new URL(trimmed)
    } catch {
      setUrlError(r.connectCustomInvalid)
      return
    }
    if (parsed.protocol !== 'https:' || !parsed.hostname) {
      setUrlError(r.connectCustomInvalid)
      return
    }
    setUrlError(null)
    connect.mutate({ url: parsed.origin })
  }

  return (
    <Card>
      <CardHeader className={SEC_HEAD} icon={<ChartNoAxesColumn />} title={r.connectTitle} description={r.connectBody} />
      <CardBody className={SEC_BODY}>
        {notice && (
          <p role="alert" className="mb-4 font-desc text-sm text-danger-fg">
            {notice}
          </p>
        )}
        {canManage && availableDomains.length > 1 && (
          <div className="mb-4">
            <Field htmlFor="analytics-connect-domain" label={r.connectDomainLabel} hint={r.connectDomainHint}>
              <NativeSelect
                id="analytics-connect-domain"
                value={selectedDomain}
                disabled={connect.isPending || connect.isSuccess}
                onChange={(e) => setSelectedDomain(e.target.value)}
                className="font-mono"
              >
                {availableDomains.map((dom) => (
                  <option key={dom} value={dom}>
                    {dom}
                  </option>
                ))}
              </NativeSelect>
            </Field>
          </div>
        )}
        {availableDomains.length === 1 && (() => {
          const dom = availableDomains[0]!
          const text = r.connectDomainSingle(dom)
          const idx = text.indexOf(dom)
          return (
            <p className="mb-3 font-desc text-xs text-description">
              {idx >= 0 ? (
                <>
                  {text.slice(0, idx)}
                  <span className="font-mono text-subtitle">{dom}</span>
                  {text.slice(idx + dom.length)}
                </>
              ) : (
                text
              )}
            </p>
          )
        })()}
        {state.providers.length > 0 && (
          <ul className="divide-y divide-border-light border-t border-border-light">
            {state.providers.map((provider) => {
              const busy = (connect.isPending || connect.isSuccess) && connect.variables?.providerId === provider.id
              return (
                <li key={provider.id} className="flex items-center justify-between gap-4 py-3">
                  <div className="min-w-0">
                    <div className="flex flex-wrap items-center gap-2">
                      <p className="truncate font-medium text-title">{provider.name}</p>
                      {provider.recommended ? (
                        <Badge tone="neutral">{r.connectRecommended}</Badge>
                      ) : provider.kind === 'managed' ? (
                        <Badge tone="outline">{r.connectManaged}</Badge>
                      ) : null}
                    </div>
                    <p className="truncate font-desc text-sm text-description">
                      {provider.recommended && provider.kind === 'managed'
                        ? `${r.connectManaged} · ${provider.url}`
                        : provider.url}
                    </p>
                  </div>
                  {canManage && (
                    <Button
                      variant={provider.recommended ? 'primary' : 'secondary'}
                      className="shrink-0"
                      loading={busy}
                      disabled={connect.isPending || connect.isSuccess}
                      onClick={() => connect.mutate({ providerId: provider.id })}
                    >
                      {r.connectAction}
                    </Button>
                  )}
                </li>
              )
            })}
          </ul>
        )}
        {canManage && state.capabilities.customProvider && (
          <form onSubmit={submitCustom} className={cn('space-y-2', state.providers.length > 0 && 'mt-5 border-t border-border-light pt-4')}>
            <label htmlFor="analytics-custom-url" className="block text-sm font-medium text-title">
              {r.connectCustomLabel}
            </label>
            <div className="flex flex-col gap-2 sm:flex-row">
              <Input
                id="analytics-custom-url"
                inputSize="md"
                type="url"
                value={customUrl}
                onChange={(e) => {
                  setCustomUrl(e.target.value)
                  if (urlError) setUrlError(null)
                }}
                placeholder={r.connectCustomPlaceholder}
                aria-invalid={!!urlError}
                aria-describedby={urlError ? 'analytics-custom-url-error' : undefined}
                disabled={connect.isPending || connect.isSuccess}
              />
              <Button
                type="submit"
                variant={state.providers.length === 0 ? 'primary' : 'secondary'}
                className="shrink-0"
                loading={(connect.isPending || connect.isSuccess) && !!connect.variables?.url}
                disabled={connect.isPending || connect.isSuccess}
              >
                {r.connectCustomAction}
              </Button>
            </div>
            {urlError && (
              <p id="analytics-custom-url-error" role="alert" className="font-desc text-sm text-danger-fg">
                {urlError}
              </p>
            )}
          </form>
        )}
        {!canManage && <p className="mt-3 font-desc text-sm text-description">{r.connectViewerHint}</p>}
      </CardBody>
    </Card>
  )
}

function TrafficChart({
  series,
  metric,
  metricLabel,
  scope,
  timezone,
  preset,
  onPresetChange,
  isPending,
  lang,
}: {
  series: OverviewSeriesPoint[]
  metric: SeriesMetric
  metricLabel: string
  scope: ReportScope
  timezone?: string
  preset: AnalyticsRangePreset
  onPresetChange: (next: AnalyticsRangePreset) => void
  isPending: boolean
  lang: Lang
}) {
  const r = useT().analyticsReport

  const rows = React.useMemo<TimeRow[]>(() => {
    const filled = fillOverviewSeries(series, scope, timezone)
    const out: TimeRow[] = []
    for (const point of filled) {
      const ts = parseSeriesTimestamp(point.date, timezone)
      if (!Number.isFinite(ts)) continue
      const val =
        metric === 'visits'
          ? (point.visits ?? 0)
          : metric === 'pageviews'
            ? (point.pageviews ?? 0)
            : (point.visitors ?? 0)
      out.push({ t: ts, series: metricLabel, v: val })
    }
    return out.sort((a, b) => a.t - b.t)
  }, [series, scope, timezone, metric, metricLabel])

  const pointCount = rows.length
  const xAxis = React.useMemo(
    () => resolveTimeXAxis(rows.map((row) => row.t), scope, timezone),
    [rows, scope, timezone],
  )
  const maxVal = React.useMemo(() => rows.reduce((m, row) => (row.v > m ? row.v : m), 0), [rows])
  const rangeSummary = React.useMemo(
    () => formatRangeSummary(lang, scope.start, scope.end, scope.interval, timezone),
    [lang, scope.start, scope.end, scope.interval, timezone],
  )

  const definition = React.useMemo(
    () =>
      defineChart({
        marks: [
          areaY(rows, {
            x: 't',
            y: 'v',
            curve: monotoneXCurve,
            fill: 'var(--chart-1)',
            fillOpacity: 0.07,
          }),
          lineY(rows, {
            x: 't',
            y: 'v',
            z: 'series',
            curve: monotoneXCurve,
            stroke: 'var(--chart-1)',
            strokeWidth: 2,
            points: pointCount <= 2,
          }),
          crosshair({ x: true, y: false }),
        ],
        scales: {
          x: {
            scale: xAxis.domain ? scaleLinear().domain(xAxis.domain) : scaleLinear,
            axis: {
              line: false,
              ticks: xAxis.ticks
                ? { values: xAxis.ticks, format: timeAxisFmt(lang, xAxis.span, scope.interval, timezone), size: 0, padding: 10 }
                : { count: Math.min(6, Math.max(2, pointCount)), format: timeAxisFmt(lang, xAxis.span, scope.interval, timezone), size: 0, padding: 10 },
              tickLabels: { thin: true },
            },
          },
          y: {
            scale: scaleLinear().domain([0, Math.max(4, maxVal)]),
            nice: maxVal > 0,
            grid: { stroke: 'var(--chart-grid)', strokeOpacity: 0.45 },
            axis: {
              line: false,
              ticks: { count: 3, format: formatCompact, size: 0, padding: 10 },
            },
          },
        },
        focus: 'group-x',
        tooltip: analyticsTooltip(lang, xAxis.span, metricLabel, scope.interval, timezone),
      }),
    [rows, pointCount, xAxis, lang, maxVal, metricLabel, scope.interval, timezone],
  )

  const widerPreset: AnalyticsRangePreset | null =
    preset === 'today' || preset === '24h'
      ? '7d'
      : preset === '7d'
        ? '30d'
        : preset === '30d'
          ? '90d'
          : preset === '90d'
            ? '180d'
            : preset === '180d'
              ? '1y'
              : preset === '1y'
                ? '3y'
                : null

  return (
    <div className="pt-4">
      <div className="mb-1 flex items-center justify-between gap-2">
        <span className="inline-flex items-center gap-2 font-desc text-xs font-medium text-subtitle">
          <span aria-hidden className="size-2 rounded-full" style={{ background: 'var(--chart-1)' }} />
          {metricLabel}
        </span>
        <span className="font-desc text-xs tabular-nums text-description">{rangeSummary}</span>
      </div>

      {isPending ? (
        <div className="py-2" aria-hidden>
          <Skeleton className="h-[240px] w-full rounded-md" />
        </div>
      ) : pointCount > 0 ? (
        <div className="chart-host -mx-2" style={chartVars}>
          <Chart definition={definition} height={240} initialWidth={760} ariaLabel={`${metricLabel} (${rangeSummary})`} />
        </div>
      ) : (
        <div className="flex min-h-[220px] flex-col items-center justify-center gap-3 px-4 py-8 text-center">
          <p className="font-desc text-sm text-description">{r.chartEmpty}</p>
          {widerPreset && (
            <Button size="sm" variant="secondary" onClick={() => onPresetChange(widerPreset)}>
              {r.widenRange(r.ranges[widerPreset])}
            </Button>
          )}
        </div>
      )}
    </div>
  )
}

function BreakdownSection({
  org,
  service,
  client,
  scope,
  refreshKey,
  title,
  dimensions,
  mono = false,
  onReauth,
}: {
  org: string
  service: string
  client: HostClient
  scope: ReportScope
  refreshKey: number
  title: string
  dimensions: readonly BreakdownDimension[]
  mono?: boolean
  onReauth: () => void
}) {
  const lang = useLang()
  const r = useT().analyticsReport
  const headingId = React.useId()
  const [dim, setDim] = React.useState<BreakdownDimension>(dimensions[0]!)
  const tabRefs = React.useRef<(HTMLButtonElement | null)[]>([])

  const q = useQuery({
    queryKey: ['analytics-report', org, service, 'breakdown', dim, scope.start, scope.end, scope.interval, refreshKey],
    queryFn: ({ signal }) => client.query(`breakdown/${dim}`, scope, { signal }),
    placeholderData: keepPreviousData,
    retry: (count, err) => !(err instanceof AnalyticsClientError && err.code === 'analytics_reauth_required') && count < 1,
  })

  React.useEffect(() => {
    if (q.error instanceof AnalyticsClientError && q.error.code === 'analytics_reauth_required') {
      onReauth()
    }
  }, [q.error, onReauth])

  const rows = q.data?.rows ?? []
  const totalVisitors = q.data?.totalVisitors ?? 0
  const maxVisitors = rows.reduce((m, row) => (row.visitors > m ? row.visitors : m), 0)

  return (
    <section
      className="flex min-w-0 flex-col"
      aria-label={title}
      aria-labelledby={dimensions.length === 1 ? headingId : undefined}
    >
      <div className="mb-1.5 flex h-9 items-center justify-between gap-3">
        {dimensions.length > 1 ? (
          <div role="tablist" aria-label={title} className="flex h-full min-w-0 items-center gap-5 overflow-x-auto scrollbar-none">
            {dimensions.map((d, index) => {
              const active = d === dim
              return (
                <button
                  key={d}
                  ref={(el) => {
                    tabRefs.current[index] = el
                  }}
                  type="button"
                  role="tab"
                  aria-selected={active}
                  tabIndex={active ? 0 : -1}
                  onClick={() => setDim(d)}
                  onKeyDown={(event) => {
                    const next =
                      event.key === 'Home'
                        ? 0
                        : event.key === 'End'
                          ? dimensions.length - 1
                          : event.key === 'ArrowRight'
                            ? (index + 1) % dimensions.length
                            : event.key === 'ArrowLeft'
                              ? (index - 1 + dimensions.length) % dimensions.length
                              : -1
                    if (next < 0) return
                    event.preventDefault()
                    setDim(dimensions[next]!)
                    tabRefs.current[next]?.focus()
                  }}
                  className={cn(
                    'relative inline-flex h-full shrink-0 items-center whitespace-nowrap text-sm font-medium transition-colors duration-100',
                    active
                      ? 'text-title after:absolute after:bottom-0.5 after:left-1/2 after:h-0.5 after:w-5 after:-translate-x-1/2 after:rounded-full after:bg-primary'
                      : 'text-description hover:text-title',
                  )}
                >
                  {r.dimensions[d]}
                </button>
              )
            })}
          </div>
        ) : (
          <h3 id={headingId} className="truncate text-sm font-medium text-title">
            {title}
          </h3>
        )}
        <span className="shrink-0 font-desc text-xs text-helper">{r.columnVisitors}</span>
      </div>

      {q.isError ? (
        <div className="flex items-center justify-between gap-3 py-6 font-desc text-sm text-description">
          <span className="min-w-0 truncate">{q.error instanceof Error ? q.error.message : r.unavailableBody}</span>
          <Button size="sm" variant="secondary" className="shrink-0" onClick={() => void q.refetch()}>
            {r.retry}
          </Button>
        </div>
      ) : q.isPending ? (
        <div className="mt-2 flex flex-col gap-1.5">
          {['w-3/4', 'w-3/5', 'w-1/2', 'w-2/5'].map((w, i) => (
            <div key={i} className="flex h-9 items-center justify-between gap-4 px-2.5">
              <Skeleton className={cn('h-3.5', w)} />
              <Skeleton className="h-3.5 w-14" />
            </div>
          ))}
        </div>
      ) : rows.length === 0 ? (
        <p className="py-10 text-center font-desc text-sm text-description">{r.noRows}</p>
      ) : (
        <ul className="mt-2 flex max-h-80 flex-col gap-1 overflow-y-auto scrollbar-thin">
          {rows.slice(0, 10).map((row) => {
            const barPct = maxVisitors > 0 ? Math.max(2, (row.visitors / maxVisitors) * 100) : 0
            const share = totalVisitors > 0 ? Math.round((row.visitors / totalVisitors) * 100) : null
            return (
              <li
                key={row.name}
                className="relative flex h-9 items-center justify-between gap-4 overflow-hidden rounded-md px-2.5 transition-colors hover:bg-fill-weak"
              >
                <span
                  aria-hidden="true"
                  className="pointer-events-none absolute inset-y-0 left-0 rounded-md bg-fill transition-[width] duration-200"
                  style={{ width: `${barPct}%` }}
                />
                <span
                  className={cn('relative min-w-0 truncate text-title', mono ? 'font-mono text-xs' : 'text-sm')}
                  title={row.name}
                >
                  {row.name || '—'}
                </span>
                <span className="relative flex shrink-0 items-center gap-3 tabular-nums">
                  <span className="font-mono text-xs font-medium text-title">{formatCount(row.visitors, lang)}</span>
                  {share !== null && (
                    <span className="w-8 text-right font-mono text-xs text-description">{share}%</span>
                  )}
                </span>
              </li>
            )
          })}
        </ul>
      )}
    </section>
  )
}

function AnalyticsReport({
  org,
  service,
  state,
  client,
}: {
  org: string
  service: string
  state: HostState
  client: HostClient
}) {
  const lang = useLang()
  const r = useT().analyticsReport
  const qc = useQueryClient()
  const [preset, setPreset] = React.useState<AnalyticsRangePreset>('today')
  const [metric, setMetric] = React.useState<SeriesMetric>('visitors')
  const [refreshKey, setRefreshKey] = React.useState(0)

  const siteTimezone = React.useMemo(
    () => validTimezone(state.binding?.site.timezone) ?? validTimezone(browserTimezone()),
    [state.binding?.site.timezone],
  )

  const scope = React.useMemo<ReportScope>(() => {
    const { start, end, interval } = resolveAnalyticsRange(preset, Date.now(), siteTimezone)
    return { start, end, interval }
  }, [preset, refreshKey, siteTimezone])

  const handleReauth = React.useCallback(() => {
    void qc.invalidateQueries({ queryKey: analyticsStateKey(org, service) })
  }, [qc, org, service])

  const overview = useQuery({
    queryKey: ['analytics-report', org, service, 'overview', scope.start, scope.end, scope.interval, siteTimezone ?? '', refreshKey],
    queryFn: async ({ signal }) => ({
      report: await client.query('overview', scope, { signal }),
      scope,
      timezone: siteTimezone,
    }),
    placeholderData: keepPreviousData,
    retry: (count, err) => !(err instanceof AnalyticsClientError && err.code === 'analytics_reauth_required') && count < 1,
  })

  React.useEffect(() => {
    if (overview.error instanceof AnalyticsClientError && overview.error.code === 'analytics_reauth_required') {
      handleReauth()
    }
  }, [overview.error, handleReauth])

  const provider = state.providers.find((p) => p.id === state.connection?.providerId)
  const providerHref = provider ? safeHttpUrl(provider.url) : null
  const siteDomain = state.binding?.site.domain ?? state.dataDomain ?? ''
  const teamName = state.connection?.team?.name
  const data = overview.data?.report
  const reportScope = overview.data?.scope ?? scope
  const reportTimezone = overview.data?.timezone ?? siteTimezone
  const effectiveInterval = data?.seriesInterval ?? reportScope.interval
  const chartScope = React.useMemo<ReportScope>(
    () => (effectiveInterval ? { ...reportScope, interval: effectiveInterval } : reportScope),
    [reportScope, effectiveInterval],
  )
  const series = data?.series ?? EMPTY_SERIES
  const hasVisitors = series.some((p) => typeof p.visitors === 'number')
  const hasVisits = series.some((p) => typeof p.visits === 'number')
  const hasPageviews = series.some((p) => typeof p.pageviews === 'number')
  const fallbackMetric: SeriesMetric = hasVisitors ? 'visitors' : hasPageviews ? 'pageviews' : hasVisits ? 'visits' : 'visitors'
  const effectiveMetric: SeriesMetric =
    series.length === 0
      ? metric
      : metric === 'visitors' && !hasVisitors
        ? fallbackMetric
        : metric === 'visits' && !hasVisits
          ? fallbackMetric
          : metric === 'pageviews' && !hasPageviews
            ? fallbackMetric
            : metric

  const hasSeriesTraffic = series.some(
    (p) => (p.visitors ?? 0) > 0 || (p.visits ?? 0) > 0 || (p.pageviews ?? 0) > 0,
  )
  const hasZeroTraffic =
    data !== undefined &&
    (data.visitors ?? 0) === 0 &&
    (data.visits ?? 0) === 0 &&
    (data.pageviews ?? 0) === 0 &&
    !hasSeriesTraffic
  // Treat an empty placeholder carried over from a previous range as loading so switching from
  // an empty Today view to 7d/30d never falsely claims the new range is empty while fetching.
  const isLoadingRange = overview.isPending || (overview.isPlaceholderData && hasZeroTraffic)
  const isEmptyRange = !isLoadingRange && !overview.isError && hasZeroTraffic

  const widerPreset: AnalyticsRangePreset | null =
    preset === 'today' || preset === '24h'
      ? '7d'
      : preset === '7d'
        ? '30d'
        : preset === '30d'
          ? '90d'
          : preset === '90d'
            ? '180d'
            : preset === '180d'
              ? '1y'
              : preset === '1y'
                ? '3y'
                : null

  const rangeSummary = React.useMemo(
    () => formatRangeSummary(lang, scope.start, scope.end, scope.interval, siteTimezone),
    [lang, scope.start, scope.end, scope.interval, siteTimezone],
  )

  const viewsPerVisit =
    data?.viewsPerVisit != null
      ? data.viewsPerVisit
      : data && data.visits != null && data.visits > 0 && data.pageviews != null
        ? data.pageviews / data.visits
        : undefined

  const kpis: { key: string; label: string; value: string; seriesKey?: SeriesMetric }[] = [
    {
      key: 'visitors',
      label: r.metrics.visitors,
      value: formatCount(data?.visitors, lang),
      seriesKey: !isEmptyRange && (series.length === 0 || hasVisitors) ? 'visitors' : undefined,
    },
    {
      key: 'visits',
      label: r.metrics.visits,
      value: formatCount(data?.visits, lang),
      seriesKey: !isEmptyRange && (series.length === 0 || hasVisits) ? 'visits' : undefined,
    },
    {
      key: 'pageviews',
      label: r.metrics.pageviews,
      value: formatCount(data?.pageviews, lang),
      seriesKey: !isEmptyRange && (series.length === 0 || hasPageviews) ? 'pageviews' : undefined,
    },
    {
      key: 'viewsPerVisit',
      label: r.metrics.viewsPerVisit,
      value: viewsPerVisit !== undefined && Number.isFinite(viewsPerVisit) ? viewsPerVisit.toFixed(1) : '—',
    },
    { key: 'bounceRate', label: r.metrics.bounceRate, value: formatPercent(data?.bounceRate) },
    { key: 'visitDuration', label: r.metrics.visitDuration, value: formatDuration(data?.visitDuration) },
  ]

  return (
    <div className="flex flex-col gap-6">
      {overview.isFetching && !overview.isPending && (
        <span role="status" className="sr-only">
          {r.updating}
        </span>
      )}

      <div className="flex min-w-0 flex-wrap items-center justify-between gap-x-4 gap-y-2.5">
        <div className="flex min-w-0 items-baseline gap-2">
          <h2 className="truncate text-base font-medium text-title">{siteDomain}</h2>
          {teamName && <span className="shrink-0 font-desc text-xs text-description">· {teamName}</span>}
        </div>
        <div className="flex max-w-full flex-wrap items-center gap-1.5">
          <div className="-mx-1 max-w-full overflow-x-auto px-1 scrollbar-none">
            <Segmented
              size="sm"
              value={preset}
              onChange={setPreset}
              overflowAfter="90d"
              aria-label={r.rangeLabel}
              options={RANGE_PRESETS.map((p) => ({ value: p, label: r.ranges[p] }))}
            />
          </div>
          <Button
            size="icon-sm"
            variant="ghost"
            aria-label={r.refresh}
            title={r.refresh}
            disabled={overview.isFetching}
            onClick={() => setRefreshKey((k) => k + 1)}
          >
            <RefreshCw className={cn(overview.isFetching && 'animate-spin')} />
          </Button>
          {providerHref && (
            <Button size="sm" variant="ghost" className="text-sm max-sm:-ml-2" asChild>
              <a href={providerHref} target="_blank" rel="noopener noreferrer">
                {r.openInEvumi}
                <ExternalLink aria-hidden className="size-3.5 text-description" />
              </a>
            </Button>
          )}
        </div>
      </div>

      {overview.isError ? (
        <Callout
          tone="danger"
          action={
            <Button size="sm" variant="secondary" onClick={() => void overview.refetch()}>
              {r.retry}
            </Button>
          }
        >
          {overview.error instanceof Error ? overview.error.message : r.unavailableBody}
        </Callout>
      ) : (
        <section aria-label={r.chartTitle} className="min-w-0">
          <div
            className="grid grid-cols-2 gap-x-6 gap-y-4 pb-2 pt-1 sm:grid-cols-3 lg:grid-cols-6"
            aria-label={r.summaryLabel}
          >
            {kpis.map((item) => {
              const active = !isEmptyRange && item.seriesKey === effectiveMetric
              const inner = (
                <>
                  <span className={cn('block truncate font-desc text-xs transition-colors', active ? 'font-medium text-title' : 'text-description')}>
                    {item.label}
                  </span>
                  {isLoadingRange ? (
                    <Skeleton className="mt-2 h-6 w-16" />
                  ) : (
                    <span
                      className={cn(
                        'mt-1.5 block truncate text-2xl font-medium tracking-[-0.02em] tabular-nums',
                        isEmptyRange ? 'text-description' : 'text-title',
                      )}
                    >
                      {item.value}
                    </span>
                  )}
                </>
              )
              if (item.seriesKey) {
                const target = item.seriesKey
                return (
                  <button
                    key={item.key}
                    type="button"
                    aria-pressed={active}
                    onClick={() => setMetric(target)}
                    className={cn(
                      'group relative min-w-0 rounded-xs pb-2 text-left transition-colors',
                      active &&
                        'after:absolute after:bottom-0 after:left-0 after:h-0.5 after:w-8 after:rounded-full after:bg-primary',
                    )}
                  >
                    {inner}
                  </button>
                )
              }
              return (
                <div key={item.key} className="min-w-0 pb-2">
                  {inner}
                </div>
              )
            })}
          </div>

          {isEmptyRange ? (
            <EmptyState
              className="py-16"
              icon={ChartNoAxesColumn}
              title={r.chartEmpty}
              body={rangeSummary}
              action={
                widerPreset ? (
                  <Button size="sm" variant="secondary" onClick={() => setPreset(widerPreset)}>
                    {r.widenRange(r.ranges[widerPreset])}
                  </Button>
                ) : undefined
              }
            />
          ) : (
            <TrafficChart
              series={series}
              metric={effectiveMetric}
              metricLabel={r.metrics[effectiveMetric]}
              scope={isLoadingRange ? scope : chartScope}
              timezone={isLoadingRange ? siteTimezone : reportTimezone}
              preset={preset}
              onPresetChange={setPreset}
              isPending={isLoadingRange}
              lang={lang}
            />
          )}
        </section>
      )}

      {!overview.isError && !isLoadingRange && !isEmptyRange && (
        <div className="grid gap-x-10 gap-y-8 pt-2 lg:grid-cols-2">
          <BreakdownSection
            org={org}
            service={service}
            client={client}
            scope={scope}
            refreshKey={refreshKey}
            title={r.cards.pages}
            dimensions={['page', 'entry_page', 'exit_page']}
            mono
            onReauth={handleReauth}
          />
          <BreakdownSection
            org={org}
            service={service}
            client={client}
            scope={scope}
            refreshKey={refreshKey}
            title={r.cards.acquisition}
            dimensions={['channel', 'source']}
            onReauth={handleReauth}
          />
          <BreakdownSection
            org={org}
            service={service}
            client={client}
            scope={scope}
            refreshKey={refreshKey}
            title={r.cards.countries}
            dimensions={['country']}
            onReauth={handleReauth}
          />
          <BreakdownSection
            org={org}
            service={service}
            client={client}
            scope={scope}
            refreshKey={refreshKey}
            title={r.cards.browsers}
            dimensions={['browser']}
            onReauth={handleReauth}
          />
        </div>
      )}
    </div>
  )
}

export default function AnalyticsPanel({ org, service }: { org: string; service: string }) {
  const t = useT()
  const r = t.analyticsReport
  const c = t.analyticsCollection
  const client = React.useMemo(
    () => createHostClient({ base: analyticsBase(org, service), fetch: analyticsFetch }),
    [org, service],
  )
  const state = useAnalyticsState(org, service)
  const unbind = useUnbindAnalytics(org, service)
  const [skipped, setSkipped] = React.useState(false)

  const connect = React.useCallback(
    async (input: { providerId?: string; url?: string; returnTo: string; dataDomain?: string }) => {
      const { authorizeUrl } = await client.connect(input)
      const safe = safeHttpUrl(authorizeUrl)
      if (!safe) throw new Error('Invalid authorize URL')
      window.location.assign(safe)
    },
    [client],
  )

  if (state.isPending) return <AnalyticsSkeleton />
  if (state.isError) return <ErrorState error={state.error} onRetry={() => void state.refetch()} />
  if (state.data.status === 'needs_connection') {
    return <AnalyticsConnect state={state.data} onConnect={connect} />
  }
  if (state.data.status === 'provider_unavailable') {
    return (
      <EmptyState
        icon={Unplug}
        title={r.unavailableTitle}
        body={state.data.problem?.message || r.unavailableBody}
        action={
          <div className="flex flex-wrap items-center justify-center gap-2">
            <Button variant="secondary" disabled={unbind.isPending} onClick={() => void state.refetch()}>
              {r.retry}
            </Button>
            {state.data.capabilities.manage && state.data.connection && (
              <Button variant="danger-ghost" loading={unbind.isPending} onClick={() => unbind.mutate()}>
                {c.disconnect}
              </Button>
            )}
          </div>
        }
      />
    )
  }
  if (state.data.status === 'needs_site') {
    return <SitePicker org={org} service={service} state={state.data} onConnect={connect} />
  }
  if (state.data.status === 'reauth_required') {
    return <AnalyticsReconnect org={org} service={service} state={state.data} onConnect={connect} />
  }
  if (!skipped && needsOnboarding(state.data, org, service)) {
    return <AnalyticsOnboarding org={org} service={service} state={state.data} onDone={() => setSkipped(true)} />
  }
  return <AnalyticsReport key={`${org}:${service}`} org={org} service={service} state={state.data} client={client} />
}

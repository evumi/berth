import * as React from 'react'
import { keepPreviousData, useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Activity, ChevronDown, ChevronUp, Plus, Trash2 } from 'lucide-react'
import { api } from '@/lib/api'
import { EDGE_TRAFFIC_RANGES } from '@/lib/edge-traffic'
import { qk } from '@/lib/queries'
import type { EdgeRedirect, EdgeTrafficPoint, EdgeTrafficRange, EdgeTrafficReport } from '@/lib/types'
import { cn } from '@/lib/utils'
import { localeFor, useLang, useT, type Lang } from '@/i18n'
import { ErrorState } from '@/components/common'
import { toastError } from '@/components/toast-error'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { EmptyState, Skeleton, toast } from '@/components/ui/feedback'
import { Field, Input, NativeSelect } from '@/components/ui/input'

export { EDGE_TRAFFIC_RANGES }

const HTTP_STATUS_TEXT: Record<string, string> = {
  '200': 'OK',
  '201': 'Created',
  '202': 'Accepted',
  '204': 'No Content',
  '206': 'Partial Content',
  '301': 'Moved Permanently',
  '302': 'Found',
  '304': 'Not Modified',
  '307': 'Temporary Redirect',
  '308': 'Permanent Redirect',
  '400': 'Bad Request',
  '401': 'Unauthorized',
  '403': 'Forbidden',
  '404': 'Not Found',
  '405': 'Method Not Allowed',
  '408': 'Request Timeout',
  '410': 'Gone',
  '413': 'Payload Too Large',
  '422': 'Unprocessable Entity',
  '429': 'Too Many Requests',
  '499': 'Client Closed',
  '500': 'Internal Server Error',
  '502': 'Bad Gateway',
  '503': 'Service Unavailable',
  '504': 'Gateway Timeout',
}

export function formatTrafficCount(n: number, lang: Lang): string {
  if (!Number.isFinite(n)) return '0'
  return new Intl.NumberFormat(localeFor(lang)).format(Math.round(n))
}

export function formatTrafficBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes <= 0) return '0 B'
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB']
  let v = bytes
  let idx = 0
  while (v >= 1024 && idx < units.length - 1) {
    v /= 1024
    idx++
  }
  if (idx === 0) return `${Math.round(v)} B`
  const digits = v >= 100 ? 0 : 1
  return `${v.toFixed(digits).replace(/\.0$/, '')} ${units[idx]}`
}

export function formatShare(part: number, total: number): string {
  if (total <= 0 || part <= 0) return '0%'
  const pct = (part / total) * 100
  if (pct >= 10) return `${Math.round(pct)}%`
  if (pct >= 1) return `${pct.toFixed(1).replace(/\.0$/, '')}%`
  if (pct >= 0.05) return `${pct.toFixed(1)}%`
  return '<0.1%'
}

function isUTCDailyRange(range: EdgeTrafficRange): boolean {
  return range === '90d' || range === '180d' || range === '1y' || range === '3y'
}

export function formatRangeSpan(fromIso: string, toIso: string, range: EdgeTrafficRange, lang: Lang): string {
  const from = new Date(fromIso)
  const to = new Date(toIso)
  if (Number.isNaN(from.getTime()) || Number.isNaN(to.getTime())) return ''
  const locale = localeFor(lang)
  if (range === 'today' || range === '24h') {
    const fmt = new Intl.DateTimeFormat(locale, { month: 'numeric', day: 'numeric', hour: '2-digit', minute: '2-digit', hour12: false })
    return `${fmt.format(from)} – ${fmt.format(to)}`
  }
  // [from, to) is half-open; format to - 1ms so inclusive daily ranges (7d..3y) end on today, not tomorrow.
  const end = new Date(Math.max(from.getTime(), to.getTime() - 1))
  const utc = isUTCDailyRange(range)
  const multiYear =
    (utc ? from.getUTCFullYear() !== end.getUTCFullYear() : from.getFullYear() !== end.getFullYear()) ||
    range === '1y' ||
    range === '3y'
  const fmt = new Intl.DateTimeFormat(locale, {
    ...(multiYear ? { year: 'numeric', month: 'numeric', day: 'numeric' } : { month: 'numeric', day: 'numeric' }),
    ...(utc ? { timeZone: 'UTC' } : {}),
  })
  return `${fmt.format(from)} – ${fmt.format(end)}`
}

export function formatTickLabel(iso: string, range: EdgeTrafficRange): string {
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return ''
  if (range === 'today' || range === '24h') {
    return `${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`
  }
  const utc = isUTCDailyRange(range)
  const y = utc ? d.getUTCFullYear() : d.getFullYear()
  const mo = (utc ? d.getUTCMonth() : d.getMonth()) + 1
  const day = utc ? d.getUTCDate() : d.getDate()
  if (range === '1y' || range === '3y') {
    return `${String(y).slice(-2)}/${String(mo).padStart(2, '0')}`
  }
  return `${String(mo).padStart(2, '0')}/${String(day).padStart(2, '0')}`
}

export function isSingleUTCDay(fromIso: string, toIso: string): boolean {
  const from = new Date(fromIso)
  const to = new Date(toIso)
  if (Number.isNaN(from.getTime()) || Number.isNaN(to.getTime())) return true
  const end = new Date(Math.max(from.getTime(), to.getTime() - 1))
  return (
    from.getUTCFullYear() === end.getUTCFullYear() &&
    from.getUTCMonth() === end.getUTCMonth() &&
    from.getUTCDate() === end.getUTCDate()
  )
}

function formatPointTooltipTime(iso: string, range: EdgeTrafficRange, lang: Lang): string {
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return ''
  const locale = localeFor(lang)
  const utc = isUTCDailyRange(range)
  if (range === '1y' || range === '3y') {
    return new Intl.DateTimeFormat(locale, { year: 'numeric', month: 'short', day: 'numeric', ...(utc ? { timeZone: 'UTC' } : {}) }).format(d)
  }
  if (range === '30d' || range === '90d' || range === '180d') {
    return new Intl.DateTimeFormat(locale, { month: 'short', day: 'numeric', ...(utc ? { timeZone: 'UTC' } : {}) }).format(d)
  }
  return new Intl.DateTimeFormat(locale, { month: 'numeric', day: 'numeric', hour: '2-digit', minute: '2-digit', hour12: false }).format(d)
}

/** Pick evenly distributed round-index axis ticks (max ~8) so labels never crowd or wrap. */
export function selectAxisTickIndices(len: number, maxTicks = 8): number[] {
  if (len <= 0) return []
  if (len === 1) return [0]
  const count = Math.min(len, maxTicks)
  const out: number[] = []
  for (let i = 0; i < count; i++) {
    const idx = Math.round((i * (len - 1)) / (count - 1))
    if (out[out.length - 1] !== idx) out.push(idx)
  }
  return out
}

/** Fritsch-Carlson monotone cubic Hermite spline for smooth sparklines with zero overshoot. */
export function buildSmoothSparklinePaths(values: readonly number[], width = 800, height = 48): { line: string; area: string; max: number } {
  const n = values.length
  const maxVal = values.reduce((m, v) => (v > m ? v : m), 0)
  const baseY = height - 1
  if (n === 0) return { line: '', area: '', max: 0 }

  const padTop = 5
  const usableH = height - padTop - 2
  const pts: [number, number][] = values.map((v, i) => {
    const x = n === 1 ? width / 2 : (i / (n - 1)) * width
    const ratio = maxVal > 0 ? Math.max(0, v) / maxVal : 0
    const y = baseY - ratio * usableH
    return [x, Math.max(padTop, Math.min(baseY, y))]
  })

  if (n === 1) {
    const y = pts[0]![1].toFixed(2)
    return {
      line: `M0,${y}L${width},${y}`,
      area: `M0,${y}L${width},${y}L${width},${baseY}L0,${baseY}Z`,
      max: maxVal,
    }
  }
  if (n === 2) {
    const line = `M${pts[0]![0].toFixed(2)},${pts[0]![1].toFixed(2)}L${pts[1]![0].toFixed(2)},${pts[1]![1].toFixed(2)}`
    return {
      line,
      area: `${line}L${width},${baseY}L0,${baseY}Z`,
      max: maxVal,
    }
  }

  const dx = new Array<number>(n - 1)
  const slopes = new Array<number>(n - 1)
  for (let i = 0; i < n - 1; i++) {
    dx[i] = pts[i + 1]![0] - pts[i]![0]
    slopes[i] = dx[i] !== 0 ? (pts[i + 1]![1] - pts[i]![1]) / dx[i]! : 0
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
  let line = `M${pts[0]![0].toFixed(2)},${pts[0]![1].toFixed(2)}`
  for (let i = 0; i < n - 1; i++) {
    const [x0, y0] = pts[i]!
    const [x1, y1] = pts[i + 1]!
    const h = (x1 - x0) / 3
    const cy0 = Math.max(padTop, Math.min(baseY, y0 + tangents[i]! * h))
    const cy1 = Math.max(padTop, Math.min(baseY, y1 - tangents[i + 1]! * h))
    line += `C${(x0 + h).toFixed(2)},${cy0.toFixed(2)},${(x1 - h).toFixed(2)},${cy1.toFixed(2)},${x1.toFixed(2)},${y1.toFixed(2)}`
  }
  return {
    line,
    area: `${line}L${width},${baseY}L0,${baseY}Z`,
    max: maxVal,
  }
}

function statusDotColor(code: string): string {
  if (code.startsWith('2')) return 'var(--success)'
  if (code.startsWith('3')) return 'var(--chart-1)'
  if (code.startsWith('4')) return 'var(--warning)'
  if (code.startsWith('5')) return 'var(--danger)'
  return 'var(--text-helper)'
}

function statusDisplayLabel(code: string): string {
  const phrase = HTTP_STATUS_TEXT[code]
  return phrase ? `${code} ${phrase}` : code
}

interface RedirectModalState {
  sourcePath: string
  targetUrl: string
  statusCode: number
  existingId?: string
  lockSource?: boolean
  error?: string
}

export interface EdgeTrafficPanelProps {
  org: string
  service: string
  envId: string
  range: EdgeTrafficRange
  canEdit: boolean
}

export default function EdgeTrafficPanel({ org, service, envId, range, canEdit }: EdgeTrafficPanelProps) {
  const t = useT()
  const et = t.edgeTraffic
  const lang = useLang()
  const qc = useQueryClient()
  const tzOffset = React.useMemo(() => -new Date().getTimezoneOffset(), [])

  const query = useQuery({
    queryKey: [...qk.edgeTraffic(org, service, envId, range), tzOffset],
    queryFn: () => api.edgeTraffic(org, service, { environment: envId, range, tz_offset: tzOffset }),
    placeholderData: keepPreviousData,
    refetchInterval: 30_000,
  })

  const [hoverIdx, setHoverIdx] = React.useState<number | null>(null)
  const [assetsOpen, setAssetsOpen] = React.useState(false)
  const [probesOpen, setProbesOpen] = React.useState(false)
  const [redirectsOpen, setRedirectsOpen] = React.useState(false)
  const [modal, setModal] = React.useState<RedirectModalState | null>(null)

  React.useEffect(() => {
    setHoverIdx(null)
  }, [org, service, envId, range])

  const upsertRedirect = useMutation({
    mutationFn: (input: { source_path: string; target_url: string; status_code: number }) =>
      api.upsertEdgeRedirect(org, service, input),
    onSuccess: (saved) => {
      toast(et.redirects.saved(saved.source_path, saved.target_url))
      setModal(null)
      void qc.invalidateQueries({ queryKey: qk.edgeTrafficPrefix(org, service) })
      void qc.invalidateQueries({ queryKey: qk.edgeRedirects(org, service) })
    },
    onError: (err) => {
      const msg = err instanceof Error && err.message ? err.message : undefined
      if (msg) {
        setModal((cur) => (cur ? { ...cur, error: msg } : cur))
      }
      toastError(t, err)
    },
  })

  const deleteRedirect = useMutation({
    mutationFn: (red: EdgeRedirect) => api.deleteEdgeRedirect(org, service, red.id).then(() => red),
    onSuccess: (red) => {
      toast(et.redirects.deleted(red.source_path))
      setModal((cur) => (cur?.existingId === red.id ? null : cur))
      void qc.invalidateQueries({ queryKey: qk.edgeTrafficPrefix(org, service) })
      void qc.invalidateQueries({ queryKey: qk.edgeRedirects(org, service) })
    },
    onError: (err) => toastError(t, err),
  })

  if (query.isPending) {
    return <EdgeTrafficSkeleton />
  }
  if (query.isError) {
    return <ErrorState error={query.error} onRetry={() => void query.refetch()} />
  }

  const report: EdgeTrafficReport = query.data
  const reportRange = report.range
  const { summary } = report
  const totalErrors = summary.status_4xx + summary.status_5xx
  const rawErrPct = summary.requests > 0 ? (totalErrors / summary.requests) * 100 : 0
  const totalErrRate =
    totalErrors <= 0 || summary.requests <= 0
      ? '0'
      : rawErrPct < 0.01
        ? '<0.01'
        : rawErrPct.toFixed(2).replace(/\.00$/, '')
  const assetSharePct = summary.bytes > 0 ? Math.min(100, Math.round((summary.asset_bytes / summary.bytes) * 100)) : 0

  const series = report.series ?? []
  const reqVals = series.map((p) => p.requests)
  const pageVals = series.map((p) => p.pages)
  const errVals = series.map((p) => p.status_4xx + p.status_5xx)

  const reqPath = buildSmoothSparklinePaths(reqVals)
  const pagePath = buildSmoothSparklinePaths(pageVals)
  const errPath = buildSmoothSparklinePaths(errVals)

  const peakUnit =
    report.bucket_seconds <= 3600
      ? '/h'
      : report.bucket_seconds <= 21600
        ? '/6h'
        : report.bucket_seconds >= 604800
          ? '/w'
          : '/d'
  const bucketLabel =
    report.bucket_seconds <= 3600
      ? et.bucketMeta.hourly
      : report.bucket_seconds <= 21600
        ? et.bucketMeta.sixHourly
        : report.bucket_seconds >= 604800
          ? et.bucketMeta.weekly
          : et.bucketMeta.daily
  const metaParts = [bucketLabel]
  if (report.ingress_nodes > 0) metaParts.push(et.bucketMeta.nodes(report.ingress_nodes))

  const tickIndices = selectAxisTickIndices(series.length, 8)
  const statusTotal = summary.status_2xx + summary.status_3xx + summary.status_4xx + summary.status_5xx

  const topPages = report.top_pages ?? []
  const brokenLinks = report.broken_links ?? []
  const topReferrers = report.top_referrers ?? []
  const statusCodes = report.status_codes ?? []
  const topAssets = report.top_assets ?? []
  const topProbes = report.top_probes ?? []
  const redirects = report.redirects ?? []

  const shownPages = topPages.slice(0, 8)
  const pagesOther = (report.top_pages_other ?? 0) + topPages.slice(8).reduce((a, b) => a + b.count, 0)
  const shownBroken = brokenLinks.slice(0, 8)
  const brokenOther = (report.broken_links_other ?? 0) + brokenLinks.slice(8).reduce((a, b) => a + b.count, 0)
  const shownRefs = topReferrers.slice(0, 8)
  const refsOther = (report.top_referrers_other ?? 0) + topReferrers.slice(8).reduce((a, b) => a + b.count, 0)
  const shownCodes = statusCodes.slice(0, 8)
  const codesOther = (report.status_codes_other ?? 0) + statusCodes.slice(8).reduce((a, b) => a + b.count, 0)
  const shownAssets = topAssets.slice(0, 12)
  const assetsOtherReqs = (report.top_assets_other_requests ?? 0) + topAssets.slice(12).reduce((a, b) => a + b.requests, 0)
  const assetsOtherBytes = (report.top_assets_other_bytes ?? 0) + topAssets.slice(12).reduce((a, b) => a + b.bytes, 0)
  const shownProbes = topProbes.slice(0, 12)
  const probesOther = (report.top_probes_other ?? 0) + topProbes.slice(12).reduce((a, b) => a + b.count, 0)

  const maxPage = shownPages.reduce((m, r) => Math.max(m, r.count), pagesOther)
  const maxBroken = shownBroken.reduce((m, r) => Math.max(m, r.count), brokenOther)
  const maxRef = shownRefs.reduce((m, r) => Math.max(m, r.count), refsOther)
  const maxCode = shownCodes.reduce((m, r) => Math.max(m, r.count), codesOther)
  const maxProbe = shownProbes.reduce((m, r) => Math.max(m, r.count), probesOther)
  const maxAsset = shownAssets.reduce((m, r) => Math.max(m, r.requests), assetsOtherReqs)

  const totalPageBreakdown = summary.pages > 0 ? summary.pages : shownPages.reduce((a, b) => a + b.count, 0) + pagesOther
  const totalRefBreakdown = shownRefs.reduce((a, b) => a + b.count, 0) + refsOther
  const codesSum = shownCodes.reduce((a, b) => a + b.count, 0) + codesOther
  const totalCodeBreakdown = Math.max(statusTotal, codesSum)

  const classPills = [
    { key: 'api', label: et.classes.api, value: summary.api_requests ?? 0 },
    { key: 'bot', label: et.classes.bot, value: summary.bot_requests ?? 0 },
    { key: 'monitor', label: et.classes.monitor, value: summary.monitor_requests ?? 0 },
    { key: 'prefetch', label: et.classes.prefetch, value: summary.prefetch_requests ?? 0 },
  ].filter((c) => c.value > 0)

  const hasAnyTraffic = summary.requests > 0 || summary.probe_requests > 0
  const activeHoverIdx = hoverIdx !== null && hoverIdx >= 0 && hoverIdx < series.length ? hoverIdx : null
  const hoveredPoint: EdgeTrafficPoint | null = activeHoverIdx !== null ? series[activeHoverIdx]! : null
  const singleUTCDay = isSingleUTCDay(report.from, report.to)
  const isMutating = upsertRedirect.isPending || deleteRedirect.isPending

  const openRedirectFor = (sourcePath: string, existing?: EdgeRedirect) => {
    setModal({
      sourcePath,
      targetUrl: existing?.target_url ?? (sourcePath === '/' ? '' : '/'),
      statusCode: existing?.status_code ?? 301,
      existingId: existing?.id,
      lockSource: Boolean(sourcePath),
    })
  }

  const submitRedirect = () => {
    if (!modal || isMutating) return
    const src = modal.sourcePath.trim()
    const dst = modal.targetUrl.trim()
    if (!src || !dst) return
    setModal((cur) => (cur ? { ...cur, error: undefined } : cur))
    upsertRedirect.mutate({
      source_path: src,
      target_url: dst,
      status_code: modal.statusCode,
    })
  }

  return (
    <div className="min-w-0">
      {/* Flush 5-KPI Strip — open whitespace, no dividing hairlines */}
      <section
        aria-label={et.summaryLabel}
        className="grid grid-cols-2 gap-x-5 gap-y-4 pb-6 pt-1 md:grid-cols-5 md:gap-x-6"
      >
        <div className="min-w-0">
          <div className="font-desc text-xs text-description">{et.kpi.requests}</div>
          <div className="mt-1.5 text-2xl font-medium tracking-[-0.025em] tabular-nums text-title">
            {formatTrafficCount(summary.requests, lang)}
          </div>
          <div className="mt-1 font-desc text-[11.5px] tabular-nums text-helper">
            {summary.probe_requests > 0
              ? et.kpi.requestsSub(formatTrafficCount(summary.probe_requests, lang))
              : et.kpi.requestsNoProbes}
          </div>
        </div>

        <div className="min-w-0">
          <div className="font-desc text-xs text-description">{et.kpi.pages}</div>
          <div className="mt-1.5 text-2xl font-medium tracking-[-0.025em] tabular-nums text-title">
            {formatTrafficCount(summary.pages, lang)}
          </div>
          <div className="mt-1 font-desc text-[11.5px] text-helper">{et.kpi.pagesSub}</div>
        </div>

        <div className="min-w-0">
          <div className="font-desc text-xs text-description">{et.kpi.visitors}</div>
          <div className="mt-1.5 text-2xl font-medium tracking-[-0.025em] tabular-nums text-title">
            {formatTrafficCount(summary.visitors, lang)}
          </div>
          <div className="mt-1 font-desc text-[11.5px] text-helper">
            {singleUTCDay ? et.kpi.visitorsSub : et.kpi.visitorsMultiDaySub}
          </div>
        </div>

        <div className="min-w-0">
          <div className="font-desc text-xs text-description">{et.kpi.bandwidth}</div>
          <div className="mt-1.5 text-2xl font-medium tracking-[-0.025em] tabular-nums text-title">
            {formatTrafficBytes(summary.bytes)}
          </div>
          <div className="mt-1 font-desc text-[11.5px] tabular-nums text-helper">
            {summary.bytes > 0 ? et.kpi.bandwidthSub(assetSharePct) : et.kpi.bandwidthZero}
          </div>
        </div>

        <div className="min-w-0 col-span-2 md:col-span-1">
          <div className="font-desc text-xs text-description">{et.kpi.errors}</div>
          <div className="mt-1.5 text-2xl font-medium tracking-[-0.025em] tabular-nums text-title">
            {formatTrafficCount(totalErrors, lang)}
          </div>
          <div
            className={cn(
              'mt-1 font-desc text-[11.5px] tabular-nums',
              totalErrors > 0 ? 'text-danger-fg' : 'text-helper',
            )}
          >
            {totalErrors > 0
              ? et.kpi.errorsSub(totalErrRate, formatTrafficCount(summary.status_5xx, lang))
              : et.kpi.errorsClean}
          </div>
        </div>
      </section>

      {!hasAnyTraffic ? (
        <div className="py-10">
          <EmptyState
            icon={Activity}
            title={et.empty.title}
            body={et.empty.body}
            action={
              canEdit ? (
                <Button size="sm" variant="secondary" onClick={() => setModal({ sourcePath: '', targetUrl: '', statusCode: 301 })}>
                  <Plus aria-hidden className="size-3.5" />
                  {et.redirects.add}
                </Button>
              ) : undefined
            }
          />
        </div>
      ) : (
        <>
          {/* 3-Lane Smooth Monotone Horizon Sparklines + Status Code Ribbon */}
          <section aria-label={et.chartLabel} className="pb-6 pt-1">
            <div className="mb-3 flex flex-wrap items-center justify-between gap-2 font-desc text-xs text-description">
              <span>{metaParts.join(' · ')}</span>
              {hoveredPoint ? (
                <span className="inline-flex flex-wrap items-center gap-3 font-mono text-[11.5px] tabular-nums text-title">
                  <span className="text-description">{formatPointTooltipTime(hoveredPoint.at, reportRange, lang)}</span>
                  <span>
                    {et.lanes.requests} {formatTrafficCount(hoveredPoint.requests, lang)}
                  </span>
                  <span>
                    {et.lanes.pages} {formatTrafficCount(hoveredPoint.pages, lang)}
                  </span>
                  <span className={hoveredPoint.status_4xx + hoveredPoint.status_5xx > 0 ? 'text-danger-fg' : undefined}>
                    {et.lanes.errors} {formatTrafficCount(hoveredPoint.status_4xx + hoveredPoint.status_5xx, lang)}
                  </span>
                </span>
              ) : (
                <span className="font-mono text-[11.5px] text-description">
                  {formatRangeSpan(report.from, report.to, reportRange, lang)}
                </span>
              )}
            </div>

            <div className="flex flex-col gap-2.5" onMouseLeave={() => setHoverIdx(null)}>
              <HorizonLane
                label={et.lanes.requests}
                color="var(--chart-1)"
                fillOpacity={0.09}
                path={reqPath}
                total={formatTrafficCount(summary.requests, lang)}
                peak={et.lanes.peak(formatTrafficCount(reqPath.max, lang), peakUnit)}
                count={series.length}
                hoverIdx={activeHoverIdx}
                onHover={setHoverIdx}
              />
              <HorizonLane
                label={et.lanes.pages}
                color="var(--text-subtitle)"
                fillOpacity={0.07}
                path={pagePath}
                total={formatTrafficCount(summary.pages, lang)}
                peak={et.lanes.peak(formatTrafficCount(pagePath.max, lang), peakUnit)}
                count={series.length}
                hoverIdx={activeHoverIdx}
                onHover={setHoverIdx}
              />
              <HorizonLane
                label={et.lanes.errors}
                color="var(--danger)"
                fillOpacity={0.11}
                path={errPath}
                total={formatTrafficCount(totalErrors, lang)}
                totalClassName={totalErrors > 0 ? 'text-danger-fg' : undefined}
                peak={et.lanes.peak(formatTrafficCount(errPath.max, lang), peakUnit)}
                count={series.length}
                hoverIdx={activeHoverIdx}
                onHover={setHoverIdx}
              />
            </div>

            {/* Shared Clean Clock / Day Axis */}
            {tickIndices.length > 0 && (
              <div className="mt-1.5 grid grid-cols-[64px_minmax(0,1fr)_64px] gap-2 sm:grid-cols-[76px_minmax(0,1fr)_88px] sm:gap-3.5">
                <div />
                <div className="flex justify-between font-mono text-[11px] text-helper">
                  {tickIndices.map((idx, pos) => (
                    <span
                      key={idx}
                      className={pos > 0 && pos < tickIndices.length - 1 && pos % 2 === 1 ? 'hidden sm:inline' : undefined}
                    >
                      {formatTickLabel(series[idx]!.at, reportRange)}
                    </span>
                  ))}
                </div>
                <div />
              </div>
            )}

            {/* Status-Code Distribution Ribbon */}
            {statusTotal > 0 && (
              <div className="mt-4.5">
                <div
                  role="img"
                  aria-label={et.statusRibbonLabel}
                  className="flex h-1.5 w-full gap-0.5 overflow-hidden rounded-full bg-fill"
                >
                  {summary.status_2xx > 0 && (
                    <div
                      className="h-full opacity-90"
                      style={{ width: `${(summary.status_2xx / statusTotal) * 100}%`, background: 'var(--success)' }}
                    />
                  )}
                  {summary.status_3xx > 0 && (
                    <div
                      className="h-full opacity-85"
                      style={{ width: `${(summary.status_3xx / statusTotal) * 100}%`, background: 'var(--chart-1)' }}
                    />
                  )}
                  {summary.status_4xx > 0 && (
                    <div
                      className="h-full opacity-90"
                      style={{ width: `${(summary.status_4xx / statusTotal) * 100}%`, background: 'var(--warning)' }}
                    />
                  )}
                  {summary.status_5xx > 0 && (
                    <div
                      className="h-full opacity-95"
                      style={{ width: `${(summary.status_5xx / statusTotal) * 100}%`, background: 'var(--danger)' }}
                    />
                  )}
                </div>
                <div className="mt-2.5 flex flex-wrap items-center justify-between gap-x-6 gap-y-1.5 font-desc text-xs tabular-nums text-description">
                  <div className="flex flex-wrap items-center gap-x-4.5 gap-y-1.5">
                    <StatusLegendItem dot="var(--success)" label="2xx" count={formatTrafficCount(summary.status_2xx, lang)} pct={formatShare(summary.status_2xx, statusTotal)} />
                    <StatusLegendItem dot="var(--chart-1)" label="3xx" count={formatTrafficCount(summary.status_3xx, lang)} pct={formatShare(summary.status_3xx, statusTotal)} />
                    <StatusLegendItem dot="var(--warning)" label="4xx" count={formatTrafficCount(summary.status_4xx, lang)} pct={formatShare(summary.status_4xx, statusTotal)} />
                    <StatusLegendItem dot="var(--danger)" label="5xx" count={formatTrafficCount(summary.status_5xx, lang)} pct={formatShare(summary.status_5xx, statusTotal)} />
                  </div>
                  {classPills.length > 0 && (
                    <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-helper">
                      {classPills.map((c) => (
                        <span key={c.key} className="inline-flex items-center gap-1">
                          <span>{c.label}</span>
                          <span className="font-mono text-description">{formatTrafficCount(c.value, lang)}</span>
                        </span>
                      ))}
                    </div>
                  )}
                </div>
              </div>
            )}
          </section>

          {/* 2×2 Borderless Flush Breakdowns */}
          <section className="grid grid-cols-1 gap-x-10 gap-y-8 pt-4 md:grid-cols-2">
            {/* 1. Top Pages */}
            <div className="min-w-0">
              <div className="mb-2 flex h-8 items-center justify-between">
                <h2 className="text-sm font-medium text-title">{et.cards.topPages}</h2>
                <span className="font-desc text-xs text-helper">{et.cards.topPagesCol}</span>
              </div>
              {shownPages.length === 0 && pagesOther === 0 ? (
                <p className="py-3 font-desc text-xs text-helper">{et.cards.empty}</p>
              ) : (
                <ul className="flex flex-col gap-1">
                  {shownPages.map((row) => (
                    <li key={row.key} className="relative flex h-9 items-center justify-between gap-3 overflow-hidden rounded-md px-2.5">
                      <span
                        aria-hidden
                        className="pointer-events-none absolute inset-y-0 left-0 rounded-md bg-fill"
                        style={{ width: `${maxPage > 0 ? Math.max(3, (row.count / maxPage) * 100) : 0}%` }}
                      />
                      <span className="relative min-w-0 truncate font-mono text-[12.5px] text-title" title={row.key}>
                        {row.key}
                      </span>
                      <span className="relative flex shrink-0 items-center gap-2.5 tabular-nums">
                        <span className="font-mono text-xs font-medium text-title">{formatTrafficCount(row.count, lang)}</span>
                        <span className="min-w-10 text-right font-mono text-xs text-description">
                          {formatShare(row.count, totalPageBreakdown)}
                        </span>
                      </span>
                    </li>
                  ))}
                  {pagesOther > 0 && (
                    <li className="relative flex h-9 items-center justify-between gap-3 overflow-hidden rounded-md px-2.5">
                      <span
                        aria-hidden
                        className="pointer-events-none absolute inset-y-0 left-0 rounded-md bg-fill-weak"
                        style={{ width: `${maxPage > 0 ? Math.max(3, (pagesOther / maxPage) * 100) : 0}%` }}
                      />
                      <span className="relative min-w-0 truncate text-[13px] text-description">{et.cards.other}</span>
                      <span className="relative flex shrink-0 items-center gap-2.5 tabular-nums">
                        <span className="font-mono text-xs font-medium text-description">{formatTrafficCount(pagesOther, lang)}</span>
                        <span className="min-w-10 text-right font-mono text-xs text-helper">
                          {formatShare(pagesOther, totalPageBreakdown)}
                        </span>
                      </span>
                    </li>
                  )}
                </ul>
              )}
            </div>

            {/* 2. Broken Links (404) with One-Click Edge Redirect */}
            <div className="min-w-0">
              <div className="mb-2 flex h-8 items-center justify-between">
                <h2 className="inline-flex items-center gap-2 text-sm font-medium text-title">
                  {et.cards.brokenLinks}
                  <span className="rounded-full bg-fill px-1.5 py-0.5 font-mono text-[11px] text-description">404</span>
                </h2>
                <div className="flex items-center gap-2">
                  <span className="font-desc text-xs text-helper">{et.cards.brokenLinksCol}</span>
                  {canEdit && (
                    <button
                      type="button"
                      onClick={() => setModal({ sourcePath: '', targetUrl: '', statusCode: 301 })}
                      className="inline-flex h-6 items-center gap-1 rounded-md border border-border bg-surface px-2 text-[11px] font-medium text-subtitle transition-colors hover:border-description hover:text-title"
                    >
                      <Plus aria-hidden className="size-3" />
                      {et.redirects.add}
                    </button>
                  )}
                </div>
              </div>
              {shownBroken.length === 0 && brokenOther === 0 ? (
                <p className="py-3 font-desc text-xs text-helper">{et.cards.brokenEmpty}</p>
              ) : (
                <ul className="flex flex-col gap-1">
                  {shownBroken.map((row) => {
                    const red = row.redirect
                    const widthPct = maxBroken > 0 ? Math.max(4, (row.count / maxBroken) * 100) : 0
                    return (
                      <li key={row.path} className="relative flex h-9 items-center justify-between gap-2.5 overflow-hidden rounded-md px-2.5">
                        <span
                          aria-hidden
                          className={cn(
                            'pointer-events-none absolute inset-y-0 left-0 rounded-md',
                            red
                              ? 'bg-fill'
                              : 'bg-[color-mix(in_oklab,var(--danger)_11%,transparent)] dark:bg-[color-mix(in_oklab,var(--danger)_16%,transparent)]',
                          )}
                          style={{ width: `${widthPct}%` }}
                        />
                        <span className="relative min-w-0 truncate font-mono text-[12.5px] text-title" title={row.path}>
                          {row.path}
                        </span>
                        <span className="relative flex shrink-0 items-center gap-2 tabular-nums">
                          <span className="font-mono text-xs font-medium text-title">{formatTrafficCount(row.count, lang)}</span>
                          {red ? (
                            canEdit ? (
                              <button
                                type="button"
                                onClick={() => openRedirectFor(row.path, red)}
                                className="max-w-[140px] truncate rounded-[5px] bg-success-bg px-1.5 py-0.5 font-mono text-[11px] text-success-fg transition-opacity hover:opacity-85"
                                title={`${red.status_code} → ${red.target_url}`}
                              >
                                {red.status_code} → {red.target_url}
                              </button>
                            ) : (
                              <span
                                className="max-w-[140px] truncate rounded-[5px] bg-success-bg px-1.5 py-0.5 font-mono text-[11px] text-success-fg"
                                title={`${red.status_code} → ${red.target_url}`}
                              >
                                {red.status_code} → {red.target_url}
                              </span>
                            )
                          ) : canEdit ? (
                            <button
                              type="button"
                              onClick={() => openRedirectFor(row.path)}
                              className="h-6 whitespace-nowrap rounded-md border border-border bg-surface px-2 text-[11.5px] font-medium text-subtitle transition-colors hover:border-description hover:text-title"
                            >
                              {et.redirects.add}
                            </button>
                          ) : null}
                        </span>
                      </li>
                    )
                  })}
                  {brokenOther > 0 && (
                    <li className="relative flex h-9 items-center justify-between gap-2.5 overflow-hidden rounded-md px-2.5">
                      <span
                        aria-hidden
                        className="pointer-events-none absolute inset-y-0 left-0 rounded-md bg-fill-weak"
                        style={{ width: `${maxBroken > 0 ? Math.max(4, (brokenOther / maxBroken) * 100) : 0}%` }}
                      />
                      <span className="relative min-w-0 truncate text-[13px] text-description">{et.cards.other}</span>
                      <span className="relative font-mono text-xs font-medium tabular-nums text-description">
                        {formatTrafficCount(brokenOther, lang)}
                      </span>
                    </li>
                  )}
                </ul>
              )}
            </div>

            {/* 3. Top Referrers */}
            <div className="min-w-0">
              <div className="mb-2 flex h-8 items-center justify-between gap-2">
                <div className="flex min-w-0 items-center gap-2">
                  <h2 className="truncate text-sm font-medium text-title">{et.cards.topReferrers}</h2>
                  <span className="hidden shrink-0 whitespace-nowrap rounded-full bg-fill px-1.5 py-0.5 font-mono text-[11px] font-medium text-subtitle lg:inline-flex">
                    HTTP Referer
                  </span>
                </div>
                <span className="shrink-0 font-desc text-xs text-helper">{et.cards.topReferrersCol}</span>
              </div>
              {shownRefs.length === 0 && refsOther === 0 ? (
                <div className="py-3">
                  <p className="font-desc text-xs text-helper">{et.cards.empty}</p>
                  <p className="mt-1 font-desc text-xs text-description">{et.cards.topReferrersHint}</p>
                </div>
              ) : (
                <>
                  <ul className="flex flex-col gap-1">
                    {shownRefs.map((row) => {
                      const isDirect = row.key === '(direct)'
                      return (
                        <li key={row.key} className="relative flex h-9 items-center justify-between gap-3 overflow-hidden rounded-md px-2.5">
                          <span
                            aria-hidden
                            className="pointer-events-none absolute inset-y-0 left-0 rounded-md bg-fill"
                            style={{ width: `${maxRef > 0 ? Math.max(3, (row.count / maxRef) * 100) : 0}%` }}
                          />
                          <span
                            className={cn('relative min-w-0 truncate text-title', isDirect ? 'text-[13px]' : 'font-mono text-[12.5px]')}
                            title={isDirect ? et.cards.direct : row.key}
                          >
                            {isDirect ? et.cards.direct : row.key}
                          </span>
                          <span className="relative flex shrink-0 items-center gap-2.5 tabular-nums">
                            <span className="font-mono text-xs font-medium text-title">{formatTrafficCount(row.count, lang)}</span>
                            <span className="min-w-10 text-right font-mono text-xs text-description">
                              {formatShare(row.count, totalRefBreakdown)}
                            </span>
                          </span>
                        </li>
                      )
                    })}
                    {refsOther > 0 && (
                      <li className="relative flex h-9 items-center justify-between gap-3 overflow-hidden rounded-md px-2.5">
                        <span
                          aria-hidden
                          className="pointer-events-none absolute inset-y-0 left-0 rounded-md bg-fill-weak"
                          style={{ width: `${maxRef > 0 ? Math.max(3, (refsOther / maxRef) * 100) : 0}%` }}
                        />
                        <span className="relative min-w-0 truncate text-[13px] text-description">{et.cards.other}</span>
                        <span className="relative flex shrink-0 items-center gap-2.5 tabular-nums">
                          <span className="font-mono text-xs font-medium text-description">{formatTrafficCount(refsOther, lang)}</span>
                          <span className="min-w-10 text-right font-mono text-xs text-helper">
                            {formatShare(refsOther, totalRefBreakdown)}
                          </span>
                        </span>
                      </li>
                    )}
                  </ul>
                  <p className="mt-2 font-desc text-xs text-description">{et.cards.topReferrersHint}</p>
                </>
              )}
            </div>

            {/* 4. Status Codes */}
            <div className="min-w-0">
              <div className="mb-2 flex h-8 items-center justify-between">
                <h2 className="text-sm font-medium text-title">{et.cards.statusCodes}</h2>
                <span className="font-desc text-xs text-helper">{et.cards.statusCodesCol}</span>
              </div>
              {shownCodes.length === 0 && codesOther === 0 ? (
                <p className="py-3 font-desc text-xs text-helper">{et.cards.empty}</p>
              ) : (
                <ul className="flex flex-col gap-1">
                  {shownCodes.map((row) => {
                    const is5xx = row.key.startsWith('5')
                    return (
                      <li key={row.key} className="relative flex h-9 items-center justify-between gap-3 overflow-hidden rounded-md px-2.5">
                        <span
                          aria-hidden
                          className={cn(
                            'pointer-events-none absolute inset-y-0 left-0 rounded-md',
                            is5xx
                              ? 'bg-[color-mix(in_oklab,var(--danger)_11%,transparent)] dark:bg-[color-mix(in_oklab,var(--danger)_16%,transparent)]'
                              : 'bg-fill',
                          )}
                          style={{ width: `${maxCode > 0 ? Math.max(2, (row.count / maxCode) * 100) : 0}%` }}
                        />
                        <span className="relative inline-flex min-w-0 items-center gap-2 truncate font-mono text-[12.5px] text-title">
                          <span className="size-[7px] shrink-0 rounded-full" style={{ background: statusDotColor(row.key) }} />
                          <span className="truncate">{statusDisplayLabel(row.key)}</span>
                        </span>
                        <span className="relative flex shrink-0 items-center gap-2.5 tabular-nums">
                          <span className="font-mono text-xs font-medium text-title">{formatTrafficCount(row.count, lang)}</span>
                          <span className="min-w-10 text-right font-mono text-xs text-description">
                            {formatShare(row.count, totalCodeBreakdown)}
                          </span>
                        </span>
                      </li>
                    )
                  })}
                  {codesOther > 0 && (
                    <li className="relative flex h-9 items-center justify-between gap-3 overflow-hidden rounded-md px-2.5">
                      <span
                        aria-hidden
                        className="pointer-events-none absolute inset-y-0 left-0 rounded-md bg-fill-weak"
                        style={{ width: `${maxCode > 0 ? Math.max(2, (codesOther / maxCode) * 100) : 0}%` }}
                      />
                      <span className="relative min-w-0 truncate text-[13px] text-description">{et.cards.other}</span>
                      <span className="relative flex shrink-0 items-center gap-2.5 tabular-nums">
                        <span className="font-mono text-xs font-medium text-description">{formatTrafficCount(codesOther, lang)}</span>
                        <span className="min-w-10 text-right font-mono text-xs text-helper">
                          {formatShare(codesOther, totalCodeBreakdown)}
                        </span>
                      </span>
                    </li>
                  )}
                </ul>
              )}
            </div>
          </section>
        </>
      )}

      {/* Collapsible Static Assets, Quarantined Probes, and Active Redirects */}
      {(hasAnyTraffic || redirects.length > 0) && (
        <section aria-label={et.accordions.label} className="mt-8 flex flex-col gap-2">
          {/* Static Assets */}
          {hasAnyTraffic && (
            <div className="rounded-lg bg-fill-weak/60 px-3.5 transition-colors hover:bg-fill-weak">
              <button
                type="button"
                aria-expanded={assetsOpen}
                aria-controls="edge-assets-panel"
                onClick={() => setAssetsOpen((v) => !v)}
                className="flex w-full items-center justify-between gap-3 py-2.5 text-left transition-colors hover:text-title"
              >
                <div className="flex min-w-0 flex-wrap items-baseline gap-x-2.5 gap-y-0.5">
                  <span className="text-[13.5px] font-medium text-title">{et.accordions.assetsTitle}</span>
                  <span className="font-desc text-[12.5px] tabular-nums text-description">
                    {et.accordions.assetsSummary(
                      formatTrafficCount(summary.asset_requests, lang),
                      formatTrafficBytes(summary.asset_bytes),
                    )}
                  </span>
                </div>
                <span className="inline-flex shrink-0 items-center gap-1 font-desc text-xs text-description">
                  {assetsOpen ? et.accordions.hide : et.accordions.show}
                  {assetsOpen ? <ChevronUp aria-hidden className="size-3.5" /> : <ChevronDown aria-hidden className="size-3.5" />}
                </span>
              </button>
              {assetsOpen && (
                <div id="edge-assets-panel" className="pb-3.5">
                  {shownAssets.length === 0 && assetsOtherReqs === 0 ? (
                    <p className="font-desc text-xs text-helper">{et.accordions.assetsEmpty}</p>
                  ) : (
                    <ul className="grid grid-cols-1 gap-1.5 md:grid-cols-2">
                      {shownAssets.map((a) => (
                        <li key={a.path} className="relative flex h-9 items-center justify-between gap-3 overflow-hidden rounded-md px-2.5">
                          <span
                            aria-hidden
                            className="pointer-events-none absolute inset-y-0 left-0 rounded-md bg-fill"
                            style={{ width: `${maxAsset > 0 ? Math.max(3, (a.requests / maxAsset) * 100) : 0}%` }}
                          />
                          <span className="relative min-w-0 truncate font-mono text-xs text-title" title={a.path}>
                            {a.path}
                          </span>
                          <span className="relative flex shrink-0 items-center gap-2.5 font-mono text-xs tabular-nums">
                            <span className="font-medium text-title">{formatTrafficCount(a.requests, lang)}</span>
                            <span className="text-description">{formatTrafficBytes(a.bytes)}</span>
                          </span>
                        </li>
                      ))}
                      {assetsOtherReqs > 0 && (
                        <li className="relative flex h-9 items-center justify-between gap-3 overflow-hidden rounded-md px-2.5">
                          <span
                            aria-hidden
                            className="pointer-events-none absolute inset-y-0 left-0 rounded-md bg-fill-weak"
                            style={{ width: `${maxAsset > 0 ? Math.max(3, (assetsOtherReqs / maxAsset) * 100) : 0}%` }}
                          />
                          <span className="relative min-w-0 truncate text-xs text-description">{et.cards.other}</span>
                          <span className="relative flex shrink-0 items-center gap-2.5 font-mono text-xs tabular-nums">
                            <span className="font-medium text-description">{formatTrafficCount(assetsOtherReqs, lang)}</span>
                            <span className="text-helper">{formatTrafficBytes(assetsOtherBytes)}</span>
                          </span>
                        </li>
                      )}
                    </ul>
                  )}
                </div>
              )}
            </div>
          )}

          {/* Quarantined Probes & Scans */}
          {hasAnyTraffic && (
            <div className="rounded-lg bg-fill-weak/60 px-3.5 transition-colors hover:bg-fill-weak">
              <button
                type="button"
                aria-expanded={probesOpen}
                aria-controls="edge-probes-panel"
                onClick={() => setProbesOpen((v) => !v)}
                className="flex w-full items-center justify-between gap-3 py-2.5 text-left transition-colors hover:text-title"
              >
                <div className="flex min-w-0 flex-wrap items-baseline gap-x-2.5 gap-y-0.5">
                  <span className="text-[13.5px] font-medium text-title">{et.accordions.probesTitle}</span>
                  <span className="font-desc text-[12.5px] tabular-nums text-description">
                    {et.accordions.probesSummary(formatTrafficCount(summary.probe_requests, lang))}
                  </span>
                </div>
                <span className="inline-flex shrink-0 items-center gap-1 font-desc text-xs text-description">
                  {probesOpen ? et.accordions.hide : et.accordions.show}
                  {probesOpen ? <ChevronUp aria-hidden className="size-3.5" /> : <ChevronDown aria-hidden className="size-3.5" />}
                </span>
              </button>
              {probesOpen && (
                <div id="edge-probes-panel" className="pb-3.5">
                  {shownProbes.length === 0 && probesOther === 0 ? (
                    <p className="font-desc text-xs text-helper">{et.accordions.probesEmpty}</p>
                  ) : (
                    <ul className="grid grid-cols-1 gap-x-3 gap-y-1.5 sm:grid-cols-2 lg:grid-cols-3">
                      {shownProbes.map((p) => (
                        <li key={p.key} className="relative flex h-9 items-center justify-between gap-3 overflow-hidden rounded-md px-2.5">
                          <span
                            aria-hidden
                            className="pointer-events-none absolute inset-y-0 left-0 rounded-md bg-fill"
                            style={{ width: `${maxProbe > 0 ? Math.max(4, (p.count / maxProbe) * 100) : 0}%` }}
                          />
                          <span className="relative min-w-0 truncate font-mono text-xs text-title" title={p.key}>
                            {p.key}
                          </span>
                          <span className="relative shrink-0 font-mono text-xs font-medium tabular-nums text-title">
                            {formatTrafficCount(p.count, lang)}
                          </span>
                        </li>
                      ))}
                      {probesOther > 0 && (
                        <li className="relative flex h-9 items-center justify-between gap-3 overflow-hidden rounded-md px-2.5">
                          <span
                            aria-hidden
                            className="pointer-events-none absolute inset-y-0 left-0 rounded-md bg-fill-weak"
                            style={{ width: `${maxProbe > 0 ? Math.max(4, (probesOther / maxProbe) * 100) : 0}%` }}
                          />
                          <span className="relative min-w-0 truncate text-xs text-description">{et.cards.other}</span>
                          <span className="relative shrink-0 font-mono text-xs font-medium tabular-nums text-description">
                            {formatTrafficCount(probesOther, lang)}
                          </span>
                        </li>
                      )}
                    </ul>
                  )}
                </div>
              )}
            </div>
          )}

          {/* Active Edge Redirects (visible whenever >=1 redirect rule exists) */}
          {redirects.length > 0 && (
            <div className="rounded-lg bg-fill-weak/60 px-3.5 transition-colors hover:bg-fill-weak">
              <button
                type="button"
                aria-expanded={redirectsOpen}
                aria-controls="edge-redirects-panel"
                onClick={() => setRedirectsOpen((v) => !v)}
                className="flex w-full items-center justify-between gap-3 py-2.5 text-left transition-colors hover:text-title"
              >
                <div className="flex min-w-0 flex-wrap items-baseline gap-x-2.5 gap-y-0.5">
                  <span className="text-[13.5px] font-medium text-title">{et.redirects.sectionTitle}</span>
                  <span className="font-desc text-[12.5px] tabular-nums text-description">
                    {et.redirects.sectionSummary(redirects.length)}
                  </span>
                </div>
                <span className="inline-flex shrink-0 items-center gap-1 font-desc text-xs text-description">
                  {redirectsOpen ? et.accordions.hide : et.accordions.show}
                  {redirectsOpen ? <ChevronUp aria-hidden className="size-3.5" /> : <ChevronDown aria-hidden className="size-3.5" />}
                </span>
              </button>
              {redirectsOpen && (
                <div id="edge-redirects-panel" className="pb-3.5">
                  <ul className="flex flex-col gap-1.5">
                    {redirects.map((red) => (
                      <li key={red.id} className="flex flex-wrap items-center justify-between gap-2 rounded-md bg-fill-weak px-3 py-2">
                        <div className="flex min-w-0 max-w-full flex-wrap items-center gap-2 font-mono text-xs">
                          <span className="max-w-full truncate font-medium text-title" title={red.source_path}>
                            {red.source_path}
                          </span>
                          <span
                            className="max-w-full truncate rounded bg-success-bg px-1.5 py-0.5 text-[11px] text-success-fg"
                            title={`${red.status_code} → ${red.target_url}`}
                          >
                            {red.status_code} → {red.target_url}
                          </span>
                        </div>
                        {canEdit && (
                          <div className="flex shrink-0 items-center gap-1.5">
                            <Button size="sm" variant="ghost" onClick={() => openRedirectFor(red.source_path, red)}>
                              {et.redirects.edit}
                            </Button>
                            <Button
                              size="icon-sm"
                              variant="ghost"
                              aria-label={`${et.redirects.remove} ${red.source_path}`}
                              disabled={isMutating}
                              onClick={() => deleteRedirect.mutate(red)}
                            >
                              <Trash2 aria-hidden className="size-3.5 text-description" />
                            </Button>
                          </div>
                        )}
                      </li>
                    ))}
                  </ul>
                </div>
              )}
            </div>
          )}
        </section>
      )}

      {/* Privacy Footer */}
      <footer className="mt-4.5 flex flex-wrap items-center justify-between gap-2 font-desc text-xs text-helper">
        <span>{et.footer.privacy}</span>
        <span>{et.footer.scope}</span>
      </footer>

      {/* Edge Redirect Upsert / Delete Dialog */}
      <Dialog open={modal !== null} onOpenChange={(open) => { if (!open && !isMutating) setModal(null) }}>
        {modal && (
          <DialogContent
            title={modal.existingId ? et.redirects.editTitle : et.redirects.title}
            description={et.redirects.description}
            dismissible={!isMutating}
            footer={
              <div className="flex w-full items-center justify-between gap-2">
                <div>
                  {modal.existingId && (
                    <Button
                      variant="danger-ghost"
                      disabled={isMutating}
                      onClick={() => {
                        const existing = redirects.find((r) => r.id === modal.existingId)
                        if (existing) deleteRedirect.mutate(existing)
                      }}
                    >
                      <Trash2 aria-hidden className="size-3.5" />
                      {et.redirects.remove}
                    </Button>
                  )}
                </div>
                <div className="flex items-center gap-2">
                  <Button variant="secondary" onClick={() => setModal(null)} disabled={isMutating}>
                    {et.redirects.cancel}
                  </Button>
                  <Button
                    type="submit"
                    form="edge-redirect-form"
                    disabled={isMutating || !modal.sourcePath.trim() || !modal.targetUrl.trim()}
                  >
                    {et.redirects.save}
                  </Button>
                </div>
              </div>
            }
          >
            <form
              id="edge-redirect-form"
              className="flex flex-col gap-4"
              onSubmit={(e) => {
                e.preventDefault()
                submitRedirect()
              }}
            >
              <Field
                htmlFor="edge-redirect-source"
                label={et.redirects.sourceLabel}
                hint={et.redirects.sourceHint}
                error={modal.error && modal.error.toLowerCase().includes('source_path') ? modal.error : undefined}
              >
                <Input
                  id="edge-redirect-source"
                  value={modal.sourcePath}
                  onChange={(e) => setModal((cur) => (cur ? { ...cur, sourcePath: e.target.value, error: undefined } : cur))}
                  placeholder={et.redirects.sourcePlaceholder}
                  disabled={modal.lockSource || isMutating}
                  autoFocus={!modal.lockSource}
                  className="font-mono"
                />
              </Field>
              <Field
                htmlFor="edge-redirect-target"
                label={et.redirects.targetLabel}
                hint={et.redirects.targetHint}
                error={modal.error && !modal.error.toLowerCase().includes('source_path') ? modal.error : undefined}
              >
                <Input
                  id="edge-redirect-target"
                  value={modal.targetUrl}
                  onChange={(e) => setModal((cur) => (cur ? { ...cur, targetUrl: e.target.value, error: undefined } : cur))}
                  placeholder={et.redirects.targetPlaceholder}
                  disabled={isMutating}
                  autoFocus={Boolean(modal.lockSource)}
                  className="font-mono"
                />
              </Field>
              <Field htmlFor="edge-redirect-status" label={et.redirects.statusLabel}>
                <NativeSelect
                  id="edge-redirect-status"
                  value={String(modal.statusCode)}
                  disabled={isMutating}
                  onChange={(e) => setModal((cur) => (cur ? { ...cur, statusCode: Number(e.target.value), error: undefined } : cur))}
                >
                  <option value="301">{et.redirects.statusOptions[301]}</option>
                  <option value="302">{et.redirects.statusOptions[302]}</option>
                  <option value="307">{et.redirects.statusOptions[307]}</option>
                  <option value="308">{et.redirects.statusOptions[308]}</option>
                </NativeSelect>
              </Field>
            </form>
          </DialogContent>
        )}
      </Dialog>
    </div>
  )
}

function HorizonLane({
  label,
  color,
  fillOpacity,
  path,
  total,
  totalClassName,
  peak,
  count,
  hoverIdx,
  onHover,
}: {
  label: string
  color: string
  fillOpacity: number
  path: { line: string; area: string; max: number }
  total: string
  totalClassName?: string
  peak: string
  count: number
  hoverIdx: number | null
  onHover: (idx: number | null) => void
}) {
  const handleMove = (e: React.PointerEvent<SVGSVGElement>) => {
    if (count <= 0) return
    const rect = e.currentTarget.getBoundingClientRect()
    if (rect.width <= 0) return
    const ratio = Math.max(0, Math.min(1, (e.clientX - rect.left) / rect.width))
    const idx = count === 1 ? 0 : Math.round(ratio * (count - 1))
    onHover(idx)
  }

  const gradId = React.useId()
  const hasData = path.max > 0
  const validHover = hoverIdx !== null && hoverIdx >= 0 && hoverIdx < count ? hoverIdx : null
  const cursorX = validHover !== null ? (count > 1 ? (validHover / (count - 1)) * 800 : 400) : null

  return (
    <div className="grid grid-cols-[64px_minmax(0,1fr)_64px] items-center gap-2 sm:grid-cols-[76px_minmax(0,1fr)_88px] sm:gap-3.5">
      <div className={cn('flex min-w-0 items-center gap-1.5 font-desc text-xs', hasData ? 'text-subtitle' : 'text-helper')}>
        <span aria-hidden className={cn('size-[7px] shrink-0 rounded-full', !hasData && 'opacity-35')} style={{ background: color }} />
        <span className="truncate">{label}</span>
      </div>
      <svg
        role="img"
        aria-label={`${label}: ${total}, ${peak}`}
        className={cn('block w-full overflow-visible', hasData ? 'h-12' : 'h-7')}
        viewBox={hasData ? '0 0 800 48' : '0 0 800 28'}
        preserveAspectRatio="none"
        onPointerMove={handleMove}
      >
        {hasData ? (
          <>
            <defs>
              <linearGradient id={gradId} x1="0" y1="0" x2="0" y2="1">
                <stop offset="0%" stopColor={color} stopOpacity={Math.min(0.24, fillOpacity * 2)} />
                <stop offset="100%" stopColor={color} stopOpacity="0" />
              </linearGradient>
            </defs>
            {path.area && <path d={path.area} fill={`url(#${gradId})`} />}
            {path.line && (
              <path
                d={path.line}
                fill="none"
                stroke={color}
                strokeWidth="1.8"
                strokeLinecap="round"
                vectorEffect="non-scaling-stroke"
              />
            )}
          </>
        ) : (
          // Keep zero-value lanes visually calm instead of drawing bright full-width flat wires.
          <line
            x1="0"
            y1="14"
            x2="800"
            y2="14"
            stroke="var(--border-light)"
            strokeOpacity="0.45"
            strokeWidth="1"
            strokeDasharray="2 5"
            vectorEffect="non-scaling-stroke"
          />
        )}
        {cursorX !== null && (
          <line
            x1={cursorX}
            y1="0"
            x2={cursorX}
            y2={hasData ? '48' : '28'}
            stroke="var(--border)"
            strokeWidth="1"
            strokeDasharray="2 2"
            vectorEffect="non-scaling-stroke"
          />
        )}
      </svg>
      <div className="min-w-0 text-right tabular-nums">
        <span
          className={cn('block truncate font-mono text-[12.5px] font-medium', hasData ? 'text-title' : 'text-helper', totalClassName)}
          title={total}
        >
          {total}
        </span>
        {hasData && <span className="hidden truncate font-mono text-[10.5px] text-helper sm:block">{peak}</span>}
      </div>
    </div>
  )
}

function StatusLegendItem({ dot, label, count, pct }: { dot: string; label: string; count: string; pct: string }) {
  return (
    <span className="inline-flex items-center gap-1.5">
      <span className="size-[7px] shrink-0 rounded-full" style={{ background: dot }} />
      <span>{label}</span>
      <strong className="font-mono text-xs font-medium text-title">{count}</strong>
      <span>{pct}</span>
    </span>
  )
}

function EdgeTrafficSkeleton() {
  return (
    <div className="flex flex-col gap-7" aria-busy="true">
      <div className="grid grid-cols-2 gap-5 pb-2 pt-1 md:grid-cols-5">
        {Array.from({ length: 5 }, (_, i) => (
          <div key={i} className="space-y-2">
            <Skeleton className="h-3.5 w-16" />
            <Skeleton className="h-7 w-24" />
            <Skeleton className="h-3 w-20" />
          </div>
        ))}
      </div>
      <div className="space-y-3">
        <Skeleton className="h-12 w-full" />
        <Skeleton className="h-7 w-full" />
        <Skeleton className="h-7 w-full" />
        <Skeleton className="mt-2 h-2 w-full rounded-full" />
      </div>
      <div className="grid grid-cols-1 gap-8 pt-2 md:grid-cols-2">
        {Array.from({ length: 4 }, (_, i) => (
          <div key={i} className="space-y-2">
            <Skeleton className="h-5 w-28" />
            <Skeleton className="h-9 w-full rounded-md" />
            <Skeleton className="h-9 w-full rounded-md" />
            <Skeleton className="h-9 w-full rounded-md" />
          </div>
        ))}
      </div>
    </div>
  )
}

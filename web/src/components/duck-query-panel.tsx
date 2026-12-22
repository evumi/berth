import * as React from 'react'
import { useMutation } from '@tanstack/react-query'
import { ChevronDown, ChevronUp, Cpu, Play } from 'lucide-react'
import { api } from '@/lib/api'
import type {
  ColdArchiveDataset,
  DuckQueryMode,
  DuckQueryResult,
} from '@/lib/types'
import { fmtBytes } from '@/lib/utils'
import { useLang, useT } from '@/i18n'
import { useTelemetryText } from '@/i18n/telemetry'
import { toastError } from './toast-error'
import { Badge, Chip } from './ui/badge'
import { Button } from './ui/button'
import { DatePicker } from './ui/date-picker'
import { Callout } from './ui/feedback'
import { Checkbox, Input, NativeSelect } from './ui/input'

const GROUP_BY_OPTIONS: Record<ColdArchiveDataset, readonly string[]> = {
  'edge-events': ['route_key', 'path', 'host', 'status', 'method', 'traffic_class', 'referrer_host', 'node_id', 'service_id'],
  'waf-events': ['action', 'host', 'method', 'service_id', 'project_id'],
  'otel-traces': ['http_route', 'http_method', 'http_status', 'status', 'root_span_name', 'error_type', 'service_id'],
}

const MODES: readonly DuckQueryMode[] = ['summary', 'breakdown', 'timeseries', 'rows']

function asNum(v: unknown): number {
  if (typeof v === 'number' && Number.isFinite(v)) return v
  if (typeof v === 'string' && v.trim() !== '') {
    const n = Number(v)
    if (Number.isFinite(n)) return n
  }
  return 0
}

function asStr(v: unknown): string {
  if (typeof v === 'string') return v
  if (typeof v === 'number' || typeof v === 'boolean') return String(v)
  return ''
}

function fmtBucketNS(raw: unknown, bucketSec?: number): string {
  const ns = asNum(raw)
  if (ns <= 0) return '—'
  const d = new Date(ns / 1e6)
  if (Number.isNaN(d.getTime())) return '—'
  if (bucketSec && bucketSec >= 86400) return d.toISOString().slice(0, 10)
  return d.toISOString().slice(0, 16).replace('T', ' ')
}

function isoDateDaysAgo(daysAgo: number): string {
  return new Date(Date.now() - daysAgo * 86_400_000).toISOString().slice(0, 10)
}

function SummaryGrid({ dataset, row }: { dataset: ColdArchiveDataset; row: Record<string, unknown> }) {
  const m = useTelemetryText().explorerMetrics
  const items: { label: string; value: string; tone?: 'danger' | 'ok' }[] =
    dataset === 'edge-events'
      ? [
          { label: m.totalRequests, value: asNum(row.total_requests).toLocaleString() },
          { label: m.uniqueVisitors, value: asNum(row.unique_visitors).toLocaleString() },
          { label: m.bandwidth, value: fmtBytes(asNum(row.total_bytes)) },
          { label: m.status23, value: `${asNum(row.status_2xx).toLocaleString()} / ${asNum(row.status_3xx).toLocaleString()}`, tone: 'ok' },
          { label: m.status45, value: `${asNum(row.status_4xx).toLocaleString()} / ${asNum(row.status_5xx).toLocaleString()}`, tone: asNum(row.status_5xx) > 0 ? 'danger' : undefined },
          { label: m.latencyPct, value: `${asNum(row.p50_duration_ms)} / ${asNum(row.p95_duration_ms)} / ${asNum(row.p99_duration_ms)} ms` },
        ]
      : dataset === 'waf-events'
        ? [
            { label: m.events, value: asNum(row.total_events).toLocaleString() },
            { label: m.totalHits, value: asNum(row.total_hits).toLocaleString() },
            { label: m.blocked, value: asNum(row.blocked_events).toLocaleString(), tone: asNum(row.blocked_events) > 0 ? 'danger' : undefined },
            { label: m.logged, value: asNum(row.observed_events).toLocaleString() },
            { label: m.uniqueHosts, value: asNum(row.unique_hosts).toLocaleString() },
          ]
        : [
            { label: m.traces, value: asNum(row.total_traces).toLocaleString() },
            { label: m.errorTraces, value: asNum(row.error_traces).toLocaleString(), tone: asNum(row.error_traces) > 0 ? 'danger' : undefined },
            { label: m.totalSpans, value: asNum(row.total_spans).toLocaleString() },
            { label: m.avgLatency, value: `${asNum(row.avg_duration_ms)} ms` },
            { label: m.latencyPct, value: `${asNum(row.p50_duration_ms)} / ${asNum(row.p95_duration_ms)} / ${asNum(row.p99_duration_ms)} ms` },
          ]

  return (
    <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-3">
      {items.map((it) => (
        <div
          key={it.label}
          className="flex flex-col gap-1 rounded-lg border border-border-light bg-surface-medium/50 px-3.5 py-2.5"
        >
          <span className="font-desc text-xs text-description">{it.label}</span>
          <span
            className={`font-mono text-base font-semibold tabular-nums ${
              it.tone === 'danger' ? 'text-danger-fg' : 'text-title'
            }`}
          >
            {it.value}
          </span>
        </div>
      ))}
    </div>
  )
}

function BreakdownTable({ dataset, rows }: { dataset: ColdArchiveDataset; rows: Record<string, unknown>[] }) {
  const m = useTelemetryText().explorerMetrics
  const primaryKey = dataset === 'edge-events' ? 'requests' : dataset === 'waf-events' ? 'hits' : 'traces'
  const primaryLabel = dataset === 'edge-events' ? m.colRequests : dataset === 'waf-events' ? m.colHits : m.colTraces
  const maxVal = Math.max(1, ...rows.map((r) => asNum(r[primaryKey])))

  return (
    <div className="overflow-x-auto">
      <table className="w-full text-sm tabular-nums">
        <thead>
          <tr className="border-b border-border-light text-left font-desc text-xs text-description">
            <th className="pb-2 pr-4 font-normal">{m.colGroup}</th>
            <th className="pb-2 pr-4 text-right font-normal">{primaryLabel}</th>
            {dataset === 'edge-events' && <th className="pb-2 pr-4 text-right font-normal">{m.colUV}</th>}
            {dataset === 'edge-events' && <th className="pb-2 pr-4 text-right font-normal">{m.colBytes}</th>}
            <th className="pb-2 pr-4 text-right font-normal">{dataset === 'waf-events' ? m.colBlocked : m.colErrors}</th>
            {dataset !== 'waf-events' && <th className="pb-2 text-right font-normal">{m.colP95}</th>}
          </tr>
        </thead>
        <tbody className="divide-y divide-border-light">
          {rows.map((r, idx) => {
            const val = asNum(r[primaryKey])
            const pct = Math.max(2, Math.round((val / maxVal) * 100))
            const errCount = asNum(dataset === 'waf-events' ? r.blocked : r.errors)
            return (
              <tr key={`${asStr(r.group_key)}-${idx}`}>
                <td className="py-2 pr-4">
                  <div className="flex flex-col gap-1">
                    <span className="max-w-sm truncate font-mono text-xs text-title">{asStr(r.group_key) || '—'}</span>
                    <div className="h-1 w-full max-w-xs overflow-hidden rounded-full bg-fill-weak">
                      <div className="h-full rounded-full bg-primary/70" style={{ width: `${pct}%` }} />
                    </div>
                  </div>
                </td>
                <td className="py-2 pr-4 text-right font-mono text-xs">{val.toLocaleString()}</td>
                {dataset === 'edge-events' && (
                  <td className="py-2 pr-4 text-right font-mono text-xs text-description">
                    {asNum(r.unique_visitors).toLocaleString()}
                  </td>
                )}
                {dataset === 'edge-events' && (
                  <td className="py-2 pr-4 text-right font-mono text-xs text-description">{fmtBytes(asNum(r.bytes))}</td>
                )}
                <td className={`py-2 pr-4 text-right font-mono text-xs ${errCount > 0 ? 'text-danger-fg' : 'text-description'}`}>
                  {errCount.toLocaleString()}
                </td>
                {dataset !== 'waf-events' && (
                  <td className="py-2 text-right font-mono text-xs text-description">{asNum(r.p95_duration_ms)} ms</td>
                )}
              </tr>
            )
          })}
        </tbody>
      </table>
    </div>
  )
}

function TimeseriesTable({
  dataset,
  rows,
  bucketSec,
}: {
  dataset: ColdArchiveDataset
  rows: Record<string, unknown>[]
  bucketSec?: number
}) {
  const m = useTelemetryText().explorerMetrics
  const primaryKey = dataset === 'edge-events' ? 'requests' : dataset === 'waf-events' ? 'hits' : 'traces'
  const primaryLabel = dataset === 'edge-events' ? m.colRequests : dataset === 'waf-events' ? m.colHits : m.colTraces
  const maxVal = Math.max(1, ...rows.map((r) => asNum(r[primaryKey])))

  return (
    <div className="max-h-72 overflow-auto">
      <table className="w-full text-sm tabular-nums">
        <thead>
          <tr className="border-b border-border-light text-left font-desc text-xs text-description">
            <th className="pb-2 pr-4 font-normal">{m.colBucket}</th>
            <th className="pb-2 pr-4 font-normal">{m.colVolume}</th>
            <th className="pb-2 pr-4 text-right font-normal">{primaryLabel}</th>
            {dataset === 'edge-events' && <th className="pb-2 pr-4 text-right font-normal">{m.colUV}</th>}
            <th className="pb-2 pr-4 text-right font-normal">{dataset === 'waf-events' ? m.colBlocked : m.colErrors}</th>
            {dataset !== 'waf-events' && <th className="pb-2 text-right font-normal">{m.colP95}</th>}
          </tr>
        </thead>
        <tbody className="divide-y divide-border-light">
          {rows.map((r, idx) => {
            const val = asNum(r[primaryKey])
            const pct = Math.max(2, Math.round((val / maxVal) * 100))
            const errCount = asNum(dataset === 'waf-events' ? r.blocked : r.errors)
            return (
              <tr key={`${asStr(r.bucket_ns)}-${idx}`}>
                <td className="py-1.5 pr-4 font-mono text-xs text-title">{fmtBucketNS(r.bucket_ns, bucketSec)}</td>
                <td className="w-40 py-1.5 pr-4">
                  <div className="h-2 w-full overflow-hidden rounded-full bg-fill-weak">
                    <div className="h-full rounded-full bg-primary/75" style={{ width: `${pct}%` }} />
                  </div>
                </td>
                <td className="py-1.5 pr-4 text-right font-mono text-xs">{val.toLocaleString()}</td>
                {dataset === 'edge-events' && (
                  <td className="py-1.5 pr-4 text-right font-mono text-xs text-description">
                    {asNum(r.unique_visitors).toLocaleString()}
                  </td>
                )}
                <td className={`py-1.5 pr-4 text-right font-mono text-xs ${errCount > 0 ? 'text-danger-fg' : 'text-description'}`}>
                  {errCount.toLocaleString()}
                </td>
                {dataset !== 'waf-events' && (
                  <td className="py-1.5 text-right font-mono text-xs text-description">{asNum(r.p95_duration_ms)} ms</td>
                )}
              </tr>
            )
          })}
        </tbody>
      </table>
    </div>
  )
}

function RawRowsList({ dataset, rows }: { dataset: ColdArchiveDataset; rows: Record<string, unknown>[] }) {
  const t = useTelemetryText()
  const [openIdx, setOpenIdx] = React.useState<number | null>(null)

  return (
    <ul className="max-h-72 divide-y divide-border-light overflow-auto rounded-lg border border-border-light bg-surface-medium/40 px-3 py-1.5">
      {rows.map((r, idx) => {
        const expanded = openIdx === idx
        const statusNum = dataset === 'otel-traces' ? asNum(r.http_status) : asNum(r.status)
        const tsNS = dataset === 'otel-traces' ? r.started_at_ns : r.at_ns
        const title =
          dataset === 'edge-events'
            ? `${asStr(r.method)} ${asStr(r.path)}`
            : dataset === 'waf-events'
              ? `${asStr(r.method)} ${asStr(r.host)}`
              : asStr(r.root_span_name) || `${asStr(r.http_method)} ${asStr(r.http_route)}`
        const durUs = asNum(r.duration_us)
        return (
          <li key={idx} className="flex flex-col gap-2 py-2">
            <div className="flex items-center justify-between gap-2 text-xs">
              <div className="flex min-w-0 flex-wrap items-center gap-2">
                <span className="font-mono text-helper">{fmtBucketNS(tsNS)}</span>
                {dataset === 'waf-events' ? (
                  <Badge tone={asStr(r.action) === 'block' ? 'danger' : 'outline'}>{asStr(r.action)}</Badge>
                ) : (
                  statusNum > 0 && (
                    <Badge tone={statusNum >= 500 ? 'danger' : statusNum >= 400 ? 'warn' : 'ok'}>{statusNum}</Badge>
                  )
                )}
                <span className="truncate font-mono font-medium text-title">{title}</span>
                {durUs > 0 && (
                  <span className="font-mono tabular-nums text-description">{(durUs / 1000).toFixed(1)} ms</span>
                )}
                {asStr(r.request_id) && <span className="truncate font-mono text-helper">{asStr(r.request_id)}</span>}
              </div>
              <Button
                type="button"
                size="sm"
                variant="ghost"
                onClick={() => setOpenIdx(expanded ? null : idx)}
              >
                {expanded ? <ChevronUp className="size-3.5" /> : <ChevronDown className="size-3.5" />}
                {expanded ? t.coldHideDetails : t.coldShowDetails}
              </Button>
            </div>
            {expanded && (
              <pre className="max-h-48 overflow-auto rounded bg-surface p-2 font-mono text-xs text-body">
                {JSON.stringify(r, null, 2)}
              </pre>
            )}
          </li>
        )
      })}
    </ul>
  )
}

export function DuckQueryPanel({
  org,
  dataset,
  serviceId,
  projectId,
  defaultFrom,
  defaultTo,
}: {
  org: string
  dataset: ColdArchiveDataset
  serviceId?: string
  projectId?: string
  defaultFrom?: string
  defaultTo?: string
}) {
  const T = useT()
  const lang = useLang()
  const t = useTelemetryText()
  const idPrefix = React.useId()
  const groupOpts = GROUP_BY_OPTIONS[dataset]

  const [mode, setMode] = React.useState<DuckQueryMode>('summary')
  const [fromDay, setFromDay] = React.useState(defaultFrom || isoDateDaysAgo(7))
  const [toDay, setToDay] = React.useState(defaultTo || isoDateDaysAgo(0))
  const [groupBy, setGroupBy] = React.useState<string>(groupOpts[0]!)
  const [bucket, setBucket] = React.useState<'auto' | '1m' | '5m' | '1h' | '1d'>('auto')
  const [host, setHost] = React.useState('')
  const [pathPrefix, setPathPrefix] = React.useState('')
  const [statusClass, setStatusClass] = React.useState<'' | '2xx' | '3xx' | '4xx' | '5xx'>('')
  const [onlyErrors, setOnlyErrors] = React.useState(false)
  const [result, setResult] = React.useState<DuckQueryResult | null>(null)
  const [queryError, setQueryError] = React.useState<string | null>(null)

  const scopeKey = `${org}:${dataset}:${serviceId ?? ''}:${projectId ?? ''}`
  const scopeRef = React.useRef(scopeKey)
  scopeRef.current = scopeKey

  React.useEffect(() => {
    setGroupBy(GROUP_BY_OPTIONS[dataset][0]!)
    setResult(null)
    setQueryError(null)
  }, [org, dataset, serviceId, projectId])

  const run = useMutation({
    mutationFn: async (reqScope: string) => {
      const data = await api.queryOrgTelemetry(org, {
        dataset,
        mode,
        from: fromDay,
        to: toDay,
        service_id: serviceId || undefined,
        project_id: projectId || undefined,
        group_by: mode === 'breakdown' ? groupBy : undefined,
        bucket: mode === 'timeseries' ? bucket : undefined,
        filters: {
          ...(host.trim() ? { host: host.trim() } : {}),
          ...(pathPrefix.trim() ? { path_prefix: pathPrefix.trim() } : {}),
          ...(statusClass ? { status_class: statusClass } : {}),
          ...(onlyErrors ? { only_errors: true } : {}),
        },
        limit: mode === 'timeseries' ? 1200 : mode === 'rows' ? 50 : 25,
      })
      return { reqScope, data }
    },
    onSuccess: ({ reqScope, data }) => {
      if (reqScope !== scopeRef.current) return
      setQueryError(null)
      setResult(data)
    },
    onError: (e: unknown, reqScope: string) => {
      if (reqScope !== scopeRef.current) return
      const msg = e instanceof Error ? e.message : String(e)
      setQueryError(msg)
      toastError(T, e)
    },
  })

  return (
    <div
      className="flex flex-col gap-3.5 rounded-xl border border-border-light bg-fill-weak/35 p-4"
      data-testid={`duck-query-${dataset}`}
    >
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex items-center gap-2">
          <Cpu className="size-4 text-primary" />
          <span className="text-sm font-medium text-title">{t.explorerTitle}</span>
        </div>
        <div className="flex flex-wrap items-center gap-1.5">
          {([7, 30, 90, 365] as const).map((days) => (
            <Button
              key={days}
              type="button"
              size="sm"
              variant="ghost"
              onClick={() => {
                setFromDay(isoDateDaysAgo(days))
                setToDay(isoDateDaysAgo(0))
              }}
            >
              {days === 365 ? '1y' : `${days}d`}
            </Button>
          ))}
        </div>
      </div>

      <p className="font-desc text-xs text-description">{t.explorerDesc}</p>

      <div className="grid gap-2.5 sm:grid-cols-2 lg:grid-cols-4">
        <label className="flex flex-col gap-1 text-xs text-description">
          <span>{t.explorerMode}</span>
          <NativeSelect
            aria-label={t.explorerMode}
            value={mode}
            onChange={(e) => setMode(e.target.value as DuckQueryMode)}
          >
            {MODES.map((m) => (
              <option key={m} value={m}>
                {t.explorerModes[m]}
              </option>
            ))}
          </NativeSelect>
        </label>

        <div className="flex flex-col gap-1 text-xs text-description">
          <label htmlFor={`${idPrefix}-from`}>{t.explorerFrom}</label>
          <DatePicker
            id={`${idPrefix}-from`}
            lang={lang}
            labels={T.common.datePicker}
            aria-label={t.explorerFrom}
            value={fromDay}
            max={toDay || undefined}
            onChange={setFromDay}
          />
        </div>

        <div className="flex flex-col gap-1 text-xs text-description">
          <label htmlFor={`${idPrefix}-to`}>{t.explorerTo}</label>
          <DatePicker
            id={`${idPrefix}-to`}
            lang={lang}
            labels={T.common.datePicker}
            aria-label={t.explorerTo}
            value={toDay}
            min={fromDay || undefined}
            onChange={setToDay}
          />
        </div>

        {mode === 'breakdown' ? (
          <label className="flex flex-col gap-1 text-xs text-description">
            <span>{t.explorerGroupBy}</span>
            <NativeSelect
              aria-label={t.explorerGroupBy}
              value={groupBy}
              onChange={(e) => setGroupBy(e.target.value)}
            >
              {groupOpts.map((g) => (
                <option key={g} value={g}>
                  {t.explorerGroupLabels[g] ?? g}
                </option>
              ))}
            </NativeSelect>
          </label>
        ) : mode === 'timeseries' ? (
          <label className="flex flex-col gap-1 text-xs text-description">
            <span>{t.explorerBucket}</span>
            <NativeSelect
              aria-label={t.explorerBucket}
              value={bucket}
              onChange={(e) => setBucket(e.target.value as 'auto' | '1m' | '5m' | '1h' | '1d')}
            >
              <option value="auto">auto</option>
              <option value="1m">1m</option>
              <option value="5m">5m</option>
              <option value="1h">1h</option>
              <option value="1d">1d</option>
            </NativeSelect>
          </label>
        ) : (
          <label className="flex flex-col gap-1 text-xs text-description">
            <span>{t.explorerStatusClass}</span>
            <NativeSelect
              aria-label={t.explorerStatusClass}
              disabled={dataset === 'waf-events'}
              value={statusClass}
              onChange={(e) => setStatusClass(e.target.value as '' | '2xx' | '3xx' | '4xx' | '5xx')}
            >
              <option value="">{t.explorerStatusAll}</option>
              <option value="2xx">2xx</option>
              <option value="3xx">3xx</option>
              <option value="4xx">4xx</option>
              <option value="5xx">5xx</option>
            </NativeSelect>
          </label>
        )}
      </div>

      <div className="flex flex-wrap items-center gap-2">
        {dataset !== 'otel-traces' && (
          <Input
            aria-label={t.explorerHost}
            placeholder={t.explorerHost}
            className="w-48 font-mono text-xs"
            value={host}
            onChange={(e) => setHost(e.target.value)}
          />
        )}
        {dataset !== 'waf-events' && (
          <Input
            aria-label={t.explorerPathPrefix}
            placeholder={`${t.explorerPathPrefix} (/api/…)`}
            className="min-w-44 flex-1 font-mono text-xs"
            value={pathPrefix}
            onChange={(e) => setPathPrefix(e.target.value)}
          />
        )}
        <label className="inline-flex cursor-pointer items-center gap-2 rounded-md border border-border-light bg-surface px-2.5 py-1.5 text-xs text-subtitle">
          <Checkbox
            checked={onlyErrors}
            onChange={(e) => setOnlyErrors(e.target.checked)}
          />
          {t.explorerOnlyErrors}
        </label>
        <Button
          type="button"
          size="sm"
          variant="primary"
          loading={run.isPending}
          onClick={() => run.mutate(scopeRef.current)}
        >
          <Play className="size-3.5" />
          {run.isPending ? t.explorerRunning : t.explorerRun}
        </Button>
      </div>

      {queryError && (
        <Callout tone="warn" title={t.explorerTitle}>
          {queryError}
        </Callout>
      )}

      {result && (
        <div className="flex flex-col gap-3 border-t border-border-light pt-3">
          <div className="flex flex-wrap items-center gap-2 text-xs">
            <Chip>{t.explorerPartitions(result.partitions_scanned)}</Chip>
            <Chip>{fmtBytes(result.bytes_scanned)}</Chip>
            <Chip>{t.explorerRowsScanned(result.rows_scanned)}</Chip>
            <Badge tone="ok">{t.explorerExecMs(result.execution_ms)}</Badge>
          </div>

          {result.rows.length === 0 ? (
            <p className="font-desc text-xs text-description">{t.explorerEmpty}</p>
          ) : result.mode === 'summary' ? (
            <SummaryGrid dataset={result.dataset} row={result.rows[0]!} />
          ) : result.mode === 'breakdown' ? (
            <BreakdownTable dataset={result.dataset} rows={result.rows} />
          ) : result.mode === 'timeseries' ? (
            <TimeseriesTable dataset={result.dataset} rows={result.rows} bucketSec={result.bucket_seconds} />
          ) : (
            <RawRowsList dataset={result.dataset} rows={result.rows} />
          )}

          {result.truncated && <p className="font-desc text-xs text-helper">{t.explorerTruncated}</p>}
        </div>
      )}
    </div>
  )
}

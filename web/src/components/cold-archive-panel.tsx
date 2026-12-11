import * as React from 'react'
import { useMutation, useQuery } from '@tanstack/react-query'
import { Archive, ChevronDown, ChevronUp, Download, Search } from 'lucide-react'
import { api } from '@/lib/api'
import { normalizeRole, type ColdArchivePartition } from '@/lib/types'
import { fmtBytes } from '@/lib/utils'
import { useT } from '@/i18n'
import { useTelemetryText } from '@/i18n/telemetry'
import { ErrorState } from './common'
import { SEC_BODY, SEC_HEAD } from './project-settings'
import { can, toastError, useOrgMembership } from './shell'
import { Badge, Chip } from './ui/badge'
import { Button } from './ui/button'
import { Card, CardBody, CardHeader } from './ui/card'
import { Input, NativeSelect } from './ui/input'

const PAGE_SIZE = 30

function partitionFilename(p: ColdArchivePartition): string {
  const stem = p.part.replace(/\.parquet(\.berth)?$/i, '')
  if (!stem || stem === 'part-0001') {
    return `${p.org_slug}-${p.dataset}-${p.day_utc}.parquet`
  }
  return `${p.org_slug}-${p.dataset}-${p.day_utc}-${stem}.parquet`
}

function strField(row: Record<string, unknown>, key: string): string {
  const v = row[key]
  return typeof v === 'string' ? v : typeof v === 'number' ? String(v) : ''
}

function numField(row: Record<string, unknown>, key: string): number | null {
  const v = row[key]
  return typeof v === 'number' && Number.isFinite(v) ? v : null
}

function LookupMatchRow({
  dataset,
  row,
  index,
}: {
  dataset: 'otel-traces' | 'waf-events'
  row: Record<string, unknown>
  index: number
}) {
  const t = useTelemetryText()
  const [expanded, setExpanded] = React.useState(false)

  const summary =
    dataset === 'otel-traces'
      ? (() => {
          const traceId = strField(row, 'trace_id')
          const rootSpan = strField(row, 'root_span_name')
          const method = strField(row, 'http_method')
          const route = strField(row, 'http_route')
          const title = rootSpan || [method, route].filter(Boolean).join(' ') || 'trace'
          const status = strField(row, 'status')
          const httpStatus = numField(row, 'http_status')
          const durUs = numField(row, 'duration_us')
          const durLabel = durUs !== null ? `${(durUs / 1000).toFixed(durUs >= 10_000 ? 0 : 1)} ms` : ''
          return (
            <div className="flex min-w-0 flex-wrap items-center gap-2 text-xs">
              {status && <Badge tone={status === 'error' ? 'danger' : 'ok'}>{status}</Badge>}
              <span className="truncate font-medium text-title">{title}</span>
              {httpStatus !== null && httpStatus > 0 && <Chip className="font-mono">{httpStatus}</Chip>}
              {durLabel && <span className="font-mono tabular-nums text-description">{durLabel}</span>}
              {traceId && <span className="truncate font-mono text-helper">{traceId}</span>}
            </div>
          )
        })()
      : (() => {
          const action = strField(row, 'action')
          const method = strField(row, 'method')
          const host = strField(row, 'host')
          const clientIP = strField(row, 'client_ip')
          const reqId = strField(row, 'request_id')
          return (
            <div className="flex min-w-0 flex-wrap items-center gap-2 text-xs">
              {action && <Badge tone={action === 'block' ? 'danger' : 'outline'}>{action}</Badge>}
              <span className="truncate font-medium text-title">
                {[method, host].filter(Boolean).join(' ') || `row #${index + 1}`}
              </span>
              {clientIP && <span className="font-mono text-description">{clientIP}</span>}
              {reqId && <span className="truncate font-mono text-helper">{reqId}</span>}
            </div>
          )
        })()

  return (
    <li className="flex flex-col gap-2 py-2 first:pt-0 last:pb-0">
      <div className="flex items-center justify-between gap-2">
        <div className="min-w-0 flex-1">{summary}</div>
        <Button
          type="button"
          size="sm"
          variant="ghost"
          onClick={() => setExpanded((v) => !v)}
          aria-expanded={expanded}
        >
          {expanded ? <ChevronUp className="size-3.5" /> : <ChevronDown className="size-3.5" />}
          {expanded ? t.coldHideDetails : t.coldShowDetails}
        </Button>
      </div>
      {expanded && (
        <pre className="max-h-48 overflow-auto rounded bg-surface p-2 font-mono text-xs text-body">
          {JSON.stringify(row, null, 2)}
        </pre>
      )}
    </li>
  )
}

export function ColdArchivePanel({
  org,
  dataset,
}: {
  org: string
  dataset: 'otel-traces' | 'waf-events'
}) {
  const T = useT()
  const t = useTelemetryText()
  const membership = useOrgMembership(org)
  const role = normalizeRole(membership?.role)
  // Cold archives are org-wide; project-scoped or unauthenticated members cannot access them.
  const canRead = Boolean(membership) && (role === 'owner' || membership?.access_scope !== 'selected_projects')
  const canExport = canRead && can(role, 'member')

  const query = useQuery({
    queryKey: ['org', org, 'telemetry-archives', dataset],
    queryFn: () => api.orgTelemetryArchives(org, dataset),
    enabled: canRead,
    refetchInterval: 60_000,
  })
  const parts = React.useMemo(
    () =>
      [...(query.data?.items ?? [])].sort(
        (a, b) => b.day_utc.localeCompare(a.day_utc) || a.part.localeCompare(b.part),
      ),
    [query.data?.items],
  )
  const uniqueDays = React.useMemo(
    () => Array.from(new Set(parts.map((p) => p.day_utc))),
    [parts],
  )
  const [selectedDay, setSelectedDay] = React.useState('')
  const activeDayRef = React.useRef('')
  activeDayRef.current = selectedDay
  const [searchId, setSearchId] = React.useState('')
  const [matches, setMatches] = React.useState<Record<string, unknown>[] | null>(null)
  const [visibleCount, setVisibleCount] = React.useState(PAGE_SIZE)

  React.useEffect(() => {
    if (uniqueDays.length === 0) {
      if (selectedDay) setSelectedDay('')
      return
    }
    if (!selectedDay || !uniqueDays.includes(selectedDay)) {
      setSelectedDay(uniqueDays[0]!)
      setMatches(null)
    }
  }, [uniqueDays, selectedDay])

  const download = useMutation({
    mutationFn: async (p: ColdArchivePartition) => {
      const blob = await api.downloadOrgTelemetryArchive(org, {
        dataset,
        day_utc: p.day_utc,
        part: p.part,
      })
      const url = URL.createObjectURL(blob)
      try {
        const a = document.createElement('a')
        a.href = url
        a.download = partitionFilename(p)
        document.body.appendChild(a)
        a.click()
        a.remove()
      } finally {
        window.setTimeout(() => URL.revokeObjectURL(url), 1000)
      }
    },
    onError: (e) => toastError(T, e),
  })

  const lookup = useMutation({
    mutationFn: async (targetDay: string) => {
      const id = searchId.trim()
      if (!targetDay || !id) return { dataset, day_utc: targetDay, items: [] }
      if (dataset === 'otel-traces') {
        const isHexTrace = /^[0-9a-f]{32}$/i.test(id)
        // For 32-hex inputs, send both trace_id and request_id so 32-hex request IDs also match.
        return api.lookupOrgTelemetryArchive(org, {
          dataset,
          day_utc: targetDay,
          ...(isHexTrace ? { trace_id: id, request_id: id } : { request_id: id }),
        })
      }
      return api.lookupOrgTelemetryArchive(org, { dataset, day_utc: targetDay, request_id: id })
    },
    onSuccess: (res, targetDay) => {
      if (targetDay !== activeDayRef.current) return
      setMatches(res.items ?? [])
    },
    onError: (e) => toastError(T, e),
  })

  if (!canRead) return null

  if (query.isError) {
    return (
      <Card data-testid={`cold-archive-${dataset}`}>
        <CardHeader className={SEC_HEAD} icon={<Archive />} title={t.coldArchiveTitle} description={t.coldArchiveDesc} />
        <CardBody className={SEC_BODY}>
          <ErrorState error={query.error} onRetry={() => query.refetch()} />
        </CardBody>
      </Card>
    )
  }

  if (parts.length === 0) return null

  const shownParts = parts.slice(0, visibleCount)
  const remaining = Math.max(0, parts.length - shownParts.length)

  return (
    <Card data-testid={`cold-archive-${dataset}`}>
      <CardHeader className={SEC_HEAD} icon={<Archive />} title={t.coldArchiveTitle} description={t.coldArchiveDesc} />
      <CardBody className={`${SEC_BODY} flex flex-col gap-4`}>
        {canExport && (
          <div className="flex flex-wrap items-center gap-2">
            <NativeSelect
              aria-label={t.coldColDay}
              disabled={lookup.isPending}
              value={selectedDay}
              onChange={(e) => {
                setSelectedDay(e.target.value)
                setMatches(null)
              }}
              className="w-40 font-mono"
            >
              {uniqueDays.map((day) => (
                <option key={day} value={day}>
                  {day}
                </option>
              ))}
            </NativeSelect>
            <Input
              aria-label={dataset === 'otel-traces' ? t.coldLookupPlaceholderTrace : t.coldLookupPlaceholderWaf}
              className="min-w-56 flex-1 font-mono"
              placeholder={dataset === 'otel-traces' ? t.coldLookupPlaceholderTrace : t.coldLookupPlaceholderWaf}
              value={searchId}
              onChange={(e) => setSearchId(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === 'Enter') {
                  e.preventDefault()
                  if (!lookup.isPending && selectedDay && searchId.trim()) {
                    lookup.mutate(selectedDay)
                  }
                }
              }}
            />
            <Button
              type="button"
              size="sm"
              loading={lookup.isPending}
              disabled={!selectedDay || !searchId.trim()}
              onClick={() => lookup.mutate(selectedDay)}
            >
              <Search className="size-3.5" />
              {t.coldLookupButton}
            </Button>
          </div>
        )}

        {matches !== null && (
          <div className="rounded-lg bg-fill-weak p-3">
            {matches.length === 0 ? (
              <p className="font-desc text-xs text-description">{t.coldLookupNone}</p>
            ) : (
              <div className="flex flex-col gap-2">
                <p className="font-desc text-xs font-medium text-subtitle">{t.coldLookupMatches(matches.length)}</p>
                <ul className="max-h-72 divide-y divide-border-light overflow-auto rounded bg-surface-medium/60 px-2.5 py-2">
                  {matches.map((row, idx) => (
                    <LookupMatchRow
                      key={`${strField(row, 'trace_id') || strField(row, 'event_id') || 'row'}-${idx}`}
                      dataset={dataset}
                      row={row}
                      index={idx}
                    />
                  ))}
                </ul>
              </div>
            )}
          </div>
        )}

        <div className="max-h-72 overflow-auto">
          <table className="w-full text-sm tabular-nums">
            <thead>
              <tr className="border-b border-border-light text-left font-desc text-xs text-description">
                <th className="pb-2 pr-4 font-normal">{t.coldColDay}</th>
                <th className="pb-2 pr-4 text-right font-normal">{t.coldColRows}</th>
                <th className="pb-2 pr-4 text-right font-normal">{t.coldColSize}</th>
                <th className="pb-2 pr-4 font-normal">{t.coldColLocation}</th>
                {canExport && <th className="pb-2 text-right font-normal">{t.coldColAction}</th>}
              </tr>
            </thead>
            <tbody className="divide-y divide-border-light">
              {shownParts.map((p) => {
                const rowDownloading =
                  download.isPending &&
                  download.variables?.day_utc === p.day_utc &&
                  download.variables?.part === p.part
                return (
                  <tr key={`${p.day_utc}-${p.part}`}>
                    <td className="py-2 pr-4 font-mono text-title">
                      {p.day_utc}
                      {p.part && !/^part-0001\.parquet(\.berth)?$/i.test(p.part) && (
                        <span className="ml-1.5 text-xs text-helper">({p.part.replace(/\.parquet(\.berth)?$/i, '')})</span>
                      )}
                    </td>
                    <td className="py-2 pr-4 text-right">{p.row_count.toLocaleString()}</td>
                    <td className="py-2 pr-4 text-right">{fmtBytes(p.size_bytes)}</td>
                    <td className="py-2 pr-4">
                      <span className="flex flex-wrap gap-1.5">
                        {p.local_present && <Chip>{t.coldLocal}</Chip>}
                        {p.remote_synced && <Badge tone="ok">{t.coldS3}</Badge>}
                        {p.encrypted && <Badge tone="neutral">{t.coldEncrypted}</Badge>}
                      </span>
                    </td>
                    {canExport && (
                      <td className="py-2 text-right">
                        <Button
                          type="button"
                          size="sm"
                          variant="outline"
                          loading={rowDownloading}
                          disabled={download.isPending && !rowDownloading}
                          onClick={() => download.mutate(p)}
                        >
                          <Download className="size-3.5" />
                          {t.coldDownload}
                        </Button>
                      </td>
                    )}
                  </tr>
                )
              })}
            </tbody>
          </table>
        </div>

        {remaining > 0 && (
          <div className="flex justify-center">
            <Button
              type="button"
              size="sm"
              variant="outline"
              onClick={() => setVisibleCount((n) => n + 60)}
            >
              {t.coldShowMore(remaining)}
            </Button>
          </div>
        )}
      </CardBody>
    </Card>
  )
}

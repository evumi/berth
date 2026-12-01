import * as React from 'react'
import { Dialog as D } from 'radix-ui'
import { Link } from '@tanstack/react-router'
import { useQuery } from '@tanstack/react-query'
import { AlertTriangle, ArrowUpRight, ScrollText, ShieldCheck, X } from 'lucide-react'
import { fmtDateTime, useLang } from '@/i18n'
import { useOTelText } from '@/i18n/otel'
import { buildSpanTree, fmtDurationMs, otelAPI, type OTelSpan } from '@/lib/otel'
import { qk } from '@/lib/queries'
import { cn, safeHttpUrl } from '@/lib/utils'
import { CopyButton, Dot, ErrorState, Mono } from './common'
import { Badge, Chip } from './ui/badge'
import { Button } from './ui/button'
import { Skeleton } from './ui/feedback'

export function OTelWaterfallDrawer({
  org,
  traceId,
  defaultServiceId,
  environmentId,
  onClose,
}: {
  org: string
  traceId: string | null
  defaultServiceId?: string
  environmentId?: string
  onClose: () => void
}) {
  const lang = useLang()
  const t = useOTelText().waterfall
  const open = !!traceId

  const query = useQuery({
    queryKey: qk.otelTrace(org, traceId ?? ''),
    queryFn: () => otelAPI.trace(org, traceId!),
    enabled: open,
  })

  const detail = query.data
  const model = React.useMemo(() => buildSpanTree(detail?.spans ?? []), [detail?.spans])
  const [selectedSpanId, setSelectedSpanId] = React.useState<string>()

  // Auto-select the first error span (if any), else the root span when a trace opens.
  React.useEffect(() => {
    if (!model.rows.length) {
      setSelectedSpanId(undefined)
      return
    }
    const errRow = model.rows.find((r) => r.span.status === 'error')
    setSelectedSpanId((errRow ?? model.rows[0])!.span.span_id)
  }, [traceId, model.rows])

  const selectedRow = model.rows.find((r) => r.span.span_id === selectedSpanId) ?? model.rows[0]
  const selectedSpan: OTelSpan | undefined = selectedRow?.span
  const safeExternalUrl = safeHttpUrl(detail?.external_url)
  const logServiceId = selectedSpan?.service_id || defaultServiceId || detail?.spans[0]?.service_id

  const ticks = [0, 0.25, 0.5, 0.75, 1]

  return (
    <D.Root open={open} onOpenChange={(v) => !v && onClose()}>
      <D.Portal>
        <D.Overlay className="fixed inset-0 z-50 bg-overlay data-[state=open]:animate-fade-in" />
        <D.Content
          aria-describedby={undefined}
          className={cn(
            'fixed inset-y-0 right-0 z-50 flex w-full max-w-5xl flex-col bg-surface shadow-modal outline-none ring-[0.5px] ring-border',
            'max-sm:inset-x-0 max-sm:top-6 max-sm:rounded-t-xl',
          )}
          data-testid="otel-waterfall-drawer"
        >
          {/* Header */}
          <div className="flex items-start justify-between gap-3 border-b border-border-light px-5 py-4">
            <div className="min-w-0 flex-1">
              <div className="flex flex-wrap items-center gap-2">
                <D.Title className="text-xl font-medium text-title">{t.title}</D.Title>
                {detail && (
                  <Badge tone={detail.status === 'error' || detail.error_count > 0 ? 'danger' : 'ok'}>
                    {detail.status === 'error' || detail.error_count > 0 ? 'ERROR' : 'OK'}
                  </Badge>
                )}
                {detail && <Chip mono>{fmtDurationMs(detail.duration_ms)}</Chip>}
              </div>
              {traceId && (
                <div className="mt-1.5 flex flex-wrap items-center gap-x-3 gap-y-1 font-desc text-xs text-description">
                  <span className="inline-flex items-center gap-1.5">
                    <span>{t.traceId}:</span>
                    <Mono className="text-xs text-title">{traceId}</Mono>
                    <CopyButton value={traceId} />
                  </span>
                  {detail?.request_id && (
                    <span className="inline-flex items-center gap-1.5" data-testid="otel-waterfall-request-id">
                      <span>{t.requestId}:</span>
                      <Mono className="text-xs text-title">{detail.request_id}</Mono>
                      <CopyButton value={detail.request_id} />
                    </span>
                  )}
                  {detail?.started_at && <span>{fmtDateTime(lang, detail.started_at)}</span>}
                  {detail && (
                    <span className="tabular-nums">
                      {detail.span_count} {t.spans}
                      {detail.error_count > 0 && (
                        <span className="ml-1.5 font-medium text-danger-fg">
                          · {detail.error_count} {t.errors}
                        </span>
                      )}
                    </span>
                  )}
                </div>
              )}
            </div>
            <div className="flex shrink-0 items-center gap-2">
              {logServiceId && traceId && (
                <Button size="sm" variant="outline" asChild>
                  <Link
                    to="/o/$org/services/$service/logs"
                    params={{ org, service: logServiceId }}
                    search={{
                      view: 'search',
                      q: traceId,
                      ...(environmentId ? { env: environmentId } : {}),
                    }}
                    onClick={onClose}
                  >
                    <ScrollText />
                    <span className="max-sm:hidden">{t.openLogs}</span>
                  </Link>
                </Button>
              )}
              {safeExternalUrl && (
                <Button size="sm" variant="outline" asChild>
                  <a href={safeExternalUrl} target="_blank" rel="noreferrer">
                    <ArrowUpRight />
                    <span className="max-sm:hidden">{t.openExternal}</span>
                  </a>
                </Button>
              )}
              <D.Close
                aria-label={t.close}
                className="grid size-8 shrink-0 place-items-center rounded-full text-subtitle transition-colors hover:bg-tertiary-hover hover:text-title"
              >
                <X className="size-4" />
              </D.Close>
            </div>
          </div>

          {/* Body */}
          <div className="min-h-0 flex-1 overflow-y-auto scrollbar-thin">
            {query.isPending ? (
              <div className="flex flex-col gap-3 p-5" aria-busy="true">
                <p className="font-desc text-sm text-description">{t.loading}</p>
                {[0, 1, 2, 3, 4].map((i) => (
                  <Skeleton key={i} className="h-9 w-full rounded-md" />
                ))}
              </div>
            ) : query.isError ? (
              <div className="p-5">
                <ErrorState error={query.error} onRetry={() => query.refetch()} />
              </div>
            ) : !detail ? null : (
              <div className="grid min-h-full lg:grid-cols-[minmax(0,1fr)_22rem]">
                {/* Left: Waterfall Gantt */}
                <div className="min-w-0 border-b border-border-light p-4 lg:border-b-0 lg:border-r">
                  {/* Service legend */}
                  <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
                    <div className="flex flex-wrap items-center gap-2">
                      {Array.from(model.serviceColors.entries()).map(([svcName, color]) => (
                        <span
                          key={svcName}
                          className="inline-flex items-center gap-1.5 rounded-full border border-border-light bg-fill-weak px-2 py-0.5 font-mono text-xs text-subtitle"
                        >
                          <span className="size-2 rounded-full" style={{ backgroundColor: color }} aria-hidden />
                          {svcName}
                        </span>
                      ))}
                    </div>
                    <span className="inline-flex items-center gap-1.5 font-desc text-xs text-description">
                      <span className="inline-block h-2 w-4 rounded-xs border border-warning bg-warning/30" aria-hidden />
                      {t.criticalPath}
                    </span>
                  </div>

                  {/* Timeline ruler */}
                  <div className="grid grid-cols-[minmax(0,14rem)_minmax(0,1fr)] items-center gap-3 border-b border-border-light pb-2 font-mono text-[11px] tabular-nums text-helper max-sm:grid-cols-[minmax(0,9rem)_minmax(0,1fr)]">
                    <span className="uppercase tracking-wider">{t.timeline}</span>
                    <div className="relative flex justify-between">
                      {ticks.map((f) => (
                        <span key={f}>{fmtDurationMs(model.totalMs * f)}</span>
                      ))}
                    </div>
                  </div>

                  {/* Span rows */}
                  <ul className="divide-y divide-border-light" role="listbox" aria-label={t.timeline}>
                    {model.rows.map((row) => {
                      const sp = row.span
                      const isErr = sp.status === 'error'
                      const selected = sp.span_id === selectedSpan?.span_id
                      const color = isErr ? 'var(--danger)' : (model.serviceColors.get(sp.service_name || sp.service_id) ?? 'var(--info)')
                      return (
                        <li key={sp.span_id}>
                          <button
                            type="button"
                            role="option"
                            aria-selected={selected}
                            onClick={() => setSelectedSpanId(sp.span_id)}
                            className={cn(
                              'grid w-full grid-cols-[minmax(0,14rem)_minmax(0,1fr)] items-center gap-3 px-1.5 py-2 text-left transition-colors hover:bg-fill-weak max-sm:grid-cols-[minmax(0,9rem)_minmax(0,1fr)]',
                              selected && 'bg-fill',
                            )}
                          >
                            <div
                              className="flex min-w-0 items-center gap-1.5"
                              style={{ paddingLeft: `${Math.min(row.depth, 6) * 14}px` }}
                            >
                              <span className="size-2 shrink-0 rounded-full" style={{ backgroundColor: color }} aria-hidden />
                              <div className="min-w-0 flex-1">
                                <div className="flex items-center gap-1">
                                  {isErr && <AlertTriangle className="size-3 shrink-0 text-danger-fg" aria-hidden />}
                                  <span className="truncate font-mono text-xs font-medium text-title" title={sp.name}>
                                    {sp.name}
                                  </span>
                                </div>
                                <span className="block truncate font-desc text-[11px] text-description">
                                  {sp.service_name}
                                  {sp.kind ? ` · ${sp.kind}` : ''}
                                </span>
                              </div>
                            </div>

                            <div className="relative h-6 w-full rounded-xs bg-fill-weak/60">
                              {/* Vertical grid lines */}
                              {[25, 50, 75].map((pct) => (
                                <span
                                  key={pct}
                                  aria-hidden
                                  className="pointer-events-none absolute inset-y-0 w-px bg-border-light"
                                  style={{ left: `${pct}%` }}
                                />
                              ))}
                              <div
                                className={cn(
                                  'absolute top-1 h-4 rounded-xs transition-opacity',
                                  row.critical && 'ring-1 ring-warning ring-offset-1 ring-offset-surface',
                                )}
                                style={{
                                  left: `${row.offsetPct}%`,
                                  width: `${row.widthPct}%`,
                                  backgroundColor: color,
                                  opacity: selected ? 1 : 0.85,
                                }}
                                title={`${sp.name} · ${fmtDurationMs(sp.duration_ms)}`}
                              />
                              <span
                                className="pointer-events-none absolute right-1.5 top-1/2 -translate-y-1/2 rounded-xs bg-surface/85 px-1 font-mono text-[11px] tabular-nums text-subtitle"
                              >
                                {fmtDurationMs(sp.duration_ms)}
                              </span>
                            </div>
                          </button>
                        </li>
                      )
                    })}
                  </ul>
                </div>

                {/* Right: Selected Span Inspector (flush Berth hairline sections, zero nested card boxes) */}
                <aside className="flex min-w-0 flex-col bg-bg/40">
                  {!selectedSpan || !selectedRow ? (
                    <div className="px-5 py-4">
                      <h3 className="text-xs font-medium text-description">{t.spanDetail}</h3>
                      <p className="mt-2 font-desc text-sm text-description">{t.selectSpan}</p>
                    </div>
                  ) : (() => {
                    const attrEntries = Object.entries(selectedSpan.attributes ?? {}).sort(([a], [b]) => a.localeCompare(b))
                    const selfSharePct =
                      selectedSpan.duration_ms > 0
                        ? Math.min(100, Math.max(2, (selectedRow.selfMs / selectedSpan.duration_ms) * 100))
                        : 100
                    const isErr = selectedSpan.status === 'error'
                    return (
                      <>
                        {/* Section 1: Span Identity & Timing Breakdown */}
                        <section className="border-b border-border-light px-5 py-4">
                          <div className="flex items-center justify-between gap-2">
                            <h3 className="font-desc text-xs font-medium text-description">{t.spanDetail}</h3>
                            <span
                              className={cn(
                                'inline-flex items-center gap-1.5 font-mono text-xs font-medium',
                                isErr ? 'text-danger-fg' : 'text-subtitle',
                              )}
                            >
                              <Dot tone={isErr ? 'danger' : 'ok'} />
                              {selectedSpan.status || 'unset'}
                            </span>
                          </div>

                          <div className="mt-1.5 break-words font-mono text-sm font-semibold text-title [overflow-wrap:anywhere]">
                            {selectedSpan.name}
                          </div>

                          {selectedSpan.status_message && (
                            <p className="mt-2 border-l-2 border-danger pl-2.5 font-mono text-xs leading-relaxed text-danger-fg break-words">
                              {selectedSpan.status_message}
                            </p>
                          )}

                          {/* Compact timing breakdown strip (total / self / offset) */}
                          <div className="mt-3.5 flex flex-col gap-1.5">
                            <div className="flex items-baseline justify-between gap-2 font-mono text-xs tabular-nums">
                              <span className="font-medium text-title">{fmtDurationMs(selectedSpan.duration_ms)}</span>
                              <span className="text-[11px] text-description">
                                {t.selfTime} {fmtDurationMs(selectedRow.selfMs)} · +{fmtDurationMs(selectedRow.startOffsetMs)}
                              </span>
                            </div>
                            <div className="h-1.5 w-full overflow-hidden rounded-full bg-fill">
                              <div
                                className={cn('h-full rounded-full', isErr ? 'bg-danger' : 'bg-primary')}
                                style={{ width: `${selfSharePct}%` }}
                              />
                            </div>
                          </div>

                          <dl className="mt-4 grid grid-cols-2 gap-x-4 gap-y-2.5 border-t border-border-light pt-3.5 text-xs">
                            <div className="min-w-0">
                              <dt className="font-desc text-[11px] text-helper">{t.service}</dt>
                              <dd className="mt-0.5 truncate font-mono text-title" title={selectedSpan.service_name}>
                                {selectedSpan.service_name}
                              </dd>
                            </div>
                            <div className="min-w-0">
                              <dt className="font-desc text-[11px] text-helper">{t.kind}</dt>
                              <dd className="mt-0.5 font-mono text-title">{selectedSpan.kind || 'internal'}</dd>
                            </div>
                            <div className="col-span-2 min-w-0">
                              <dt className="font-desc text-[11px] text-helper">{t.spanId}</dt>
                              <dd className="mt-0.5 flex items-center gap-1.5">
                                <span className="truncate font-mono text-title" title={selectedSpan.span_id}>
                                  {selectedSpan.span_id}
                                </span>
                                <CopyButton value={selectedSpan.span_id} />
                              </dd>
                            </div>
                            {selectedSpan.parent_span_id && (
                              <div className="col-span-2 min-w-0">
                                <dt className="font-desc text-[11px] text-helper">{t.parentSpanId}</dt>
                                <dd className="mt-0.5 flex items-center gap-1.5">
                                  <span className="truncate font-mono text-subtitle" title={selectedSpan.parent_span_id}>
                                    {selectedSpan.parent_span_id}
                                  </span>
                                  <CopyButton value={selectedSpan.parent_span_id} />
                                </dd>
                              </div>
                            )}
                          </dl>
                        </section>

                        {/* Section 2: Attributes (flush hairline list) */}
                        <section className="border-b border-border-light px-5 py-4">
                          <div className="flex items-center justify-between gap-2">
                            <h4 className="font-desc text-xs font-medium text-description">{t.attributes}</h4>
                            {attrEntries.length > 0 && (
                              <span className="rounded-full bg-fill px-1.5 py-px font-mono text-[11px] tabular-nums text-description">
                                {attrEntries.length}
                              </span>
                            )}
                          </div>
                          {attrEntries.length > 0 ? (
                            <dl className="mt-2.5 divide-y divide-border-light">
                              {attrEntries.map(([k, v]) => {
                                const valStr = typeof v === 'string' ? v : JSON.stringify(v)
                                const isBerth = k.startsWith('berth.')
                                return (
                                  <div key={k} className="group py-2 first:pt-0 last:pb-0">
                                    <dt className="flex items-center justify-between gap-2">
                                      <span className="inline-flex min-w-0 items-center gap-1.5 font-mono text-[11px] text-description">
                                        {isBerth && <span className="size-1.5 shrink-0 rounded-full bg-accent" aria-hidden />}
                                        <span className="truncate" title={k}>
                                          {k}
                                        </span>
                                      </span>
                                      <CopyButton
                                        value={valStr}
                                        className="opacity-0 transition-opacity group-hover:opacity-100 focus-visible:opacity-100"
                                      />
                                    </dt>
                                    <dd className="mt-0.5 break-words font-mono text-xs leading-relaxed text-title [overflow-wrap:anywhere]">
                                      {valStr}
                                    </dd>
                                  </div>
                                )
                              })}
                            </dl>
                          ) : (
                            <p className="mt-2 font-desc text-xs text-description">{t.noAttributes}</p>
                          )}
                        </section>

                        {/* Section 3: Events & Exceptions + Security Note */}
                        <section className="flex flex-col gap-3 px-5 py-4">
                          <h4 className="font-desc text-xs font-medium text-description">{t.events}</h4>
                          {selectedSpan.events && selectedSpan.events.length > 0 ? (
                            <div className="flex flex-col divide-y divide-border-light">
                              {selectedSpan.events.map((ev, idx) => {
                                const stack =
                                  typeof ev.attributes?.['exception.stacktrace'] === 'string'
                                    ? ev.attributes['exception.stacktrace']
                                    : undefined
                                const exType =
                                  typeof ev.attributes?.['exception.type'] === 'string'
                                    ? ev.attributes['exception.type']
                                    : undefined
                                const exMsg =
                                  typeof ev.attributes?.['exception.message'] === 'string'
                                    ? ev.attributes['exception.message']
                                    : undefined
                                return (
                                  <div
                                    key={`${ev.name}-${idx}`}
                                    className={cn(
                                      'py-2.5 text-xs first:pt-0 last:pb-0',
                                      ev.name === 'exception' && 'border-l-2 border-danger pl-3',
                                    )}
                                  >
                                    <div className="flex items-center justify-between gap-2">
                                      <span
                                        className={cn(
                                          'font-mono font-medium',
                                          ev.name === 'exception' ? 'text-danger-fg' : 'text-title',
                                        )}
                                      >
                                        {ev.name}
                                      </span>
                                      <span className="font-mono text-[11px] tabular-nums text-helper">
                                        +{fmtDurationMs(Math.max(0, (ev.time_unix_ns - model.traceStartNs) / 1e6))}
                                      </span>
                                    </div>
                                    {(exType || exMsg) && (
                                      <p className="mt-1.5 break-words font-mono text-danger-fg">
                                        {exType ? `${exType}: ` : ''}
                                        {exMsg}
                                      </p>
                                    )}
                                    {stack && (
                                      <pre className="mt-2 max-h-48 overflow-auto rounded-md bg-term-bg p-2.5 font-mono text-[11px] leading-relaxed text-term-fg scrollbar-thin">
                                        {stack}
                                      </pre>
                                    )}
                                  </div>
                                )
                              })}
                            </div>
                          ) : (
                            <p className="font-desc text-xs text-description">{t.noEvents}</p>
                          )}

                          <p className="mt-1 flex items-start gap-1.5 border-t border-border-light pt-3 font-desc text-xs text-helper">
                            <ShieldCheck className="mt-0.5 size-3.5 shrink-0" aria-hidden />
                            <span>{t.redactedNote}</span>
                          </p>
                        </section>
                      </>
                    )
                  })()}
                </aside>
              </div>
            )}
          </div>
        </D.Content>
      </D.Portal>
    </D.Root>
  )
}

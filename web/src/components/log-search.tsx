import * as React from 'react'
import { Link, getRouteApi, useNavigate } from '@tanstack/react-router'
import { keepPreviousData, useInfiniteQuery, useQuery } from '@tanstack/react-query'
import { ArrowUpRight, ChevronDown, ChevronUp, CloudOff, History, ListTree, RefreshCw, Search, SearchX } from 'lucide-react'
import { ApiError, api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { BuildLogHit, LogMatch, RuntimeLogHit } from '@/lib/types'
import {
  RANGE_PRESETS,
  type LogsSearch,
  type RangePreset,
  clampQuery,
  fromLocalInput,
  maybeCut,
  rangeKind,
  resolveRange,
  retentionStart,
  searchKey,
  searchQuery,
  splitMatches,
  startsBeforeRetention,
  timezoneLabel,
  toLocalInput,
} from '@/lib/log-search'
import { cn, fmtBytes, shortId } from '@/lib/utils'
import { errorText, localeFor, useLang, useT } from '@/i18n'
import { useServiceEnv } from './service-ctx'
import { envLabel } from './preview'
import { CopyButton, ErrorState } from './common'
import { Button, Spinner } from './ui/button'
import { DatePicker, splitLocal } from './ui/date-picker'
import { Checkbox, IconInput, NativeSelect } from './ui/input'
import { TimeSelect } from './ui/time-select'
import { Card } from './ui/card'
import { Callout, EmptyState } from './ui/feedback'
import { Dialog, DialogContent } from './ui/dialog'

const logsRoute = getRouteApi('/o/$org/services/$service/logs')
const PAGE = 200
const CONTEXT_STEP = 25
const CONTEXT_MAX = 200
const TAG_COLORS = ['#8fb8f2', '#8fd1a8', '#f0b86a', '#c7a6f0', '#7fcfd8', '#f29a8f']

type Hit = RuntimeLogHit | BuildLogHit
const isRuntime = (h: Hit): h is RuntimeLogHit => 'id' in h

function useTimeFormat() {
  const lang = useLang()
  return React.useMemo(() => {
    const f = new Intl.DateTimeFormat(lang === 'en' ? 'en-GB' : localeFor(lang), {
      month: '2-digit',
      day: '2-digit',
      hour: '2-digit',
      minute: '2-digit',
      second: '2-digit',
      fractionalSecondDigits: 3,
      hour12: false,
    })
    const long = new Intl.DateTimeFormat(lang === 'en' ? 'en-GB' : localeFor(lang), { dateStyle: 'medium', timeStyle: 'medium' })
    return {
      line: (iso: string) => {
        const d = new Date(iso)
        return Number.isNaN(d.getTime()) ? iso : f.format(d)
      },
      long: (v: string | number) => {
        const d = new Date(v)
        return Number.isNaN(d.getTime()) ? String(v) : long.format(d)
      },
    }
  }, [lang])
}

/** Drops undefined keys so cleared filters leave the URL. */
function clean<T extends Record<string, unknown>>(o: T): T {
  const out = { ...o }
  for (const k of Object.keys(out)) if (out[k] === undefined || out[k] === '') delete out[k]
  return out
}

export function LogSearch({ buildOnly = false }: { buildOnly?: boolean }) {
  const t = useT()
  const s = t.logSearch
  const fmt = useTimeFormat()
  const { org, svc, env, envs } = useServiceEnv()
  const params = logsRoute.useSearch() as LogsSearch
  const search: LogsSearch = buildOnly ? { ...params, source: 'build', instance: undefined, node: undefined, stream: undefined } : params
  const navigate = useNavigate({ from: '/o/$org/services/$service/logs' })
  const update = React.useCallback(
    (patch: Partial<LogsSearch> & { env?: string }) =>
      void navigate({ search: (prev) => clean({ ...prev, ...patch, view: 'search' as const }) as never, replace: true }),
    [navigate],
  )

  const retention = useQuery({ enabled: !buildOnly, queryKey: qk.logRetention(org, svc.id, env.id), queryFn: () => api.logRetention(org, svc.id, env.id), staleTime: 5 * 60_000 })

  // Live instances feed the filters; ids already seen in results are added below.
  const deps = useQuery({ ...q.deployments(org, svc.id, env.id), enabled: !buildOnly })
  const live = deps.data?.items.find((d) => d.status === 'live')
  const detail = useQuery({ ...q.deployment(org, live?.id ?? ''), enabled: !buildOnly && !!live })

  // A preset is resolved to absolute times once per search (and on Refresh), so "Load older"
  // pages through the same window instead of a window that moves with the clock.
  const [nonce, setNonce] = React.useState(0)
  const baseKey = JSON.stringify([search, env.id])
  const resolved = React.useMemo(() => resolveRange(search, Date.now()), [baseKey, nonce])
  const key = searchKey(search, resolved, env.id)
  const historyOff = search.source !== 'build' && retention.data?.enabled === false
  const results = useInfiniteQuery({
    queryKey: qk.logSearch(org, svc.id, `${key}#${nonce}`),
    queryFn: ({ pageParam, signal }) => api.searchLogs<Hit>(org, svc.id, searchQuery(search, resolved, env.id, PAGE, pageParam), signal),
    initialPageParam: '',
    getNextPageParam: (last) => last.next || undefined,
    enabled: !historyOff,
    staleTime: Infinity,
    gcTime: 60_000,
    refetchOnWindowFocus: false,
    retry: (n, e) => !(e instanceof ApiError && e.status >= 400 && e.status < 500) && !(e instanceof ApiError && e.code === 'unavailable') && n < 1,
  })
  const rows = React.useMemo(() => results.data?.pages.flatMap((p) => p.items) ?? [], [results.data])
  const pages = results.data?.pages ?? []
  const last = pages[pages.length - 1]
  const scanned = pages.reduce((n, p) => n + (p.scanned || 0), 0)
  const days = last?.retention_days || retention.data?.days

  const err = results.error instanceof ApiError ? results.error : null
  const queryError = err?.code === 'invalid' && err.field === 'q' ? err.message || errorText(t, err) : undefined
  const rangeError = err?.code === 'invalid' && (err.field === 'from' || err.field === 'to') ? s.invalidRange : undefined

  const [context, setContext] = React.useState<RuntimeLogHit | null>(null)

  const options = React.useMemo(() => {
    const ins = new Map<string, string>()
    const nodes = new Set<string>()
    for (const i of detail.data?.instances ?? []) {
      ins.set(i.id, i.node_id)
      if (i.node_id) nodes.add(i.node_id)
    }
    for (const r of rows) {
      if (!isRuntime(r)) continue
      if (r.instance_id) ins.set(r.instance_id, r.node_id)
      if (r.node_id) nodes.add(r.node_id)
    }
    if (search.instance) ins.set(search.instance, ins.get(search.instance) ?? '')
    if (search.node) nodes.add(search.node)
    return { instances: [...ins.keys()], nodes: [...nodes] }
  }, [detail.data, rows, search.instance, search.node])

  const now = Date.now()
  const clamped = startsBeforeRetention(resolved, days, now)
  const build = search.source === 'build'
  const filtered = !!(search.q || search.stream || search.instance || search.node)

  if (historyOff || (!build && err?.code === 'unavailable' && !rows.length)) {
    return (
      <Card>
        <EmptyState
          icon={CloudOff}
          title={s.offTitle}
          body={s.offBody}
          action={<Button onClick={() => void navigate({ search: (prev) => clean({ ...prev, view: undefined }) as never, replace: true })}>{s.goLive}</Button>}
        />
      </Card>
    )
  }

  return (
    <div className="flex min-w-0 flex-col gap-3">
      <QueryForm
        key={`${search.q ?? ''}|${search.regex ? 1 : 0}`}
        initial={search.q ?? ''}
        regex={!!search.regex}
        error={queryError}
        busy={results.isFetching && !results.isFetchingNextPage}
        onSubmit={(value, regex) => {
          // Same query again: the user wants fresh results (a preset window moves to now).
          if (value === (search.q ?? '') && regex === !!search.regex) setNonce((n) => n + 1)
          else update({ q: value || undefined, regex: regex || undefined })
        }}
      />

      <div className="grid min-w-0 grid-cols-2 gap-2 sm:flex sm:flex-wrap sm:items-center">
        <RangePicker search={search} retentionDays={days} error={rangeError} onChange={update} />
        {!buildOnly && <NativeSelect
          inputSize="md"
          aria-label={s.source}
          className="sm:w-40"
          value={search.source ?? 'runtime'}
          onChange={(e) => update({ source: e.target.value === 'build' ? 'build' : undefined, stream: undefined, instance: undefined, node: undefined })}
        >
          <option value="runtime">{s.runtime}</option>
          <option value="build">{s.build}</option>
        </NativeSelect>}
        {envs.length > 1 && (
          <NativeSelect
            inputSize="md"
            aria-label={s.environment}
            className="sm:w-44"
            value={env.id}
            onChange={(e) => update({ env: envs.find((x) => x.id === e.target.value)?.kind === 'production' ? undefined : e.target.value, instance: undefined, node: undefined })}
          >
            {envs.map((e) => (
              <option key={e.id} value={e.id}>
                {envLabel(t, e)}
              </option>
            ))}
          </NativeSelect>
        )}
        {!build && (
          <>
            <NativeSelect
              inputSize="md"
              aria-label={s.stream}
              className="sm:w-36"
              value={search.stream ?? ''}
              onChange={(e) => update({ stream: (e.target.value || undefined) as LogsSearch['stream'] })}
            >
              <option value="">{s.allStreams}</option>
              <option value="stdout">stdout</option>
              <option value="stderr">stderr</option>
            </NativeSelect>
            <NativeSelect
              inputSize="md"
              aria-label={s.instance}
              className="sm:w-40"
              value={search.instance ?? ''}
              onChange={(e) => update({ instance: e.target.value || undefined })}
            >
              <option value="">{s.allInstances}</option>
              {options.instances.map((id) => (
                <option key={id} value={id}>
                  {shortId(id)}
                </option>
              ))}
            </NativeSelect>
            <NativeSelect
              inputSize="md"
              aria-label={s.node}
              className="sm:w-40"
              value={search.node ?? ''}
              onChange={(e) => update({ node: e.target.value || undefined })}
            >
              <option value="">{s.allNodes}</option>
              {options.nodes.map((id) => (
                <option key={id} value={id}>
                  {id}
                </option>
              ))}
            </NativeSelect>
          </>
        )}
        {filtered && (
          <Button
            variant="ghost"
            size="md"
            className="col-span-2 justify-self-start sm:col-span-1"
            onClick={() => update({ q: undefined, regex: undefined, stream: undefined, instance: undefined, node: undefined })}
          >
            {s.clearFilters}
          </Button>
        )}
      </div>

      {!build && retention.data && retention.data.enabled && (
        <Callout>
          {s.retention(retention.data.days, fmtBytes(retention.data.service_max_bytes))}
        </Callout>
      )}
      {clamped && days ? <Callout tone="warn">{s.clamped(fmt.long(retentionStart(days, now)!))}</Callout> : null}

      <div className="min-w-0 overflow-hidden rounded-lg border border-term-border bg-term-bg shadow-card">
        <div className="flex min-h-10 flex-wrap items-center justify-between gap-x-3 gap-y-1 border-b border-term-border px-3.5 py-1.5 font-mono text-xs text-term-muted">
          <span className="inline-flex min-w-0 items-center gap-2" aria-live="polite">
            {results.isFetching && !results.isFetchingNextPage ? (
              <>
                <Spinner className="size-3" />
                {s.searching}
              </>
            ) : (
              <>
                <span className="text-term-fg">{s.newestFirst}</span>
                {results.isSuccess && <span className="tabular-nums">· {s.results(rows.length)}</span>}
                {results.isSuccess && scanned > 0 && <span className="hidden tabular-nums sm:inline">· {s.scanned(scanned)}</span>}
              </>
            )}
          </span>
          <span className="flex items-center gap-1">
            {rows.length > 0 && (
              <CopyButton
                className="text-term-fg"
                label={s.copyResults}
                value={rows.map((r) => (isRuntime(r) ? `${r.at} [${r.instance_id}] ${r.stream} ${r.line}` : `${r.at} [${r.deployment_id}:${r.line_no}] ${r.line}`)).join('\n')}
              />
            )}
            <Button
              size="sm"
              variant="ghost"
              className="font-sans text-term-fg hover:bg-white/10 hover:text-white"
              onClick={() => setNonce((n) => n + 1)}
              disabled={results.isFetching}
            >
              <RefreshCw />
              {s.refresh}
            </Button>
          </span>
        </div>

        <ResultList
          rows={rows}
          org={org}
          service={svc.id}
          envSearch={env.kind === 'production' ? {} : { env: env.id }}
          onContext={setContext}
          lineTime={fmt.line}
          state={
            results.isPending ? (
              <div className="grid h-full place-items-center font-sans text-base text-term-muted">
                <span className="inline-flex items-center gap-2">
                  <Spinner className="size-4" />
                  {s.searching}
                </span>
              </div>
            ) : results.isError && !rows.length && !queryError && !rangeError ? (
              <div className="grid h-full place-items-center px-4 font-sans">
                <ErrorState error={results.error} onRetry={() => void results.refetch()} className="text-term-fg" />
              </div>
            ) : !rows.length && !last?.partial ? (
              <div className="grid h-full place-items-center px-4 text-center font-sans">
                <div>
                  <SearchX className="mx-auto mb-3 size-6 text-term-muted" />
                  <p className="text-base text-term-fg">{queryError || rangeError ? s.errorTitle : s.emptyTitle}</p>
                  <p className="mt-1 max-w-sm text-sm text-term-muted">{queryError ?? rangeError ?? s.emptyBody}</p>
                </div>
              </div>
            ) : null
          }
          footer={
            results.isSuccess && (last?.partial || last?.next || rows.length > 0) ? (
              <div className="flex flex-col items-start gap-2 border-t border-white/5 px-3.5 py-3 font-sans text-sm text-term-muted sm:flex-row sm:items-center sm:justify-between">
                <p role="status">
                  {last?.partial
                    ? rows.length
                      ? s.partial(fmt.long(rows[rows.length - 1]!.at))
                      : s.partialNoItems
                    : last?.next
                      ? s.more
                      : s.end}
                </p>
                {last?.next ? (
                  <Button
                    size="sm"
                    variant="ghost"
                    className="text-term-fg hover:bg-white/10 hover:text-white"
                    loading={results.isFetchingNextPage}
                    onClick={() => void results.fetchNextPage()}
                  >
                    <History />
                    {s.loadOlder}
                  </Button>
                ) : null}
              </div>
            ) : results.isFetchNextPageError ? (
              <div className="border-t border-white/5 px-3.5 py-3">
                <ErrorState error={results.error} onRetry={() => void results.fetchNextPage()} />
              </div>
            ) : null
          }
        />
      </div>
      <p className="font-desc text-xs text-description">{s.timezone(timezoneLabel())}</p>

      {context && <ContextDialog org={org} service={svc.id} env={env.id} hit={context} onClose={() => setContext(null)} lineTime={fmt.line} />}
    </div>
  )
}

function QueryForm({ initial, regex: initialRegex, error, busy, onSubmit }: { initial: string; regex: boolean; error?: string; busy: boolean; onSubmit: (q: string, regex: boolean) => void }) {
  const s = useT().logSearch
  const [value, setValue] = React.useState(initial)
  const [regex, setRegex] = React.useState(initialRegex)
  const id = React.useId()
  return (
    <form
      role="search"
      className="flex min-w-0 flex-col gap-1.5"
      onSubmit={(e) => {
        e.preventDefault()
        onSubmit(clampQuery(value.trim()), regex)
      }}
    >
      <div className="flex min-w-0 flex-wrap items-center gap-2">
        <IconInput
          icon={<Search />}
          wrapperClassName="min-w-0 flex-1 basis-40"
          className={cn(regex && 'font-mono')}
          placeholder={s.queryPlaceholder}
          aria-label={s.queryLabel}
          aria-invalid={!!error || undefined}
          aria-describedby={error ? `${id}-err` : undefined}
          value={value}
          maxLength={256}
          onChange={(e) => setValue(e.target.value)}
        />
        <label className="inline-flex h-9 items-center gap-2 text-base text-subtitle" title={s.regexHint}>
          <Checkbox checked={regex} onChange={(e) => setRegex(e.target.checked)} />
          {s.regex}
        </label>
        {/* Keep Enter available while an earlier query is loading. */}
        <Button type="submit" variant="primary" loading={busy && value.trim() === initial && regex === initialRegex}>
          {s.run}
        </Button>
      </div>
      {error && (
        <p id={`${id}-err`} role="alert" className="font-desc text-xs text-danger-fg">
          {error}
        </p>
      )}
    </form>
  )
}

function RangePicker({
  search,
  retentionDays,
  error,
  onChange,
}: {
  search: LogsSearch
  retentionDays?: number
  error?: string
  onChange: (p: Partial<LogsSearch>) => void
}) {
  const t = useT()
  const s = t.logSearch
  const lang = useLang()
  const kind = rangeKind(search)
  const [custom, setCustom] = React.useState(kind === 'custom')
  const now = Date.now()
  const [from, setFrom] = React.useState(() => toLocalInput(search.from ?? now - 3_600_000))
  const [to, setTo] = React.useState(() => toLocalInput(search.to ?? now))
  const [local, setLocal] = React.useState<string>()
  const start = retentionStart(retentionDays, now)
  const id = React.useId()
  React.useEffect(() => {
    if (kind === 'custom') {
      setCustom(true)
      setFrom(toLocalInput(search.from!))
      setTo(toLocalInput(search.to!))
    }
  }, [kind, search.from, search.to])
  const apply = () => {
    const f = fromLocalInput(from), tt = fromLocalInput(to)
    if (!f || !tt || Date.parse(f) >= Date.parse(tt)) {
      setLocal(s.invalidRange)
      return
    }
    setLocal(undefined)
    onChange({ from: f, to: tt, range: undefined })
  }
  const shown = local ?? error
  return (
    <>
      <NativeSelect
        inputSize="md"
        aria-label={s.range}
        className="col-span-2 sm:w-48"
        value={custom ? 'custom' : kind}
        onChange={(e) => {
          const v = e.target.value
          if (v === 'custom') {
            setCustom(true)
            return
          }
          setCustom(false)
          setLocal(undefined)
          onChange({ range: v === '1h' ? undefined : (v as RangePreset), from: undefined, to: undefined })
        }}
      >
        {RANGE_PRESETS.map((p) => (
          <option key={p} value={p}>
            {s.presets[p]}
          </option>
        ))}
        <option value="custom">{s.custom}</option>
      </NativeSelect>
      {custom && (
        <form
          className="col-span-2 flex min-w-0 flex-col gap-1.5 sm:basis-full"
          onSubmit={(e) => {
            e.preventDefault()
            apply()
          }}
        >
          {/* Each group keeps its width (a date and a time) and wraps as a whole when the row is short. */}
          <div className="flex min-w-0 flex-wrap items-end gap-2">
            {/* A date and a time each: the app's own pickers. The range is checked on apply. */}
            {([['from', s.from, from, setFrom], ['to', s.to, to, setTo]] as const).map(([key, label, value, setValue]) => {
              const [date, time] = splitLocal(value)
              return (
                <div key={key} role="group" aria-label={label} aria-describedby={shown ? `${id}-err` : undefined} className="flex flex-col gap-1 text-sm text-subtitle">
                  {label}
                  <div className="flex gap-2">
                    <DatePicker
                      className="h-9 w-44"
                      lang={lang}
                      labels={t.common.datePicker}
                      value={date}
                      onChange={(d) => setValue(`${d}T${time || '00:00'}`)}
                      min={start ? splitLocal(toLocalInput(start))[0] : undefined}
                      max={splitLocal(toLocalInput(now))[0]}
                      aria-label={`${label} · ${s.date}`}
                      aria-invalid={!!shown}
                    />
                    <TimeSelect inputSize="md" className="w-24 shrink-0" step={5} value={time || '00:00'} onChange={(tm) => setValue(`${date}T${tm}`)} aria-label={`${label} · ${s.time}`} aria-invalid={!!shown || undefined} />
                  </div>
                </div>
              )
            })}
            <Button type="submit" className="justify-self-start">
              {s.apply}
            </Button>
          </div>
          <p className="font-desc text-xs text-description">{s.timezone(timezoneLabel())}</p>
          {shown && (
            <p id={`${id}-err`} role="alert" className="font-desc text-xs text-danger-fg">
              {shown}
            </p>
          )}
        </form>
      )}
    </>
  )
}

function ResultList({
  rows,
  org,
  service,
  envSearch,
  onContext,
  lineTime,
  state,
  footer,
}: {
  rows: Hit[]
  org: string
  service: string
  envSearch: { env?: string }
  onContext: (h: RuntimeLogHit) => void
  lineTime: (iso: string) => string
  state: React.ReactNode
  footer: React.ReactNode
}) {
  const tagOf = React.useMemo(() => {
    const ids = new Map<string, number>()
    return (id: string) => {
      if (!ids.has(id)) ids.set(id, ids.size)
      return ids.get(id)!
    }
  }, [])
  return (
    <div
      className="h-[min(62vh,560px)] select-text overflow-auto py-1 font-mono text-[12px] leading-[1.65] [scrollbar-color:var(--term-border)_transparent] [scrollbar-width:thin]"
      tabIndex={0}
      aria-label={useT().logSearch.search}
    >
      {state ?? (
        <>
          <ul className="flex min-w-0 flex-col">
            {rows.map((r) =>
              isRuntime(r) ? (
                <RuntimeRow key={`r${r.id}`} hit={r} tag={TAG_COLORS[tagOf(r.instance_id) % TAG_COLORS.length]!} time={lineTime(r.at)} onContext={onContext} />
              ) : (
                <BuildRow key={`b${r.deployment_id}:${r.line_no}`} hit={r} time={lineTime(r.at)} org={org} service={service} envSearch={envSearch} />
              ),
            )}
          </ul>
          {footer}
        </>
      )}
    </div>
  )
}

// Each row skips layout and paint while it is off screen; `auto` remembers its measured height,
// so a few thousand loaded lines scroll without the page reflowing them all.
const rowCls = 'group flex min-w-0 flex-col gap-x-3 border-l-2 border-transparent px-3.5 py-px hover:bg-white/5 focus-within:bg-white/5 sm:flex-row [content-visibility:auto] [contain-intrinsic-size:auto_20px]'

const RuntimeRow = React.memo(function RuntimeRow({ hit, tag, time, onContext }: { hit: RuntimeLogHit; tag: string; time: string; onContext: (h: RuntimeLogHit) => void }) {
  const s = useT().logSearch
  const err = hit.stream === 'stderr' || hit.stderr
  // The server flags panel-written lines; container text that merely looks like one is not.
  const system = hit.system
  return (
    <li className={cn(rowCls, err && 'border-term-err bg-[rgb(247_110_102/0.07)]', system && 'border-[#f0b86a] bg-[rgb(240_184_106/0.08)]')}>
      <span className="flex shrink-0 items-center gap-2 text-term-muted">
        <time dateTime={hit.at} title={hit.at} className="select-none tabular-nums">
          {time}
        </time>
        <span className="select-none" style={{ color: tag }} title={hit.instance_id}>
          {shortId(hit.instance_id).slice(0, 6)}
        </span>
        <span className="sr-only">{hit.stream}</span>
      </span>
      <span className={cn('min-w-0 flex-1 whitespace-pre-wrap break-all', system ? 'text-[#f0b86a]' : err ? 'text-term-err' : 'text-term-fg')}>
        <Highlighted text={hit.line} matches={hit.matches} />
        {maybeCut(hit.line) && <span className="ml-2 select-none rounded-sm bg-white/10 px-1 font-sans text-[11px] text-term-muted">{s.cut}</span>}
      </span>
      <button
        type="button"
        onClick={() => onContext(hit)}
        className="inline-flex shrink-0 items-center gap-1 self-start rounded-sm px-1 font-sans text-[11px] text-term-muted opacity-100 hover:text-white focus-visible:text-white focus-visible:outline focus-visible:outline-1 focus-visible:outline-white/60 sm:opacity-0 sm:group-hover:opacity-100 sm:focus-visible:opacity-100"
      >
        <ListTree className="size-3" aria-hidden />
        {s.context}
      </button>
    </li>
  )
})

const BuildRow = React.memo(function BuildRow({ hit, time, org, service, envSearch }: { hit: BuildLogHit; time: string; org: string; service: string; envSearch: { env?: string } }) {
  const s = useT().logSearch
  return (
    <li className={rowCls}>
      <span className="flex shrink-0 items-center gap-2 text-term-muted">
        <time dateTime={hit.at} title={hit.at} className="select-none tabular-nums">
          {time}
        </time>
        <span className="select-none tabular-nums">{s.buildLine(hit.line_no)}</span>
      </span>
      <span className="min-w-0 flex-1 whitespace-pre-wrap break-all text-term-fg">
        <Highlighted text={hit.line} matches={hit.matches} />
      </span>
      <Link
        to="/o/$org/services/$service/deployments/$deployment"
        params={{ org, service, deployment: hit.deployment_id }}
        search={envSearch}
        className="inline-flex shrink-0 items-center gap-1 self-start rounded-sm px-1 font-sans text-[11px] text-term-muted hover:text-white focus-visible:text-white focus-visible:outline focus-visible:outline-1 focus-visible:outline-white/60"
      >
        {shortId(hit.deployment_id)}
        <ArrowUpRight className="size-3" aria-hidden />
        <span className="sr-only">{s.openDeployment}</span>
      </Link>
    </li>
  )
})

export function Highlighted({ text, matches }: { text: string; matches?: LogMatch[] }) {
  if (!matches?.length) return <>{text}</>
  return (
    <>
      {splitMatches(text, matches).map((seg, i) =>
        seg.hit ? (
          <mark key={i} className="rounded-[3px] bg-[rgb(240_160_67/0.35)] text-inherit">
            {seg.text}
          </mark>
        ) : (
          <React.Fragment key={i}>{seg.text}</React.Fragment>
        ),
      )}
    </>
  )
}

function ContextDialog({ org, service, env, hit, onClose, lineTime }: { org: string; service: string; env: string; hit: RuntimeLogHit; onClose: () => void; lineTime: (iso: string) => string }) {
  const t = useT()
  const s = t.logSearch
  const [span, setSpan] = React.useState({ before: CONTEXT_STEP, after: CONTEXT_STEP })
  const ctx = useQuery({
    queryKey: qk.logContext(org, service, env, hit.id, span.before, span.after),
    queryFn: () => api.logContext(org, service, { environment: env, id: hit.id, ...span }),
    placeholderData: keepPreviousData,
    retry: (n, e) => !(e instanceof ApiError && e.status < 500) && n < 2,
  })
  const anchorRef = React.useRef<HTMLLIElement>(null)
  const scrolled = React.useRef(false)
  React.useEffect(() => {
    if (!ctx.data || scrolled.current) return
    scrolled.current = true
    anchorRef.current?.scrollIntoView({ block: 'center' })
  }, [ctx.data])
  const items = ctx.data?.items ?? []
  const anchor = ctx.data?.anchor ?? hit.id
  const gone = ctx.error instanceof ApiError && ctx.error.code === 'not_found'
  return (
    <Dialog open onOpenChange={(v) => !v && onClose()}>
      <DialogContent title={s.contextTitle} description={s.contextBody(shortId(hit.instance_id))} className="sm:max-w-3xl">
        {ctx.isPending ? (
          <div className="flex items-center gap-2 py-8 text-description">
            <Spinner className="size-4" />
            {s.searching}
          </div>
        ) : gone ? (
          <Callout tone="warn">{s.contextGone}</Callout>
        ) : ctx.isError ? (
          <ErrorState error={ctx.error} onRetry={() => void ctx.refetch()} />
        ) : (
          <div className="overflow-hidden rounded-md border border-term-border bg-term-bg font-mono text-[12px] leading-[1.65]">
            {span.before < CONTEXT_MAX && (
              <button
                type="button"
                className="flex w-full items-center justify-center gap-1 border-b border-term-border py-1.5 font-sans text-xs text-term-muted hover:bg-white/5 hover:text-white focus-visible:bg-white/10 focus-visible:outline-none"
                onClick={() => setSpan((v) => ({ ...v, before: Math.min(CONTEXT_MAX, v.before * 2) }))}
                disabled={ctx.isFetching}
              >
                <ChevronUp className="size-3.5" aria-hidden />
                {s.moreBefore}
              </button>
            )}
            <ol className="py-1">
              {items.map((l) => {
                const isAnchor = l.id === anchor
                const err = l.stream === 'stderr' || l.stderr
                return (
                  <li
                    key={l.id}
                    ref={isAnchor ? anchorRef : undefined}
                    aria-current={isAnchor ? 'true' : undefined}
                    className={cn(
                      'flex min-w-0 flex-col gap-x-3 border-l-2 border-transparent px-3 sm:flex-row',
                      err && 'border-term-err',
                      isAnchor && 'border-[#f0b86a] bg-[rgb(240_160_67/0.16)]',
                    )}
                  >
                    <time dateTime={l.at} className="shrink-0 select-none tabular-nums text-term-muted">
                      {lineTime(l.at)}
                    </time>
                    <span className={cn('min-w-0 whitespace-pre-wrap break-all', err ? 'text-term-err' : 'text-term-fg')}>
                      {isAnchor && <span className="sr-only">{s.hit}: </span>}
                      {isAnchor ? <Highlighted text={l.line} matches={hit.matches} /> : l.line}
                    </span>
                  </li>
                )
              })}
            </ol>
            {span.after < CONTEXT_MAX && (
              <button
                type="button"
                className="flex w-full items-center justify-center gap-1 border-t border-term-border py-1.5 font-sans text-xs text-term-muted hover:bg-white/5 hover:text-white focus-visible:bg-white/10 focus-visible:outline-none"
                onClick={() => setSpan((v) => ({ ...v, after: Math.min(CONTEXT_MAX, v.after * 2) }))}
                disabled={ctx.isFetching}
              >
                <ChevronDown className="size-3.5" aria-hidden />
                {s.moreAfter}
              </button>
            )}
          </div>
        )}
      </DialogContent>
    </Dialog>
  )
}

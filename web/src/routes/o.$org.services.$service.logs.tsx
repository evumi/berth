import * as React from 'react'
import { createFileRoute, useNavigate } from '@tanstack/react-router'
import { useQuery } from '@tanstack/react-query'
import { ArrowDownToLine, CloudOff, Eraser, Pause, Play, RefreshCw, Search, TerminalSquare } from 'lucide-react'
import { ApiError, streamLogs } from '@/lib/api'
import { q } from '@/lib/queries'
import type { LogLine } from '@/lib/types'
import { SeenLines, capBuffer } from '@/lib/logs'
import { cn, shortId } from '@/lib/utils'
import { errorText, localeFor, useLang, useT } from '@/i18n'
import { useServiceEnv } from '@/components/service-ctx'
import { CopyButton, Dot, Segmented } from '@/components/common'
import { Button } from '@/components/ui/button'
import { IconInput, NativeSelect } from '@/components/ui/input'
import { Card } from '@/components/ui/card'
import { Switch } from '@/components/ui/menu'
import { EmptyState } from '@/components/ui/feedback'
import { StaticLogs } from '@/components/static-site/logs'
import { LogSearch } from '@/components/log-search'
import { parseLogsSearch } from '@/lib/log-search'

export const Route = createFileRoute('/o/$org/services/$service/logs')({
  // Live tail stays the default (no params); ?view=search and its filters make a search shareable.
  validateSearch: parseLogsSearch,
  component: LogsTab,
})

const MAX_LINES = 5000
// Distinct, readable hues for instance tags on the dark terminal.
// Warm-leaning so they sit with the term-* palette.
const TAG_COLORS = ['#8fb8f2', '#8fd1a8', '#f0b86a', '#c7a6f0', '#7fcfd8', '#f29a8f']

function LogsTab() {
  const t = useT()
  const {svc, env} = useServiceEnv()
  const isStatic = svc.kind === 'static'
  const view = Route.useSearch({ select: (s) => (s.view === 'search' ? 'search' : 'live') })
  const navigate = useNavigate({ from: Route.fullPath })
  return (
    <div className="flex min-w-0 flex-col gap-3">
      <Segmented
        aria-label={t.logSearch.view}
        size="sm"
        className="self-start"
        value={view}
        onChange={(v) =>
          void navigate({
            // Leaving search drops its filters; the environment (?env) stays.
            search: (prev) => (v === 'search' ? { ...prev, view: 'search' as const, ...(isStatic ? {source:'build'} : {}) } : { env: (prev as { env?: string }).env }) as never,
          })
        }
        options={[
          { value: 'live', label: isStatic ? t.staticSite.workbench.latest : t.logSearch.live },
          { value: 'search', label: isStatic ? t.staticSite.workbench.search : t.logSearch.search },
        ]}
      />
      {view === 'search' ? <LogSearch buildOnly={isStatic} /> : isStatic ? <StaticLogs key={env.id} /> : <LiveLogs />}
    </div>
  )
}

function LiveLogs() {
  const t = useT()
  const lang = useLang()
  const { org, svc, env } = useServiceEnv()
  const deps = useQuery(q.deployments(org, svc.id, env.id))
  const live = deps.data?.items.find((d) => d.status === 'live')
  const detail = useQuery({ ...q.deployment(org, live?.id ?? ''), enabled: !!live })
  const instances = detail.data?.instances ?? []

  // The instance filter belongs to one environment (and one live deployment's instances): a
  // switch must not keep asking for an instance that is not there.
  const [picked, setPicked] = React.useState({ env: env.id, id: '' })
  const instance =
    picked.env === env.id && picked.id && (!detail.isSuccess || instances.some((i) => i.id === picked.id)) ? picked.id : ''
  const setInstance = (id: string) => setPicked({ env: env.id, id })
  const [lines, setLines] = React.useState<LogLine[]>([])
  const [paused, setPaused] = React.useState(false)
  const [pending, setPending] = React.useState(0)
  const [omitted, setOmitted] = React.useState(0)
  const [follow, setFollow] = React.useState(true)
  const [stderrOnly, setStderrOnly] = React.useState(false)
  const [query, setQuery] = React.useState('')
  const [conn, setConn] = React.useState<'connecting' | 'open' | 'lost'>('connecting')
  // Set when the server refused the stream (e.g. 503: no log source). Nothing retries until
  // the user presses the button, which bumps `attempt` and opens a fresh stream.
  const [failure, setFailure] = React.useState<ApiError | null>(null)
  const [attempt, setAttempt] = React.useState(0)
  const hasLive = !!live
  const buffer = React.useRef<LogLine[]>([])
  // Lines dropped from the buffer while paused (it keeps at most MAX_LINES).
  const dropped = React.useRef(0)
  const pausedRef = React.useRef(paused)
  pausedRef.current = paused
  const scroller = React.useRef<HTMLDivElement>(null)

  // Batch incoming lines per animation frame so a chatty service does not re-render per line.
  React.useEffect(() => {
    if (!hasLive) return
    setLines([])
    buffer.current = []
    dropped.current = 0
    setOmitted(0)
    setConn('connecting')
    setFailure(null)
    const seen = new SeenLines()
    let raf = 0
    const flush = () => {
      raf = 0
      if (pausedRef.current) {
        dropped.current += capBuffer(buffer.current, MAX_LINES)
        setPending(buffer.current.length)
        setOmitted(dropped.current)
        return
      }
      const batch = buffer.current
      buffer.current = []
      if (batch.length) setLines((l) => (l.length + batch.length > MAX_LINES ? [...l, ...batch].slice(-MAX_LINES) : [...l, ...batch]))
    }
    const s = streamLogs(
      org,
      svc.id,
      // A reconnect resumes after the last line shown instead of replaying the tail.
      { environment: env.id, instance: instance || undefined, tail: 200, since: () => seen.last },
      {
        onOpen: () => setConn('open'),
        onError: () => setConn('lost'),
        onFail: (e) => setFailure(e),
        onLine: (l) => {
          if (!seen.add(l)) return
          buffer.current.push(l)
          // Animation frames stop in a background tab; keep the buffer bounded without them.
          if (buffer.current.length >= 2 * MAX_LINES) {
            const n = capBuffer(buffer.current, MAX_LINES)
            if (pausedRef.current) dropped.current += n
          }
          if (!raf) raf = requestAnimationFrame(flush)
        },
      },
    )
    return () => {
      s.close()
      if (raf) cancelAnimationFrame(raf)
    }
  }, [org, svc.id, env.id, instance, hasLive, attempt])

  function resume() {
    setPaused(false)
    const batch = buffer.current
    buffer.current = []
    dropped.current = 0
    setPending(0)
    setOmitted(0)
    setLines((l) => [...l, ...batch].slice(-MAX_LINES))
  }

  const tagOf = React.useMemo(() => {
    const ids = new Map<string, number>()
    return (id: string) => {
      if (!ids.has(id)) ids.set(id, ids.size)
      return ids.get(id)!
    }
  }, [])

  const needle = query.trim().toLowerCase()
  const visible = React.useMemo(
    () => lines.filter((l) => (!stderrOnly || l.stderr) && (!needle || l.line.toLowerCase().includes(needle))),
    [lines, stderrOnly, needle],
  )

  React.useLayoutEffect(() => {
    const el = scroller.current
    if (el && follow) el.scrollTop = el.scrollHeight
  }, [visible, follow])

  const time = (iso: string) =>
    new Date(iso).toLocaleTimeString(lang === 'en' ? 'en-GB' : localeFor(lang), { hour12: false, hour: '2-digit', minute: '2-digit', second: '2-digit' })

  if (deps.isSuccess && !live) {
    return (
      <Card>
        <EmptyState icon={TerminalSquare} title={t.logs.emptyTitle} body={t.logs.emptyBody} />
      </Card>
    )
  }

  if (failure) {
    const unavailable = failure.code === 'unavailable'
    return (
      <Card>
        <EmptyState
        icon={CloudOff}
        title={t.logs.unavailableTitle}
        body={unavailable ? t.logs.unavailableBody : errorText(t, failure)}
        action={
          <Button onClick={() => setAttempt((n) => n + 1)}>
            <RefreshCw />
            {t.common.retry}
          </Button>
        }
        />
      </Card>
    )
  }

  return (
    <div className="flex flex-col gap-3">
      <div className="flex flex-col gap-2 sm:flex-row sm:flex-wrap sm:items-center">
        <IconInput
          icon={<Search />}
          wrapperClassName="sm:w-72"
          placeholder={t.logs.search}
          value={query}
          onChange={(e) => setQuery(e.target.value)}
          aria-label={t.logs.search}
        />
        <NativeSelect inputSize="md" value={instance} onChange={(e) => setInstance(e.target.value)} className="sm:w-44" aria-label={t.logs.allInstances}>
          <option value="">{t.logs.allInstances}</option>
          {instances.map((i) => (
            <option key={i.id} value={i.id}>
              {shortId(i.id)}
            </option>
          ))}
        </NativeSelect>
        <div className="flex flex-wrap items-center gap-x-4 gap-y-2 sm:ml-auto">
          <label className="inline-flex cursor-pointer items-center gap-2 text-base text-subtitle">
            <Switch checked={stderrOnly} onCheckedChange={setStderrOnly} />
            {t.logs.stderrOnly}
          </label>
          <label className="inline-flex cursor-pointer items-center gap-2 text-base text-subtitle">
            <Switch checked={follow} onCheckedChange={setFollow} />
            {t.logs.autoScroll}
          </label>
          <div className="ml-auto flex items-center gap-1 sm:ml-0">
            <CopyButton
              value={visible.map((l) => `${l.at} [${l.instance_id}] ${l.stderr ? 'stderr' : 'stdout'} ${l.line}`).join('\n')}
              label={t.logs.copyVisible}
            />
            <Button size="sm" variant={paused ? 'primary' : 'secondary'} onClick={() => (paused ? resume() : setPaused(true))}>
              {paused ? <Play /> : <Pause />}
              {paused ? t.logs.resume : t.logs.pause}
            </Button>
            <Button size="icon-sm" variant="ghost" onClick={() => setLines([])} aria-label={t.logs.clear} title={t.logs.clear}>
              <Eraser />
            </Button>
          </div>
        </div>
      </div>

      <div className="overflow-hidden rounded-lg border border-term-border bg-term-bg shadow-card">
        <div className="flex h-10 items-center justify-between gap-3 border-b border-term-border px-3.5 font-mono text-xs text-term-muted">
          <span className="inline-flex items-center gap-2 text-term-fg">
            <Dot tone={conn === 'open' ? 'ok' : conn === 'lost' ? 'danger' : 'progress'} pulse={conn !== 'lost'} />
            {conn === 'open' ? t.logs.connected : conn === 'lost' ? t.deployments.reconnecting : t.logs.connecting}
          </span>
          <span className="tabular-nums">{t.logs.lines(visible.length)}</span>
        </div>
        <div
          ref={scroller}
          onPointerDown={() => {
            pausedRef.current = true
            setPaused(true)
            setFollow(false)
          }}
          onWheel={(e) => {
            if (e.deltaY < 0 && follow) setFollow(false)
          }}
          className="h-[min(62vh,560px)] select-text overflow-auto py-2 font-mono text-[12px] leading-[1.65] [scrollbar-color:var(--term-border)_transparent] [scrollbar-width:thin]"
          role="log"
          aria-live="off"
        >
          {visible.length === 0 ? (
            <div className="grid h-full place-items-center font-sans text-base text-term-muted">
              {lines.length ? t.logs.noMatch : t.logs.connecting}
            </div>
          ) : (
            visible.map((l, i) => (
              <div
                key={i}
                className={cn(
                  'flex gap-3 border-l-2 border-transparent px-3.5 hover:bg-white/5',
                  l.stderr && 'border-term-err bg-[rgb(247_110_102/0.07)]',
                )}
              >
                <span className="shrink-0 select-none tabular-nums text-term-muted">{time(l.at)}</span>
                <span className="hidden shrink-0 select-none sm:inline" style={{ color: TAG_COLORS[tagOf(l.instance_id) % TAG_COLORS.length] }}>
                  {shortId(l.instance_id).slice(0, 6)}
                </span>
                <span className={cn('min-w-0 whitespace-pre-wrap break-all', l.stderr ? 'text-term-err' : 'text-term-fg')}>
                  <Highlight text={l.line} needle={needle} />
                </span>
              </div>
            ))
          )}
        </div>
        {(paused || !follow) && (
          <div className="flex items-center justify-between gap-3 border-t border-term-border px-3.5 py-2 font-mono text-xs text-term-muted">
            <span>
              {paused ? t.logs.paused(pending) : ''}
              {paused && omitted > 0 ? ` · ${t.logs.omitted(omitted)}` : ''}
            </span>
            <Button
              size="sm"
              variant="ghost"
              className="font-sans text-term-fg hover:bg-white/10 hover:text-white"
              onClick={() => {
                if (paused) resume()
                setFollow(true)
              }}
            >
              <ArrowDownToLine />
              {t.logs.autoScroll}
            </Button>
          </div>
        )}
      </div>
    </div>
  )
}

function Highlight({ text, needle }: { text: string; needle: string }) {
  if (!needle) return <>{text}</>
  const out: React.ReactNode[] = []
  const lower = text.toLowerCase()
  let i = 0
  let k = 0
  while (i < text.length) {
    const j = lower.indexOf(needle, i)
    if (j < 0) {
      out.push(text.slice(i))
      break
    }
    if (j > i) out.push(text.slice(i, j))
    out.push(
      <mark key={k++} className="rounded-[3px] bg-[rgb(240_160_67/0.35)] [color:inherit]">
        {text.slice(j, j + needle.length)}
      </mark>,
    )
    i = j + needle.length
  }
  return <>{out}</>
}

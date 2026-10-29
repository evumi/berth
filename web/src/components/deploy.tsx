import * as React from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Check, X } from 'lucide-react'
import { streamDeployment } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { Deployment, DeploymentDetail, DeployEvent, DeployStatus, List } from '@/lib/types'
import { PIPELINE, isTerminal } from '@/lib/types'
import { cn } from '@/lib/utils'
import { useT, fmtDuration } from '@/i18n'

/**
 * Follows a deployment over SSE while it is not terminal and writes every update into the
 * Query cache (deployment detail + the service's deployment list), so every view stays in sync.
 * Returns the live build log text and connection state.
 */
export function useDeploymentStream(org: string, dep: Deployment | undefined) {
  const qc = useQueryClient()
  const [log, setLog] = React.useState('')
  // 'polling': the server refused the stream (e.g. 503), so the detail is refetched instead.
  const [conn, setConn] = React.useState<'idle' | 'open' | 'lost' | 'polling'>('idle')
  const active = !!dep && !isTerminal(dep.status)
  const id = dep?.id
  const svc = dep?.service_id
  const env = dep?.environment_id

  React.useEffect(() => {
    if (!active || !id || !svc || !env) return
    setLog('')
    setConn('idle')
    const patch = (fn: (d: Deployment) => Deployment) => {
      qc.setQueryData<DeploymentDetail>(qk.deployment(org, id), (old) => (old ? { ...old, deployment: fn(old.deployment) } : old))
      qc.setQueryData<List<Deployment>>(qk.deployments(org, svc, env), (old) =>
        old ? { ...old, items: old.items.map((d) => (d.id === id ? fn(d) : d)) } : old,
      )
    }
    let poll: ReturnType<typeof setInterval> | undefined
    const s = streamDeployment(org, id, {
      onOpen: () => {
        // The server replays the stored build log from the start on every connect.
        setLog('')
        setConn('open')
        // SSE replays logs, but not events that happened before connecting or reconnecting.
        // Keep an in-flight initial read instead of cancelling it for a duplicate request.
        void qc.invalidateQueries({ queryKey: qk.deployment(org, id), exact: true }, { cancelRefetch: false })
      },
      onError: () => setConn('lost'),
      onFail: () => {
        setConn('polling')
        poll = setInterval(() => {
          void qc.invalidateQueries({ queryKey: qk.deployment(org, id) })
          void qc.invalidateQueries({ queryKey: qk.deployments(org, svc, env) })
        }, 5_000)
      },
      onStatus: ({ status, error }) => {
        setConn('open')
        patch((d) => ({ ...d, status, error: error ?? d.error, finished_at: isTerminal(status) ? new Date().toISOString() : d.finished_at }))
        if (isTerminal(status)) {
          // The server knows more now (instances, superseded rows, domains, readiness).
          void qc.invalidateQueries({ queryKey: qk.deployment(org, id) })
          void qc.invalidateQueries({ queryKey: ['org', org, 'service', svc] })
          void qc.invalidateQueries({ queryKey: ['org', org, 'project'] })
        }
      },
      onEvent: (ev) =>
        qc.setQueryData<DeploymentDetail>(qk.deployment(org, id), (old) =>
          old && !old.events.some((e) => e.at === ev.at && e.message === ev.message) ? { ...old, events: [...old.events, ev] } : old,
        ),
      onBuildLog: (chunk) => setLog((l) => (l.length > 1_000_000 ? l.slice(-800_000) : l) + chunk),
    })
    return () => {
      s.close()
      clearInterval(poll)
    }
  }, [active, id, svc, env, org, qc])

  return { log, conn, active }
}

/** The deployment pipeline as a segmented bar with per-step timings; the current step animates. */
export function DeployProgress({
  deployment,
  events,
  skipBuild,
}: {
  deployment: Deployment
  events: DeployEvent[]
  skipBuild?: boolean
}) {
  const t = useT()
  const status = deployment.status
  const pipeline = deployment.status === 'dispatching' || deployment.status === 'waiting_runner' || deployment.status === 'artifact_ready' || events.some(e => e.status === 'dispatching' || e.status === 'waiting_runner' || e.status === 'artifact_ready')
    ? ['queued', 'dispatching', 'waiting_runner', 'building', 'artifact_ready', 'starting', 'healthy', 'switching', 'live'] as readonly DeployStatus[] : PIPELINE
  const failed = status === 'failed' || status === 'cancelled'
  // Where did it stop? The last pipeline step reached before failing.
  const reached = React.useMemo(() => {
    let idx = pipeline.indexOf(status)
    if (idx >= 0) return idx
    if (status === 'superseded' || status === 'rolled_back') return pipeline.length - 1
    for (const e of [...events].reverse()) {
      const i = e.status ? pipeline.indexOf(e.status) : -1
      if (i >= 0) return i
    }
    return 0
  }, [status, events, pipeline])
  const at = (s: DeployStatus) => events.find((e) => e.status === s)?.at
  const steps = pipeline.filter((s) => !(skipBuild && s === 'building'))
  // One thin segment per step, label and timing underneath (left aligned), like a progress bar
  // split into phases. The colour carries the state; only the current step animates.
  // Phones: six labels do not fit, so the bar stands alone with one summary line under it.
  const curIdx = steps.findIndex((s) => pipeline.indexOf(s) >= reached)
  const cur = steps[curIdx === -1 ? steps.length - 1 : curIdx] ?? ('queued' as DeployStatus)
  const finished = status === 'live' || status === 'superseded' || status === 'rolled_back'
  const curStart = at(cur)
  return (
    <div className="flex flex-col gap-2">
      <ol className="grid gap-x-1.5" style={{ gridTemplateColumns: `repeat(${steps.length}, minmax(0, 1fr))` }}>
        {steps.map((s) => {
          const idx = pipeline.indexOf(s)
          const done = idx < reached || (idx === reached && (status === 'live' || status === 'superseded' || status === 'rolled_back'))
          const current = idx === reached && !done
          const bad = current && failed
          const start = at(s)
          const nextAt = pipeline.slice(idx + 1)
            .map((n) => at(n))
            .find(Boolean)
          const took = start && nextAt ? Date.parse(nextAt) - Date.parse(start) : undefined
          const state = bad ? t.status[status] : done ? t.deployments.stepDone : current ? t.deployments.stepCurrent : t.deployments.stepPending
          return (
            <li key={s} className="flex min-w-0 flex-col gap-2" aria-current={current ? 'step' : undefined} aria-label={`${t.status[s]}: ${state}`}>
              <span className="relative block h-1 overflow-hidden rounded-full bg-fill" aria-hidden>
                <span
                  className={cn(
                    'absolute inset-0 origin-left rounded-full transition-[transform,background-color] duration-500 ease-out',
                    bad ? 'bg-danger' : done ? 'bg-title' : 'progress-stripes bg-info',
                  )}
                  style={{ transform: `scaleX(${done || current ? 1 : 0})` }}
                />
              </span>
              <span className="flex min-w-0 flex-col max-sm:hidden">
                <span
                  className={cn(
                    'flex min-w-0 items-center gap-1 text-xs font-medium',
                    bad ? 'text-danger-fg' : done || current ? 'text-title' : 'text-description',
                  )}
                >
                  {bad ? (
                    <X className="size-3 shrink-0" strokeWidth={3} />
                  ) : current ? (
                    <span className="size-1.5 shrink-0 animate-dot rounded-full bg-info" />
                  ) : done ? (
                    <Check className="size-3 shrink-0 text-description" strokeWidth={3} />
                  ) : null}
                  <span className="truncate">{bad ? t.status[status] : t.status[s]}</span>
                </span>
                <span className="h-4 truncate font-desc text-[11px] tabular-nums text-description">
                  {took !== undefined ? fmtDuration(t, took) : current && !bad && start ? <Elapsed since={start} /> : ''}
                </span>
              </span>
            </li>
          )
        })}
      </ol>
      <p className={cn('flex items-center gap-1.5 text-xs font-medium sm:hidden', failed ? 'text-danger-fg' : 'text-title')}>
        {failed ? (
          <X className="size-3 shrink-0" strokeWidth={3} />
        ) : finished ? (
          <Check className="size-3 shrink-0 text-description" strokeWidth={3} />
        ) : (
          <span className="size-1.5 shrink-0 animate-dot rounded-full bg-info" />
        )}
        <span>{failed ? `${t.status[status]} · ${t.status[cur]}` : finished ? t.status[status] : t.status[cur]}</span>
        {!failed && !finished && curStart && (
          <span className="font-desc font-normal tabular-nums text-description">
            · <Elapsed since={curStart} />
          </span>
        )}
        <span className="ml-auto font-desc font-normal tabular-nums text-description">
          {finished ? steps.length : Math.max(curIdx, 0) + 1}/{steps.length}
        </span>
      </p>
    </div>
  )
}

function Elapsed({ since }: { since: string }) {
  const t = useT()
  const [now, setNow] = React.useState(() => Date.now())
  React.useEffect(() => {
    const i = setInterval(() => setNow(Date.now()), 1000)
    return () => clearInterval(i)
  }, [])
  return <>{fmtDuration(t, now - Date.parse(since))}</>
}

/**
 * Terminal-style log with line numbers; sticks to the bottom while new text arrives. `filter`
 * keeps only the lines that contain it (case-insensitive), with their original numbers, and
 * marks the matches.
 */
export function TerminalLog({
  text,
  className,
  follow = true,
  filter = '',
  emptyText,
}: {
  text: string
  className?: string
  follow?: boolean
  filter?: string
  emptyText?: string
}) {
  const ref = React.useRef<HTMLDivElement>(null)
  const stick = React.useRef(true)
  const lines = React.useMemo(() => text.replace(/\n$/, '').split('\n'), [text])
  const needle = filter.trim().toLowerCase()
  const shown = React.useMemo(
    () => lines.map((l, i) => [i, l] as const).filter(([, l]) => !needle || l.toLowerCase().includes(needle)),
    [lines, needle],
  )
  React.useLayoutEffect(() => {
    const el = ref.current
    if (el && follow && !needle && stick.current) el.scrollTop = el.scrollHeight
  }, [lines, follow, needle])
  return (
    <div
      ref={ref}
      onScroll={(e) => {
        const el = e.currentTarget
        stick.current = el.scrollHeight - el.scrollTop - el.clientHeight < 24
      }}
      className={cn(
        'overflow-auto rounded-md border border-term-border bg-term-bg py-2.5 font-mono text-[12px] leading-[1.65] text-term-fg [scrollbar-color:var(--term-border)_transparent] [scrollbar-width:thin]',
        className,
      )}
    >
      {shown.length === 0 && emptyText ? (
        <p className="px-4 py-6 text-center font-desc text-sm text-term-muted">{emptyText}</p>
      ) : (
        <table className="w-full border-collapse">
          <tbody>
            {shown.map(([i, l]) => {
              // Deployment log sections ("==> Build", "==> Deploy", "==> Live") and the instance
              // prefix of container output ("[ab12cd34] ") are plain text from the panel.
              const section = l.startsWith('==> ')
              const inst = !needle && !section ? /^\[[a-z0-9]{1,12}\] /.exec(l)?.[0] : undefined
              return (
                <tr key={i} className={cn('hover:bg-white/5', section && i > 0 && 'border-t border-term-border')}>
                  <td className={cn('w-10 select-none pl-3 pr-3 text-right align-top text-term-muted tabular-nums', section && i > 0 && 'pt-1.5')}>{i + 1}</td>
                  <td
                    className={cn(
                      'whitespace-pre-wrap break-all pr-4',
                      section && 'font-semibold',
                      section && (l === '==> Failed' ? 'text-term-err' : 'text-white'),
                      section && i > 0 && 'pt-1.5',
                      !section && /\b(error|failed)\b/i.test(l) && 'text-term-err',
                      !section && /\bwarn(ing)?\b/i.test(l) && 'text-[#f0a043]',
                    )}
                  >
                    {needle ? (
                      <Highlight text={l} needle={needle} />
                    ) : inst ? (
                      <>
                        <span className="text-term-muted">{inst}</span>
                        {l.slice(inst.length)}
                      </>
                    ) : (
                      l || ' '
                    )}
                  </td>
                </tr>
              )
            })}
          </tbody>
        </table>
      )}
    </div>
  )
}

function Highlight({ text, needle }: { text: string; needle: string }) {
  const parts: React.ReactNode[] = []
  const lower = text.toLowerCase()
  let at = 0
  for (let i = lower.indexOf(needle); i >= 0; i = lower.indexOf(needle, at)) {
    if (i > at) parts.push(text.slice(at, i))
    parts.push(
      <mark key={i} className="rounded-[3px] bg-[#f0a043]/35 text-term-fg">
        {text.slice(i, i + needle.length)}
      </mark>,
    )
    at = i + needle.length
  }
  parts.push(text.slice(at))
  return <>{parts}</>
}

export function useDeploymentDetail(org: string, id: string | undefined) {
  return useQuery({ ...q.deployment(org, id ?? ''), enabled: !!id })
}

export function deployDuration(t: ReturnType<typeof useT>, d: Deployment): string | null {
  if (!d.started_at && !d.created_at) return null
  const start = Date.parse(d.started_at || d.created_at)
  const end = d.finished_at ? Date.parse(d.finished_at) : NaN
  if (Number.isNaN(end) || end <= 0) return null
  return fmtDuration(t, end - start)
}

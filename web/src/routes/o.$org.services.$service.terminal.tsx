import * as React from 'react'
import { createFileRoute } from '@tanstack/react-router'
import { useQuery } from '@tanstack/react-query'
import { Terminal, type TerminalHandle } from '@wterm/react'
import type { GhosttyCore } from '@wterm/ghostty'
import { Activity, Link2Off, Lock, Plug, RotateCw, ServerOff, SquareTerminal } from 'lucide-react'
import { q } from '@/lib/queries'
import { canUseTerminal, openTerminal, type Shell, type TerminalErrorCode, type TerminalSession } from '@/lib/terminal'
import { loadTerminalCore } from '@/lib/terminal-core'
import { type CursorKeeper, keepCursor } from '@/lib/terminal-cursor'
import { useResolvedTheme } from '@/lib/theme'
import type { ServiceInstance } from '@/lib/types'
import { cn, shortId } from '@/lib/utils'
import { useT } from '@/i18n'
import { useServiceEnv } from '@/components/service-ctx'
import { useEffectiveProjectRole } from '@/components/shell'
import { Dot } from '@/components/common'
import { InstanceDiagnosticsView } from '@/components/instance-diagnostics'
import { Button } from '@/components/ui/button'
import { NativeSelect } from '@/components/ui/input'
import { Card, Tile } from '@/components/ui/card'
import { Callout, EmptyState, Skeleton } from '@/components/ui/feedback'

export const Route = createFileRoute('/o/$org/services/$service/terminal')({
  component: TerminalTab,
})

function TerminalTab() {
  React.useEffect(() => {
    void import('@wterm/dom/src/terminal.css')
  }, [])
  const t = useT()
  const { org, svc, env } = useServiceEnv()
  const role = useEffectiveProjectRole(org, svc.project_id)
  const orgQ = useQuery(q.org(org))
  if (role !== 'owner' && !orgQ.data) return <Skeleton className="h-64 w-full rounded-xl" />
  if (!canUseTerminal(role, orgQ.data, env.kind)) {
    return (
      <Card>
        <EmptyState icon={Lock} title={t.terminal.deniedTitle} body={role === 'viewer' ? t.terminal.deniedViewer : t.terminal.deniedMember} />
      </Card>
    )
  }
  // A new service or environment is a new picker and a new session.
  return <TerminalPanel key={`${svc.id}:${env.id}`} org={org} service={svc.id} env={env.id} />
}

type Phase = 'idle' | 'connecting' | 'open' | 'exited' | 'error' | 'closed'

// JetBrains Mono at 13px: about 7.8 px per cell and 17 px per row. Only the first guess; the
// terminal measures itself once mounted and sends the real size.
function estimateSize(el: HTMLElement | null) {
  const w = el?.clientWidth ?? 800
  const h = el?.clientHeight ?? 420
  return { cols: Math.max(20, Math.floor((w - 24) / 7.8)), rows: Math.max(5, Math.floor((h - 20) / 17)) }
}

function TerminalPanel({ org, service, env }: { org: string; service: string; env: string }) {
  const t = useT()
  const instancesQ = useQuery(q.instances(org, service, env))
  // Database proxy containers do not support terminal access.
  const instances = (instancesQ.data?.items ?? []).filter((i) => i.role !== 'proxy')
  const [picked, setPicked] = React.useState('')
  const [shell, setShell] = React.useState<Shell>('')
  const instance: ServiceInstance | undefined =
    instances.find((i) => i.id === picked) ?? instances.find((i) => i.node_online) ?? instances[0]

  // The diagnostics view needs no shell; it is offered beside the terminal and where no_shell ends a session.
  const [showDiag, setShowDiag] = React.useState(false)
  const [phase, setPhase] = React.useState<Phase>('idle')
  const [attempt, setAttempt] = React.useState(0)
  const [mounted, setMounted] = React.useState(false) // the session of this attempt started
  const [exitCode, setExitCode] = React.useState<number | null>(null)
  const [error, setError] = React.useState<TerminalErrorCode | null>(null)
  const [shellName, setShellName] = React.useState('')
  const [size, setSize] = React.useState<{ cols: number; rows: number } | null>(null)
  // The size the core starts with: the box's, measured when a session is opened.
  const [initialSize, setInitialSize] = React.useState({ cols: 80, rows: 24 })
  const printFirst = React.useRef<(() => void) | null>(null)
  const printTimer = React.useRef(0)
  const session = React.useRef<TerminalSession | null>(null)
  const term = React.useRef<TerminalHandle | null>(null)
  const termReady = React.useRef(false)
  const pending = React.useRef<Uint8Array[]>([]) // output that arrived before the terminal
  const box = React.useRef<HTMLDivElement>(null)
  const sessionInstance = React.useRef<ServiceInstance | undefined>(undefined)
  // The Ghostty core of this attempt; 'builtin' when it failed or timed out and wterm's own core
  // stands in, so a blocked or stale WASM asset never costs the user their shell.
  const [core, setCore] = React.useState<GhosttyCore | 'builtin' | null>(null)
  const coreAttempt = React.useRef(0)
  // A core that finishes loading after the panel is gone is disposed, not kept.
  React.useEffect(() => () => {
    coreAttempt.current = -1
  }, [])
  // A core is released after the terminal that used it is gone (children unmount first).
  React.useEffect(() => () => {
    if (core && core !== 'builtin') core.dispose()
  }, [core])

  // Theme tokens are CSS variables; re-read them so the core's default colors (what OSC 10/11
  // queries answer, what OSC 110/111 restore) follow a light/dark switch mid-session.
  const scheme = useResolvedTheme()
  React.useEffect(() => {
    term.current?.instance?.setThemeColors(null)
  }, [scheme])

  const stop = React.useCallback(() => {
    clearTimeout(printTimer.current)
    session.current?.close()
    session.current = null
  }, [])
  React.useEffect(() => () => {
    stop()
    sessionInstance.current = undefined
  }, [stop])

  // The cursor is kept through a resize (lib/terminal-cursor). The mark has to be taken before
  // the terminal resizes its grid, so this observer is created first: observers of one element
  // are notified in the order they were made, and the terminal makes its own when it mounts.
  const keeper = React.useRef<CursorKeeper | null>(null)
  React.useEffect(() => {
    keeper.current = core && core !== 'builtin' ? keepCursor(core) : null
    return () => {
      keeper.current?.forget()
      keeper.current = null
    }
  }, [core])
  // The box is not there while the instances load, so the observer follows the element.
  const [boxEl, setBoxEl] = React.useState<HTMLDivElement | null>(null)
  React.useEffect(() => {
    if (!boxEl) return
    let forget = 0
    const observer = new ResizeObserver(() => {
      if (!termReady.current) return
      const k = keeper.current
      k?.mark()
      // The terminal resizes its grid in this same round of observers, or not at all (a few
      // pixels change nothing). A mark it did not use must not wait for some later resize: the
      // cursor will have moved on by then.
      clearTimeout(forget)
      forget = window.setTimeout(() => k?.forget(), 0)
    })
    observer.observe(boxEl)
    return () => {
      clearTimeout(forget)
      observer.disconnect()
    }
  }, [boxEl])

  function connect() {
    if (!instance) return
    stop()
    sessionInstance.current = instance
    const n = attempt + 1
    setAttempt(n)
    setPhase('connecting')
    setError(null)
    setExitCode(null)
    setMounted(false)
    setSize(null)
    setCore(null)
    termReady.current = false
    clearTimeout(printTimer.current)
    printFirst.current = null
    pending.current = []
    // Fetch the emulator while the socket handshakes; only the latest attempt keeps its core.
    coreAttempt.current = n
    loadTerminalCore().then(
      (c) => {
        if (coreAttempt.current === n) setCore(c)
        else c.dispose()
      },
      (err: unknown) => {
        console.warn('terminal: Ghostty core unavailable, using the built-in core', err)
        if (coreAttempt.current === n) setCore('builtin')
      },
    )
    const guess = estimateSize(box.current)
    setInitialSize(guess)
    const s = openTerminal(org, instance.id, { ...guess, shell }, {
      onReady: (sh) => {
        if (session.current !== s) return
        setShellName(sh)
        setPhase('open')
        // The terminal (and its WASM core) is created only for a session that really started.
        setMounted(true)
      },
      onOutput: (data) => {
        if (session.current !== s) return
        if (termReady.current) term.current?.write(data)
        else pending.current.push(data)
      },
      onExit: (code) => {
        if (session.current !== s) return
        setExitCode(code)
        setPhase('exited')
        session.current = null
      },
      onError: (code) => {
        if (session.current !== s) return
        setError(code)
        setPhase('error')
        session.current = null
      },
    })
    session.current = s
  }

  function disconnect() {
    stop()
    sessionInstance.current = undefined
    setPhase('closed')
  }

  const active = phase === 'connecting' || phase === 'open'
  const showTerm = mounted && core !== null
  const shown = sessionInstance.current ?? instance
  const diagInstance = (active ? sessionInstance.current : undefined) ?? instance

  if (instancesQ.isPending) return <Skeleton className="h-64 w-full rounded-xl" />
  if (!instances.length && !active && !mounted) {
    return (
      <Card>
        <EmptyState icon={SquareTerminal} title={t.terminal.noInstancesTitle} body={t.terminal.noInstancesBody} />
      </Card>
    )
  }

  const status =
    phase === 'open'
      ? t.terminal.connected
      : phase === 'connecting'
        ? t.terminal.connecting
        : phase === 'exited' && exitCode !== null
          ? t.terminal.exitedShort(exitCode)
          : phase === 'idle'
            ? t.terminal.idle
            : t.terminal.closed
  const tone = phase === 'open' ? 'ok' : phase === 'connecting' ? 'progress' : phase === 'error' ? 'danger' : 'neutral'

  return (
    <div className="flex flex-col gap-3">
      <Callout tone="warn" className="items-center">
        <span data-testid="terminal-warning">{t.terminal.warning}</span>
      </Callout>
      <div className="flex flex-col gap-2 sm:flex-row sm:flex-wrap sm:items-center">
        <NativeSelect
          inputSize="md"
          aria-label={t.terminal.instance}
          value={instance?.id ?? ''}
          disabled={active}
          onChange={(e) => {
            sessionInstance.current = undefined
            setPicked(e.target.value)
          }}
          className="sm:w-72"
        >
          {instances.map((i) => (
            <option key={i.id} value={i.id}>
              {shortId(i.id)} · {i.node_name || shortId(i.node_id)}
              {i.role ? ` · ${t.cluster[i.role]}${i.member !== undefined ? ` #${i.member}` : ''}` : ''}
              {i.node_online ? '' : ` (${t.terminal.nodeOffline})`}
              {i.node_online && i.state === 'healthy' && (i.routed === false || i.health_reason) ? ` (${i.health_reason ? t.deployments.instanceUnhealthy : t.terminal.notServing})` : ''}
            </option>
          ))}
        </NativeSelect>
        <NativeSelect inputSize="md" aria-label={t.terminal.shell} value={shell} disabled={active} onChange={(e) => setShell(e.target.value as Shell)} className="sm:w-36">
          <option value="">{t.terminal.shellAuto}</option>
          <option value="sh">/bin/sh</option>
          <option value="bash">/bin/bash</option>
          <option value="ash">/bin/ash</option>
        </NativeSelect>
        <div className="flex gap-2 sm:ml-auto">
          <Button variant="outline" className="bg-surface" onClick={() => setShowDiag((v) => !v)} disabled={!diagInstance} aria-pressed={showDiag} data-testid="diagnostics-toggle">
            <Activity />
            {showDiag ? t.diagnostics.hide : t.diagnostics.open}
          </Button>
          {active ? (
            <>
              <Button variant="outline" className="bg-surface" onClick={connect}>
                <RotateCw />
                {t.terminal.reconnect}
              </Button>
              <Button onClick={disconnect}>
                <Link2Off />
                {t.terminal.close}
              </Button>
            </>
          ) : (
            <Button variant="primary" onClick={connect} disabled={!instance}>
              {phase === 'idle' ? <Plug /> : <RotateCw />}
              {phase === 'idle' ? t.terminal.connect : t.terminal.reconnect}
            </Button>
          )}
        </div>
      </div>

      {/* The terminal sits in the page as a recessed panel: a hairline, no shadow, no tinted bars.
          Before the first session it is an empty well; the status line appears with a session. */}
      <div className={cn('overflow-hidden rounded-xl border border-border-light text-[var(--tty-fg)] dark:border-term-border', phase === 'idle' ? 'bg-fill-weak' : 'bg-[var(--tty-bg)]')}>
        {phase !== 'idle' && (
          <div className="flex h-10 items-center justify-between gap-3 border-b border-border-light px-3.5 font-mono text-xs text-[var(--tty-8)] dark:border-term-border">
            <span className="inline-flex min-w-0 items-center gap-2 text-[var(--tty-fg)]" data-testid="terminal-status">
              <Dot tone={tone} pulse={phase === 'connecting'} />
              <span className="truncate">
                {status}
                {shown ? ` · ${shortId(shown.id)}` : ''}
                {shellName && mounted ? ` · ${shellName}` : ''}
              </span>
            </span>
            {size && mounted && <span className="shrink-0 tabular-nums">{`${size.cols}×${size.rows}`}</span>}
          </div>
        )}
        <div
          ref={(el) => {
            box.current = el
            setBoxEl(el)
          }}
          className="relative h-[min(64vh,600px)] min-h-72"
        >
          {showTerm && (
            <Terminal
              key={attempt}
              ref={term}
              core={core === 'builtin' ? undefined : core}
              autoResize
              cursorBlink
              className="berth-tty"
              aria-label={t.service.tabs.terminal}
              cols={initialSize.cols}
              rows={initialSize.rows}
              onReady={(wt) => {
                // The widget fits itself to its box right after it reports ready. Output printed
                // before that fit is reflowed by it, and when the box is narrower than the size
                // the core started with, libghostty leaves the cursor on the wrong column: typed
                // text then lands on top of the prompt. So the core starts at the box's size and
                // the session's first output is printed only once the fit has happened.
                let printed = false
                const print = () => {
                  if (printed) return
                  printed = true
                  termReady.current = true
                  // Kept, not drained: a remount (React dev mounts twice) re-initializes the
                  // shared core, and the new instance must replay what the session printed.
                  for (const p of pending.current) wt.write(p)
                  setSize({ cols: wt.cols, rows: wt.rows })
                  session.current?.resize(wt.cols, wt.rows)
                  wt.focus()
                }
                printFirst.current = print
                // No fit follows when the first guess was already right. A timer, not a frame
                // callback: a tab in the background gets no frames. It belongs to this session:
                // a reconnect clears it, or it would mark the next one ready before it is.
                clearTimeout(printTimer.current)
                printTimer.current = window.setTimeout(print, 60)
              }}
              onResize={(cols, rows) => {
                const back = keeper.current?.restore(cols, rows)
                if (back) term.current?.write(back)
                setSize({ cols, rows })
                session.current?.resize(cols, rows)
                printFirst.current?.()
              }}
              onData={(d) => session.current?.send(d)}
            />
          )}
          {!showTerm && (
            <div className="absolute inset-0 grid place-items-center p-6 text-center">
              {phase === 'error' && error && !mounted ? (
                <ErrorPanel code={error} onRetry={connect} onDiagnostics={() => setShowDiag(true)} />
              ) : phase === 'idle' ? (
                <EmptyState icon={SquareTerminal} title={t.terminal.idle} body={t.terminal.pickHint} className="p-0" />
              ) : (
                <p className="max-w-md font-desc text-base text-[var(--tty-8)]">
                  {/* While the core loads, an ended session says so instead of "connecting". */}
                  {active ? t.terminal.connecting : status}
                </p>
              )}
            </div>
          )}
        </div>
        {mounted && (phase === 'exited' || phase === 'error' || phase === 'closed') && (
          <div
            role="status"
            className="flex flex-wrap items-center justify-between gap-2 border-t border-border-light px-3.5 py-1.5 text-sm dark:border-term-border"
          >
            <span className={cn('font-mono text-xs', phase === 'error' ? 'text-danger-fg' : 'text-[var(--tty-8)]')} data-testid="terminal-ended">
              {phase === 'exited' && exitCode !== null ? t.terminal.exited(exitCode) : phase === 'error' && error ? t.terminal.errors[error] : t.terminal.closed}
            </span>
            <Button size="sm" variant="ghost" onClick={connect}>
              <RotateCw />
              {t.terminal.reconnect}
            </Button>
          </div>
        )}
      </div>
      <p className="font-desc text-xs text-description">{t.terminal.limits}</p>
      {showDiag && diagInstance && (
        <InstanceDiagnosticsView
          key={diagInstance.id}
          org={org}
          instanceId={diagInstance.id}
          noShell={phase === 'error' && error === 'no_shell' && sessionInstance.current?.id === diagInstance.id}
        />
      )}
    </div>
  )
}

function ErrorPanel({ code, onRetry, onDiagnostics }: { code: TerminalErrorCode; onRetry: () => void; onDiagnostics: () => void }) {
  const t = useT()
  const Icon = code === 'node_offline' || code === 'unavailable' ? ServerOff : code === 'forbidden' ? Lock : Link2Off
  return (
    <div role="alert" className="flex max-w-md flex-col items-center gap-3" data-testid="terminal-error">
      <Tile tone="danger">
        <Icon strokeWidth={1.8} />
      </Tile>
      <p className="font-desc text-base text-[var(--tty-fg)]">{t.terminal.errors[code]}</p>
      <div className="flex flex-wrap justify-center gap-2">
        {code === 'no_shell' && (
          <Button size="sm" variant="primary" onClick={onDiagnostics} data-testid="no-shell-diagnostics">
            <Activity />
            {t.terminal.diagnosticsFromError}
          </Button>
        )}
        <Button size="sm" variant="secondary" onClick={onRetry}>
          <RotateCw />
          {t.common.retry}
        </Button>
      </div>
    </div>
  )
}

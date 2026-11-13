import * as React from 'react'
import { createFileRoute } from '@tanstack/react-router'
import { useQuery } from '@tanstack/react-query'
import { Terminal, type TerminalHandle } from '@wterm/react'
import type { GhosttyCore } from '@wterm/ghostty'
import { Link2Off, Lock, Plug, RotateCw, ServerOff, SquareTerminal } from 'lucide-react'
import { q } from '@/lib/queries'
import { canUseTerminal, openTerminal, type Shell, type TerminalErrorCode, type TerminalSession } from '@/lib/terminal'
import { loadTerminalCore } from '@/lib/terminal-core'
import { useResolvedTheme } from '@/lib/theme'
import type { ServiceInstance } from '@/lib/types'
import { cn, shortId } from '@/lib/utils'
import { useT } from '@/i18n'
import { useServiceEnv } from '@/components/service-ctx'
import { useOrgRole } from '@/components/shell'
import { Dot } from '@/components/common'
import { Button } from '@/components/ui/button'
import { NativeSelect } from '@/components/ui/input'
import { Card } from '@/components/ui/card'
import { Callout, EmptyState } from '@/components/ui/feedback'

export const Route = createFileRoute('/o/$org/services/$service/terminal')({
  component: TerminalTab,
})

function TerminalTab() {
  const t = useT()
  const { org, svc, env } = useServiceEnv()
  const role = useOrgRole(org)
  const orgQ = useQuery(q.org(org))
  if (role !== 'owner' && !orgQ.data) return <div className="h-64 animate-skeleton rounded-lg border border-border-light bg-fill-weak" />
  if (!canUseTerminal(role, orgQ.data)) {
    return (
      <Card>
        <EmptyState icon={Lock} title={t.terminal.deniedTitle} body={role === 'viewer' ? t.terminal.deniedViewer : t.terminal.deniedMember} />
      </Card>
    )
  }
  // A new environment is a new picker and a new session.
  return <TerminalPanel key={env.id} org={org} service={svc.id} env={env.id} />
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
  const instances = instancesQ.data?.items ?? []
  const [picked, setPicked] = React.useState('')
  const [shell, setShell] = React.useState<Shell>('')
  const instance: ServiceInstance | undefined =
    instances.find((i) => i.id === picked) ?? instances.find((i) => i.node_online) ?? instances[0]

  const [phase, setPhase] = React.useState<Phase>('idle')
  const [attempt, setAttempt] = React.useState(0)
  const [mounted, setMounted] = React.useState(false) // the session of this attempt started
  const [exitCode, setExitCode] = React.useState<number | null>(null)
  const [error, setError] = React.useState<TerminalErrorCode | null>(null)
  const [shellName, setShellName] = React.useState('')
  const [size, setSize] = React.useState<{ cols: number; rows: number } | null>(null)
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
    session.current?.close()
    session.current = null
  }, [])
  React.useEffect(() => stop, [stop])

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
    const s = openTerminal(org, instance.id, { ...estimateSize(box.current), shell }, {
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
    setPhase('closed')
  }

  const active = phase === 'connecting' || phase === 'open'
  const showTerm = mounted && core !== null
  const shown = sessionInstance.current ?? instance

  if (instancesQ.isPending) return <div className="h-64 animate-skeleton rounded-lg border border-border-light bg-fill-weak" />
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
          onChange={(e) => setPicked(e.target.value)}
          className="sm:w-72"
        >
          {instances.map((i) => (
            <option key={i.id} value={i.id}>
              {shortId(i.id)} · {i.node_name || shortId(i.node_id)}
              {i.role ? ` · ${t.cluster[i.role]}${i.member !== undefined ? ` #${i.member}` : ''}` : ''}
              {i.node_online ? '' : ` (${t.terminal.nodeOffline})`}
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

      <div className="overflow-hidden rounded-lg border border-border-light bg-[var(--tty-bg)] text-[var(--tty-fg)] shadow-card dark:border-term-border">
        <div className="flex h-10 items-center justify-between gap-3 border-b border-[color-mix(in_oklab,var(--tty-fg)_12%,transparent)] bg-[color-mix(in_oklab,var(--tty-fg)_3%,var(--tty-bg))] px-3.5 font-mono text-xs text-[var(--tty-8)]">
          <span className="inline-flex min-w-0 items-center gap-2 text-[var(--tty-fg)]" data-testid="terminal-status">
            <Dot tone={tone} pulse={phase === 'connecting'} />
            <span className="truncate">
              {status}
              {shown && phase !== 'idle' ? ` · ${shortId(shown.id)}` : ''}
              {shellName && mounted ? ` · ${shellName}` : ''}
            </span>
          </span>
          {size && mounted && <span className="shrink-0 tabular-nums">{`${size.cols}×${size.rows}`}</span>}
        </div>
        <div ref={box} className="relative h-[min(64vh,600px)] min-h-72">
          {showTerm && (
            <Terminal
              key={attempt}
              ref={term}
              core={core === 'builtin' ? undefined : core}
              autoResize
              cursorBlink
              className="berth-tty"
              aria-label={t.service.tabs.terminal}
              onReady={(wt) => {
                termReady.current = true
                // Kept, not drained: a remount (React dev mounts twice) re-initializes the shared
                // core, and the new instance must replay what the session printed before it.
                for (const p of pending.current) wt.write(p)
                setSize({ cols: wt.cols, rows: wt.rows })
                session.current?.resize(wt.cols, wt.rows)
                wt.focus()
              }}
              onResize={(cols, rows) => {
                setSize({ cols, rows })
                session.current?.resize(cols, rows)
              }}
              onData={(d) => session.current?.send(d)}
            />
          )}
          {!showTerm && (
            <div className="absolute inset-0 grid place-items-center p-6 text-center">
              {phase === 'error' && error && !mounted ? (
                <ErrorPanel code={error} onRetry={connect} />
              ) : (
                <p className={cn('max-w-md font-desc text-base text-[var(--tty-8)]')}>
                  {/* While the core loads, an ended session says so instead of "connecting". */}
                  {active ? t.terminal.connecting : mounted ? status : t.terminal.pickHint}
                </p>
              )}
            </div>
          )}
        </div>
        {mounted && (phase === 'exited' || phase === 'error' || phase === 'closed') && (
          <div
            role="status"
            className="flex flex-wrap items-center justify-between gap-2 border-t border-[color-mix(in_oklab,var(--tty-fg)_12%,transparent)] bg-[color-mix(in_oklab,var(--tty-fg)_3%,var(--tty-bg))] px-3.5 py-1.5 text-sm"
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
    </div>
  )
}

function ErrorPanel({ code, onRetry }: { code: TerminalErrorCode; onRetry: () => void }) {
  const t = useT()
  const Icon = code === 'node_offline' || code === 'unavailable' ? ServerOff : code === 'forbidden' ? Lock : Link2Off
  return (
    <div role="alert" className="flex max-w-md flex-col items-center gap-3" data-testid="terminal-error">
      <div className="grid size-12 place-items-center rounded-lg border border-danger-border bg-danger-bg text-danger-fg">
        <Icon className="size-5" strokeWidth={1.8} />
      </div>
      <p className="font-desc text-base text-[var(--tty-fg)]">{t.terminal.errors[code]}</p>
      <Button size="sm" variant="secondary" onClick={onRetry}>
        <RotateCw />
        {t.common.retry}
      </Button>
    </div>
  )
}

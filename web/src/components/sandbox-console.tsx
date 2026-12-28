import * as React from 'react'
import '@wterm/dom/src/terminal.css'
import { Terminal, type TerminalHandle } from '@wterm/react'
import type { GhosttyCore } from '@wterm/ghostty'
import { Link2Off, Lock, Maximize2, Minimize2, Plug, RotateCw, ServerOff, SquareTerminal } from 'lucide-react'
import {
  openSandboxTerminal,
  type Shell,
  type TerminalErrorCode,
  type TerminalSession,
} from '@/lib/terminal'
import { loadTerminalCore } from '@/lib/terminal-core'
import { type CursorKeeper, keepCursor } from '@/lib/terminal-cursor'
import { useResolvedTheme } from '@/lib/theme'
import type { Sandbox } from '@/lib/types'
import { cn, shortId } from '@/lib/utils'
import { useT } from '@/i18n'
import { useSandboxText } from '@/i18n/sandboxes'
import { Dot } from '@/components/common'
import { Button } from '@/components/ui/button'
import { Tile } from '@/components/ui/card'
import { EmptyState } from '@/components/ui/feedback'
import { NativeSelect } from '@/components/ui/input'

type Phase = 'idle' | 'connecting' | 'open' | 'exited' | 'error' | 'closed'

// JetBrains Mono at 13px: about 7.8 px per cell and 17 px per row. Only the first guess; the
// terminal measures itself once mounted and sends the real size.
function estimateSize(el: HTMLElement | null) {
  const w = el?.clientWidth ?? 800
  const h = el?.clientHeight ?? 420
  return { cols: Math.max(20, Math.floor((w - 24) / 7.8)), rows: Math.max(5, Math.floor((h - 20) / 17)) }
}

/**
 * Interactive PTY terminal for an isolated sandbox, reusing the exact same @wterm/react +
 * Ghostty WASM emulator, berth-terminal.v1 WebSocket protocol, shell selector, resize cursor
 * preservation, and styling as Berth Services' Terminal tab.
 */
export function SandboxConsolePanel({
  org,
  sandbox,
  canOperate,
  expanded = false,
  onToggleExpand,
  onSessionActivity,
}: {
  org: string
  sandbox: Sandbox
  canOperate: boolean
  expanded?: boolean
  onToggleExpand?: () => void
  onSessionActivity?: () => void
}) {
  const t = useT()
  const st = useSandboxText()
  const isRunning = sandbox.status === 'running'
  const operable = isRunning && canOperate

  const [shell, setShell] = React.useState<Shell>('')
  const [phase, setPhase] = React.useState<Phase>('idle')
  const [attempt, setAttempt] = React.useState(0)
  const [mounted, setMounted] = React.useState(false)
  const [exitCode, setExitCode] = React.useState<number | null>(null)
  const [error, setError] = React.useState<TerminalErrorCode | null>(null)
  const [shellName, setShellName] = React.useState('')
  const [size, setSize] = React.useState<{ cols: number; rows: number } | null>(null)
  const [initialSize, setInitialSize] = React.useState({ cols: 80, rows: 24 })

  const printFirst = React.useRef<(() => void) | null>(null)
  const printTimer = React.useRef(0)
  const session = React.useRef<TerminalSession | null>(null)
  const term = React.useRef<TerminalHandle | null>(null)
  const termReady = React.useRef(false)
  const pending = React.useRef<Uint8Array[]>([])
  const box = React.useRef<HTMLDivElement>(null)
  const [core, setCore] = React.useState<GhosttyCore | 'builtin' | null>(null)
  const coreAttempt = React.useRef(0)
  const onActivityRef = React.useRef(onSessionActivity)
  onActivityRef.current = onSessionActivity

  React.useEffect(() => () => {
    coreAttempt.current = -1
  }, [])
  React.useEffect(() => () => {
    if (core && core !== 'builtin') core.dispose()
  }, [core])

  const scheme = useResolvedTheme()
  React.useEffect(() => {
    term.current?.instance?.setThemeColors(null)
  }, [scheme])

  const stop = React.useCallback(() => {
    clearTimeout(printTimer.current)
    session.current?.close()
    session.current = null
  }, [])
  React.useEffect(() => stop, [stop])

  const keeper = React.useRef<CursorKeeper | null>(null)
  React.useEffect(() => {
    keeper.current = core && core !== 'builtin' ? keepCursor(core) : null
    return () => {
      keeper.current?.forget()
      keeper.current = null
    }
  }, [core])

  const [boxEl, setBoxEl] = React.useState<HTMLDivElement | null>(null)
  React.useEffect(() => {
    if (!boxEl) return
    let forget = 0
    const observer = new ResizeObserver(() => {
      if (!termReady.current) return
      const k = keeper.current
      k?.mark()
      clearTimeout(forget)
      forget = window.setTimeout(() => k?.forget(), 0)
    })
    observer.observe(boxEl)
    return () => {
      clearTimeout(forget)
      observer.disconnect()
    }
  }, [boxEl])

  const connect = React.useCallback(
    (chosenShell: Shell = shell) => {
      if (!operable) return
      stop()
      const n = coreAttempt.current < 0 ? 1 : attempt + 1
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
      coreAttempt.current = n
      loadTerminalCore().then(
        (c) => {
          if (coreAttempt.current === n) setCore(c)
          else c.dispose()
        },
        (err: unknown) => {
          console.warn('sandbox terminal: Ghostty core unavailable, using the built-in core', err)
          if (coreAttempt.current === n) setCore('builtin')
        },
      )
      const guess = estimateSize(box.current)
      setInitialSize(guess)
      const s = openSandboxTerminal(org, sandbox.id, { ...guess, shell: chosenShell }, {
        onReady: (sh) => {
          if (session.current !== s) return
          setShellName(sh)
          setPhase('open')
          setMounted(true)
          onActivityRef.current?.()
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
          onActivityRef.current?.()
        },
        onError: (code) => {
          if (session.current !== s) return
          setError(code)
          setPhase('error')
          session.current = null
        },
      })
      session.current = s
    },
    [attempt, operable, org, sandbox.id, shell, stop],
  )

  const disconnect = React.useCallback(() => {
    stop()
    setPhase('closed')
    onActivityRef.current?.()
  }, [stop])

  // Auto-connect once when entering a running sandbox; tear down if the sandbox stops.
  const autoConnectedFor = React.useRef('')
  React.useEffect(() => {
    if (!operable) {
      if (session.current) {
        stop()
        setPhase('closed')
      }
      return
    }
    if (autoConnectedFor.current === sandbox.id) return
    autoConnectedFor.current = sandbox.id
    connect(shell)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [operable, sandbox.id])

  const active = phase === 'connecting' || phase === 'open'
  const showTerm = mounted && core !== null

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
      <div className="flex flex-col gap-2 sm:flex-row sm:flex-wrap sm:items-center">
        <NativeSelect
          inputSize="md"
          aria-label={t.terminal.shell}
          value={shell}
          disabled={active || !operable}
          onChange={(e) => setShell(e.target.value as Shell)}
          className="sm:w-36"
        >
          <option value="">{t.terminal.shellAuto}</option>
          <option value="sh">/bin/sh</option>
          <option value="bash">/bin/bash</option>
          <option value="ash">/bin/ash</option>
        </NativeSelect>
        <div className="flex gap-2 sm:ml-auto">
          {onToggleExpand && (
            <Button
              type="button"
              variant="ghost"
              size="sm"
              className="hidden lg:inline-flex"
              aria-label={expanded ? st.detail.restoreLayout : st.detail.expandTerminal}
              title={expanded ? st.detail.restoreLayout : st.detail.expandTerminal}
              onClick={onToggleExpand}
            >
              {expanded ? <Minimize2 className="size-3.5" /> : <Maximize2 className="size-3.5" />}
              {expanded ? st.detail.restoreLayout : st.detail.expandTerminal}
            </Button>
          )}
          {active ? (
            <>
              <Button variant="outline" className="bg-surface" onClick={() => connect(shell)}>
                <RotateCw />
                {t.terminal.reconnect}
              </Button>
              <Button onClick={disconnect}>
                <Link2Off />
                {t.terminal.close}
              </Button>
            </>
          ) : (
            <Button variant="primary" onClick={() => connect(shell)} disabled={!operable}>
              {phase === 'idle' ? <Plug /> : <RotateCw />}
              {phase === 'idle' ? t.terminal.connect : t.terminal.reconnect}
            </Button>
          )}
        </div>
      </div>

      {/* Same recessed Ghostty terminal well as Services' Terminal tab. */}
      <div
        className={cn(
          'overflow-hidden rounded-xl border border-border-light text-[var(--tty-fg)] dark:border-term-border',
          phase === 'idle' ? 'bg-fill-weak' : 'bg-[var(--tty-bg)]',
        )}
      >
        {phase !== 'idle' && (
          <div className="flex h-10 items-center justify-between gap-3 border-b border-border-light px-3.5 font-mono text-xs text-[var(--tty-8)] dark:border-term-border">
            <span className="inline-flex min-w-0 items-center gap-2 text-[var(--tty-fg)]" data-testid="sandbox-terminal-status">
              <Dot tone={tone} pulse={phase === 'connecting'} />
              <span className="truncate">
                {status}
                {` · ${shortId(sandbox.id)}`}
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
          className="relative h-[min(64vh,560px)] min-h-80"
        >
          {showTerm && (
            <Terminal
              key={attempt}
              ref={term}
              core={core === 'builtin' ? undefined : core}
              autoResize
              cursorBlink
              className="berth-tty"
              aria-label={st.console.title}
              cols={initialSize.cols}
              rows={initialSize.rows}
              onReady={(wt) => {
                let printed = false
                const print = () => {
                  if (printed) return
                  printed = true
                  termReady.current = true
                  for (const p of pending.current) wt.write(p)
                  setSize({ cols: wt.cols, rows: wt.rows })
                  session.current?.resize(wt.cols, wt.rows)
                  wt.focus()
                }
                printFirst.current = print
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
              {!canOperate ? (
                <EmptyState icon={Lock} title={st.console.title} body={st.console.viewerBlocked} className="p-0" />
              ) : !isRunning ? (
                <EmptyState icon={SquareTerminal} title={st.console.stopped} body={st.detail.notRunningBanner} className="p-0" />
              ) : phase === 'error' && error && !mounted ? (
                <ErrorPanel code={error} onRetry={() => connect(shell)} />
              ) : phase === 'idle' ? (
                <EmptyState icon={SquareTerminal} title={t.terminal.idle} body={st.console.emptyHint} className="p-0" />
              ) : (
                <p className="max-w-md font-desc text-base text-[var(--tty-8)]">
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
            <span className={cn('font-mono text-xs', phase === 'error' ? 'text-danger-fg' : 'text-[var(--tty-8)]')} data-testid="sandbox-terminal-ended">
              {phase === 'exited' && exitCode !== null
                ? t.terminal.exited(exitCode)
                : phase === 'error' && error
                  ? t.terminal.errors[error]
                  : t.terminal.closed}
            </span>
            {operable && (
              <Button size="sm" variant="ghost" onClick={() => connect(shell)}>
                <RotateCw />
                {t.terminal.reconnect}
              </Button>
            )}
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
    <div role="alert" className="flex max-w-md flex-col items-center gap-3" data-testid="sandbox-terminal-error">
      <Tile tone="danger">
        <Icon strokeWidth={1.8} />
      </Tile>
      <p className="font-desc text-base text-[var(--tty-fg)]">{t.terminal.errors[code]}</p>
      <Button size="sm" variant="secondary" onClick={onRetry}>
        <RotateCw />
        {t.common.retry}
      </Button>
    </div>
  )
}

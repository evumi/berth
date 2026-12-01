import * as React from 'react'
import { createPortal } from 'react-dom'
import { Check, Copy, RefreshCw, TriangleAlert } from 'lucide-react'
import { StatusPill, type StatusTone } from '@/components/ui/badge'
import { Button, Spinner } from '@/components/ui/button'
import { Tooltip } from '@/components/ui/menu'
import { toast } from '@/components/ui/feedback'
import { cn } from '@/lib/utils'
import { useT, errorText } from '@/i18n'
import type { EnvStatus, NodeStatus, ServiceEnvStatus } from '@/lib/types'
import type { StatusKey } from '@/lib/release'

type Tone = 'ok' | 'warn' | 'danger' | 'progress' | 'neutral'

export function statusTone(s: StatusKey | 'none'): Tone {
  switch (s) {
    case 'live':
      return 'ok'
    case 'failed':
      return 'danger'
    case 'dispatching':
    case 'waiting_runner':
    case 'artifact_ready':
    case 'queued':
    case 'building':
    case 'staging':
    case 'starting':
    case 'healthy':
    case 'switching':
      return 'progress'
    case 'rolled_back':
    case 'awaiting_approval':
      return 'warn'
    default:
      return 'neutral'
  }
}

const pillTone: Record<Tone, StatusTone> = {
  ok: 'live',
  danger: 'failed',
  progress: 'building',
  warn: 'pending',
  neutral: 'idle',
}

const dotColor: Record<Tone, string> = {
  ok: 'bg-success',
  warn: 'bg-warning',
  danger: 'bg-danger',
  progress: 'bg-info',
  neutral: 'bg-fill-strong',
}

/** A status dot; `pulse` breathes it (in-flight states). */
export function Dot({ tone, pulse, className }: { tone: Tone; pulse?: boolean; className?: string }) {
  return (
    <span
      className={cn('inline-block size-1.5 shrink-0 rounded-full', dotColor[tone], pulse && 'animate-dot', className)}
      aria-hidden
    />
  )
}

export function DeployStatusBadge({ status, runtimeStatus, paused, className, size }: { runtimeStatus?: ServiceEnvStatus['runtime_status']; status: StatusKey | 'none'; /** The service is paused: that is its status, whatever its last deployment was. */ paused?: boolean; className?: string; size?: 'md' | 'lg' }) {
  const t = useT()
  if (paused) {
    return <Tooltip content={t.settings.pausedHelp}><StatusPill tone="sleeping" size={size} className={className} data-testid="service-paused">{t.settings.paused}</StatusPill></Tooltip>
  }
  if (runtimeStatus) {
    return <Tooltip content={t.runtimeStatusHelp}><StatusPill tone={runtimeStatus === 'unhealthy' ? 'failed' : 'pending'} size={size} className={className}>{t.runtimeStatus[runtimeStatus]}</StatusPill></Tooltip>
  }
  return (
    <Tooltip content={t.statusHelp[status]}>
      <StatusPill tone={pillTone[statusTone(status)]} size={size} className={className}>
        {t.status[status]}
      </StatusPill>
    </Tooltip>
  )
}

export function EnvStatusBadge({ status }: { status: EnvStatus }) {
  const t = useT()
  const tone: StatusTone =
    status === 'active' ? 'live' : status === 'pending_approval' ? 'pending' : status === 'sleeping' ? 'sleeping' : 'idle'
  return <StatusPill tone={tone}>{t.envStatus[status]}</StatusPill>
}

export function NodeStatusBadge({ status }: { status: NodeStatus }) {
  const t = useT()
  const tone: StatusTone = status === 'online' ? 'live' : status === 'offline' ? 'failed' : 'building'
  return <StatusPill tone={tone}>{t.nodeStatus[status]}</StatusPill>
}

/** Writes text to the clipboard: the Clipboard API, else a hidden textarea. False when both fail. */
async function writeText(text: string): Promise<boolean> {
  try {
    await navigator.clipboard.writeText(text)
    return true
  } catch {
    // Clipboard API missing or blocked (http, permissions).
    const ta = document.createElement('textarea')
    ta.value = text
    ta.setAttribute('readonly', '')
    ta.style.position = 'fixed'
    ta.style.opacity = '0'
    document.body.appendChild(ta)
    ta.select()
    let ok = false
    try {
      ok = document.execCommand('copy')
    } catch {
      ok = false
    }
    ta.remove()
    return ok
  }
}

const CANCELLED = Symbol('cancelled')

/**
 * Copies a value that is still being fetched. A ClipboardItem with a promise (Chrome, Safari,
 * recent Firefox) keeps the click's user activation while the fetch runs; elsewhere the text is
 * awaited and written afterwards. 'cancelled' when the value came back undefined.
 */
async function writeLater(text: Promise<string | undefined>): Promise<boolean | 'cancelled'> {
  const settled: Promise<string | typeof CANCELLED> = text.then(
    (x) => (x === undefined ? CANCELLED : x),
    () => CANCELLED,
  )
  if (typeof ClipboardItem !== 'undefined' && navigator.clipboard?.write) {
    try {
      const blob = settled.then((x) => (x === CANCELLED ? Promise.reject(new Error('cancelled')) : new Blob([x], { type: 'text/plain' })))
      await navigator.clipboard.write([new ClipboardItem({ 'text/plain': blob })])
      return true
    } catch {
      // Cancelled, not allowed here, or no promise support: the plain paths below decide.
    }
  }
  const x = await settled
  return x === CANCELLED ? 'cancelled' : writeText(x)
}

/**
 * Copies `value`. A function value is called on click (e.g. to fetch a secret first); it may
 * return undefined to cancel (its own error handling already ran). A failed copy says so.
 */
export function CopyButton({
  value,
  className,
  label,
  ariaLabel,
}: {
  value: string | (() => Promise<string | undefined>)
  className?: string
  label?: string
  ariaLabel?: string
}) {
  const t = useT()
  const [done, setDone] = React.useState(false)
  const [busy, setBusy] = React.useState(false)
  const busyRef = React.useRef(false)
  async function copy() {
    if (busyRef.current) return
    let ok: boolean | 'cancelled'
    if (typeof value === 'string') ok = await writeText(value)
    else {
      busyRef.current = true
      setBusy(true)
      try {
        ok = await writeLater(value())
      } finally {
        busyRef.current = false
        setBusy(false)
      }
    }
    if (ok === 'cancelled') return
    if (!ok) {
      toast(t.common.copyFailed, 'danger')
      return
    }
    setDone(true)
    setTimeout(() => setDone(false), 1600)
  }
  return (
    <Button
      type="button"
      variant={label ? 'secondary' : 'ghost'}
      size={label ? 'sm' : 'icon-sm'}
      onClick={copy}
      // aria-disabled, not disabled: the button keeps focus while the value is fetched.
      aria-disabled={busy || undefined}
      aria-busy={busy || undefined}
      className={className}
      aria-label={ariaLabel ?? label ?? t.common.copy}
    >
      {busy ? <Spinner /> : done ? <Check className="text-success" /> : <Copy />}
      {label && (done ? t.common.copied : label)}
    </Button>
  )
}

/**
 * A figure at the right of a list row: the value, its name under it. Rows of one list give
 * every figure the same width (`className`) so the values line up down the page.
 */
export function RowStat({ label, className, valueClassName, children }: { label: string; className?: string; valueClassName?: string; children: React.ReactNode }) {
  return (
    <div className={cn('flex w-16 flex-col-reverse text-right', className)}>
      <dt className="text-xs text-description">{label}</dt>
      <dd className={cn('text-base tabular-nums text-title', valueClassName)}>{children}</dd>
    </div>
  )
}

/** The page head inside a page's section: title, a description line, actions on the right. */
type Slot = { node: HTMLElement | null; set: (node: HTMLElement | null) => void }
const TitleSlot = React.createContext<(Slot & { actions: Slot }) | null>(null)

/**
 * Lets page context (the environment) sit beside the page title, and a page's main action sit
 * on the right of the header, wherever the header is rendered (a layout route usually owns it).
 */
export function PageTitleSlotProvider({ children }: { children: React.ReactNode }) {
  const [node, set] = React.useState<HTMLElement | null>(null)
  const [actionsNode, setActions] = React.useState<HTMLElement | null>(null)
  const value = React.useMemo(() => ({ node, set, actions: { node: actionsNode, set: setActions } }), [node, actionsNode])
  return <TitleSlot.Provider value={value}>{children}</TitleSlot.Provider>
}

/** Render `children` as the page header's actions (right of the title); inline without a header slot. */
export function PageActions({ children }: { children: React.ReactNode }) {
  const slot = React.useContext(TitleSlot)
  if (!slot) return <>{children}</>
  return slot.actions.node ? createPortal(children, slot.actions.node) : null
}

/** Render `children` beside the page title; inline when the page has no header slot. */
export function BesideTitle({ children }: { children: React.ReactNode }) {
  const slot = React.useContext(TitleSlot)
  if (!slot) return <>{children}</>
  return slot.node ? createPortal(children, slot.node) : null
}

export function PageHeader({
  title,
  description,
  actions,
  eyebrow,
  className,
}: {
  title: React.ReactNode
  description?: React.ReactNode
  actions?: React.ReactNode
  eyebrow?: React.ReactNode
  className?: string
}) {
  const slot = React.useContext(TitleSlot)
  return (
    <div className={cn('flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between sm:gap-4', className)}>
      <div className="flex min-w-0 flex-1 flex-col gap-1">
        {eyebrow && <div className="text-sm text-description">{eyebrow}</div>}
        <div className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-2">
          <h1 className="min-w-0 truncate text-3xl font-medium tracking-[-0.01em] text-title max-sm:text-2xl">{title}</h1>
          {slot && <div ref={slot.set} className="flex min-w-0 items-center empty:hidden" />}
        </div>
        {description && <p className="max-w-2xl text-pretty font-desc text-base text-description">{description}</p>}
      </div>
      {actions && <div className="flex shrink-0 flex-wrap items-center gap-2 max-sm:[&>*]:flex-1">{actions}</div>}
      {slot && <div ref={slot.actions.set} className="flex shrink-0 flex-wrap items-center gap-2 empty:hidden max-sm:[&>*]:flex-1" />}
    </div>
  )
}

export function ErrorState({ error, onRetry, className }: { error: unknown; onRetry?: () => void; className?: string }) {
  const t = useT()
  return (
    <div
      className={cn(
        'flex flex-col items-center justify-center gap-3 rounded-lg border border-danger-border bg-danger-bg px-6 py-10 text-center',
        className,
      )}
      role="alert"
    >
      <span className="grid size-10 place-items-center rounded-full bg-surface text-danger-fg shadow-xs">
        <TriangleAlert className="size-5" />
      </span>
      <p className="max-w-md font-desc text-base text-body">{errorText(t, error)}</p>
      {onRetry && (
        <Button size="sm" variant="secondary" className="bg-surface" onClick={onRetry}>
          <RefreshCw />
          {t.common.retry}
        </Button>
      )}
    </div>
  )
}

/**
 * The Berth mark: a boat moored at the waterline, knocked out of a rounded tile. The tile takes
 * currentColor and the boat the page ground, so it inverts with the theme.
 */
export function Logo({ className }: { className?: string }) {
  return (
    <svg viewBox="0 0 24 24" className={cn('size-6 shrink-0 text-title', className)} fill="none" aria-hidden>
      <rect width="24" height="24" rx="6.5" fill="currentColor" />
      <path d="M8.6 11.2V8.4a.9.9 0 0 1 .9-.9h3.2l2.6 3.7" stroke="var(--bg)" strokeWidth="1.7" strokeLinejoin="round" />
      <path
        d="M4.9 11.2h14.2l-1.75 3.9a1.6 1.6 0 0 1-1.46.95H8.11a1.6 1.6 0 0 1-1.46-.95Z"
        fill="var(--bg)"
      />
      <path
        d="M4.6 18.9c1.23.85 2.47.85 3.7 0s2.47-.85 3.7 0 2.47.85 3.7 0 2.47-.85 3.7 0"
        stroke="var(--bg)"
        strokeWidth="1.6"
        strokeLinecap="round"
      />
    </svg>
  )
}

/** Mark + "Berth" wordmark. */
export function Lockup({ className, size = 'md' }: { className?: string; size?: 'sm' | 'md' }) {
  return (
    <span className={cn('inline-flex items-center gap-2 whitespace-nowrap text-title', className)}>
      <Logo className={size === 'sm' ? 'size-[18px]' : 'size-5'} />
      <span className={cn('font-medium tracking-[-0.01em]', size === 'sm' ? 'text-base' : 'text-lg')}>Berth</span>
    </span>
  )
}

export function Mono({ children, className }: { children: React.ReactNode; className?: string }) {
  return <span className={cn('font-mono text-[0.92em]', className)}>{children}</span>
}

/** A labelled value row used in summaries. */
export function Meta({ label, children }: { label: React.ReactNode; children: React.ReactNode }) {
  return (
    <div className="flex min-w-0 flex-col gap-0.5">
      <dt className="font-desc text-sm text-description">{label}</dt>
      <dd className="min-w-0 truncate font-desc text-base text-title">{children}</dd>
    </div>
  )
}

/** Segmented control: a tinted pill track, the current option raised. */
export function Segmented<V extends string>({
  value,
  onChange,
  options,
  className,
  size = 'md',
  'aria-label': ariaLabel,
}: {
  value: V
  onChange: (v: V) => void
  options: { value: V; label: React.ReactNode }[]
  className?: string
  size?: 'sm' | 'md'
  'aria-label'?: string
}) {
  const refs = React.useRef<(HTMLButtonElement | null)[]>([])
  return (
    <div
      role="radiogroup"
      aria-label={ariaLabel}
      className={cn(
        'inline-flex shrink-0 items-center gap-0.5 rounded-full border border-border-light bg-fill-weak',
        size === 'sm' ? 'h-8 p-0.5' : 'h-10 p-[3px]',
        className,
      )}
    >
      {options.map((o, index) => (
        <button
          key={o.value}
          ref={element => { refs.current[index] = element }}
          type="button"
          role="radio"
          tabIndex={value === o.value ? 0 : -1}
          onKeyDown={event => {
            const next = event.key === 'Home' ? 0 : event.key === 'End' ? options.length - 1 : event.key === 'ArrowRight' ? (index + 1) % options.length : event.key === 'ArrowLeft' ? (index + options.length - 1) % options.length : -1
            if (next < 0) return
            event.preventDefault()
            onChange(options[next]!.value)
            refs.current[next]?.focus()
          }}
          aria-checked={value === o.value}
          onClick={() => onChange(o.value)}
          className={cn(
            'inline-flex h-full items-center gap-1.5 whitespace-nowrap rounded-full font-medium text-description transition-[background-color,color] duration-100 hover:text-title [&_svg]:size-3.5',
            size === 'sm' ? 'px-2.5 text-sm' : 'px-3 text-base',
            value === o.value && 'bg-surface-strong text-title shadow-[var(--shadow-default),0_0_0_1px_var(--border-light)]',
          )}
        >
          {o.label}
        </button>
      ))}
    </div>
  )
}

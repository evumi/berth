import * as React from 'react'
import { createPortal } from 'react-dom'
import { Check, ChevronDown, Copy, RefreshCw, TriangleAlert } from 'lucide-react'
import { StatusPill, type StatusTone } from '@/components/ui/badge'
import { Button, Spinner } from '@/components/ui/button'
import { Menu, MenuContent, MenuRadioGroup, MenuRadioItem, MenuTrigger, Tooltip } from '@/components/ui/menu'
import { Callout, toast } from '@/components/ui/feedback'
import { cn } from '@/lib/utils'
import { fmtDateTime, useLang, useT, errorText } from '@/i18n'
import type { EnvStatus, IngressOutage, NodeStatus, ServiceEnvStatus } from '@/lib/types'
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

export function DeployStatusBadge({ status, runtimeStatus, paused, sleeping, className, size }: { runtimeStatus?: ServiceEnvStatus['runtime_status']; status: StatusKey | 'none'; /** The service is paused: that is its status, whatever its last deployment was. */ paused?: boolean; /** True while a Scale-to-Zero service has scaled production to zero. */ sleeping?: boolean; className?: string; size?: 'md' | 'lg' }) {
  const t = useT()
  if (paused) {
    return <Tooltip content={t.settings.pausedHelp}><StatusPill tone="sleeping" size={size} className={className} data-testid="service-paused">{t.settings.paused}</StatusPill></Tooltip>
  }
  if (sleeping) {
    return <StatusPill tone="sleeping" size={size} className={className} data-testid="service-sleeping">{t.envStatus.sleeping}</StatusPill>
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

/**
 * Ingress nodes that answered 503 for a service whose containers are healthy: the status badge
 * stays green then, so say it. Danger while one is ongoing, warning once all have ended.
 * `host` narrows it to one domain.
 */
export function IngressOutageNotice({ outages, host, className }: { outages: IngressOutage[] | undefined; host?: string; className?: string }) {
  const t = useT()
  const lang = useLang()
  const list = (outages ?? []).filter((o) => !host || o.host === host)
  if (list.length === 0) return null
  const ongoing = list.some((o) => !o.until)
  return (
    <Callout tone={ongoing ? 'danger' : 'warn'} className={className}>
      <div className="flex flex-col gap-1" data-testid="ingress-outages">
        {list.map((o) => (
          <p key={`${o.node_id}/${o.host}/${o.since}`}>
            {o.until ? t.ingressOutage.ended(o.node_name, o.host, fmtDateTime(lang, o.since), fmtDateTime(lang, o.until), o.responses) : t.ingressOutage.ongoing(o.node_name, o.host, fmtDateTime(lang, o.since), o.responses)}
            {t.ingressOutage.reason[o.reason] && <span className="text-description"> ({t.ingressOutage.reason[o.reason]})</span>}
          </p>
        ))}
        <p className="text-description">{t.ingressOutage.hint}</p>
      </div>
    </Callout>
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
 * Copies `value`. A function value is called on click (e.g. to fetch a secret or to build a long
 * text); a promise may resolve to undefined to cancel (its own error handling already ran). A failed copy says so.
 */
export function CopyButton({
  value,
  className,
  label,
  ariaLabel,
}: {
  value: string | (() => string | Promise<string | undefined>)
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
    const text = typeof value === 'function' ? value() : value
    if (typeof text === 'string') ok = await writeText(text)
    else {
      busyRef.current = true
      setBusy(true)
      try {
        ok = await writeLater(text)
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

export interface SegmentedOption<V extends string> {
  value: V
  label: React.ReactNode
}

/**
 * Splits options after `pivot` (inclusive): items up to and including `pivot` remain inline, and
 * trailing items move into the overflow dropdown. Returns all items inline if `pivot` is absent
 * or already last.
 */
export function splitSegmentedAfter<V extends string>(
  options: readonly SegmentedOption<V>[],
  pivot: V,
): { inline: SegmentedOption<V>[]; overflow: SegmentedOption<V>[] } {
  const idx = options.findIndex((o) => o.value === pivot)
  if (idx < 0 || idx === options.length - 1) {
    return { inline: [...options], overflow: [] }
  }
  return {
    inline: options.slice(0, idx + 1),
    overflow: options.slice(idx + 1),
  }
}

type SegmentedOverflowProps<V extends string> =
  | {
      /** Explicit extra options collapsed into a trailing dropdown pill. */
      overflowOptions?: SegmentedOption<V>[]
      overflowAfter?: never
    }
  | {
      /** Collapse options appearing after this value (inclusive) into a trailing dropdown pill. */
      overflowAfter?: V
      overflowOptions?: never
    }

/** Segmented control: a tinted pill track, the current option raised. */
export function Segmented<V extends string>({
  value,
  onChange,
  options,
  overflowOptions,
  overflowAfter,
  overflowLabel,
  className,
  size = 'md',
  'aria-label': ariaLabel,
}: {
  value: V
  onChange: (v: V) => void
  options: SegmentedOption<V>[]
  /** Label for the dropdown trigger when no overflow option is selected; defaults to t.common.more. */
  overflowLabel?: React.ReactNode
  className?: string
  size?: 'sm' | 'md'
  'aria-label'?: string
} & SegmentedOverflowProps<V>) {
  const t = useT()
  const refs = React.useRef<(HTMLButtonElement | null)[]>([])
  const overflowTriggerRef = React.useRef<HTMLButtonElement | null>(null)

  const split =
    overflowOptions === undefined && overflowAfter !== undefined
      ? splitSegmentedAfter(options, overflowAfter)
      : null
  const inline = split ? split.inline : options
  const overflow = overflowOptions !== undefined ? overflowOptions : (split?.overflow ?? [])
  const hasOverflow = overflow.length > 0
  const selectedOverflow = hasOverflow ? overflow.find((o) => o.value === value) : undefined
  const activeInlineIndex = inline.findIndex((o) => o.value === value)

  const trackCls = cn(
    'inline-flex shrink-0 items-center gap-0.5 rounded-full border border-border-light bg-fill-weak',
    size === 'sm' ? 'h-8 p-0.5' : 'h-10 p-[3px]',
    className,
  )
  const activePillCls = 'bg-surface-strong text-title shadow-[var(--shadow-default),0_0_0_1px_var(--border-light)]'
  // Use an inset utility-layer outline so keyboard focus stays visible above box-shadow pills
  // and is never clipped vertically by scroll wrappers (`overflow-x-auto`).
  const focusRingCls = 'focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-focus focus-visible:shadow-none'

  const radios = inline.map((o, index) => {
    const selected = value === o.value
    const tabbable = selected || (activeInlineIndex < 0 && index === 0)
    return (
      <button
        key={o.value}
        ref={(element) => { refs.current[index] = element }}
        type="button"
        role="radio"
        tabIndex={tabbable ? 0 : -1}
        onKeyDown={(event) => {
          if (event.key === 'Home') {
            if (inline.length === 0) return
            event.preventDefault()
            onChange(inline[0]!.value)
            refs.current[0]?.focus()
            return
          }
          if (event.key === 'End') {
            event.preventDefault()
            if (hasOverflow) {
              overflowTriggerRef.current?.focus()
            } else if (inline.length > 0) {
              const last = inline.length - 1
              onChange(inline[last]!.value)
              refs.current[last]?.focus()
            }
            return
          }
          if (event.key === 'ArrowRight') {
            event.preventDefault()
            if (index + 1 < inline.length) {
              onChange(inline[index + 1]!.value)
              refs.current[index + 1]?.focus()
            } else if (hasOverflow) {
              overflowTriggerRef.current?.focus()
            } else if (inline.length > 0) {
              onChange(inline[0]!.value)
              refs.current[0]?.focus()
            }
            return
          }
          if (event.key === 'ArrowLeft') {
            event.preventDefault()
            if (index > 0) {
              onChange(inline[index - 1]!.value)
              refs.current[index - 1]?.focus()
            } else if (hasOverflow) {
              overflowTriggerRef.current?.focus()
            } else if (inline.length > 0) {
              const last = inline.length - 1
              onChange(inline[last]!.value)
              refs.current[last]?.focus()
            }
          }
        }}
        aria-checked={selected}
        onClick={() => onChange(o.value)}
        className={cn(
          'inline-flex h-full cursor-pointer items-center gap-1.5 whitespace-nowrap rounded-full font-medium text-description transition-[background-color,color] duration-100 hover:text-title [&_svg]:size-3.5',
          size === 'sm' ? 'px-2.5 text-sm' : 'px-3 text-base',
          selected && activePillCls,
          focusRingCls,
        )}
      >
        {o.label}
      </button>
    )
  })

  if (!hasOverflow) {
    return (
      <div role="radiogroup" aria-label={ariaLabel} className={trackCls}>
        {radios}
      </div>
    )
  }

  const resolvedOverflowLabel = overflowLabel ?? t.common.more

  return (
    <div role="group" className={trackCls}>
      <div role="radiogroup" aria-label={ariaLabel} className="inline-flex h-full items-center gap-0.5">
        {radios}
      </div>
      <Menu>
        <MenuTrigger asChild>
          <button
            ref={overflowTriggerRef}
            type="button"
            data-segmented-overflow=""
            data-active={selectedOverflow ? 'true' : 'false'}
            aria-label={
              selectedOverflow && typeof resolvedOverflowLabel === 'string' && typeof selectedOverflow.label === 'string'
                ? `${resolvedOverflowLabel}: ${selectedOverflow.label}`
                : undefined
            }
            onKeyDown={(event) => {
              if (inline.length === 0) return
              if (event.key === 'ArrowLeft') {
                event.preventDefault()
                const last = inline.length - 1
                onChange(inline[last]!.value)
                refs.current[last]?.focus()
              } else if (event.key === 'ArrowRight' || event.key === 'Home') {
                event.preventDefault()
                onChange(inline[0]!.value)
                refs.current[0]?.focus()
              }
            }}
            className={cn(
              'group inline-flex h-full cursor-pointer items-center gap-1 whitespace-nowrap rounded-full font-medium transition-[background-color,color,box-shadow] duration-150 outline-none',
              size === 'sm' ? 'pl-2.5 pr-2 text-sm' : 'pl-3 pr-2.5 text-base',
              selectedOverflow
                ? cn(
                    activePillCls,
                    'data-[state=open]:shadow-[var(--shadow-default),0_0_0_1px_var(--border)]',
                  )
                : 'text-description hover:text-title data-[state=open]:bg-fill data-[state=open]:text-title',
              focusRingCls,
            )}
          >
            <span>{selectedOverflow ? selectedOverflow.label : resolvedOverflowLabel}</span>
            <ChevronDown
              aria-hidden
              strokeWidth={1.8}
              className={cn(
                'size-3.5 shrink-0 transition-transform duration-150 ease-out group-data-[state=open]:rotate-180 motion-reduce:transition-none',
                selectedOverflow
                  ? 'text-subtitle group-data-[state=open]:text-title'
                  : 'text-helper group-hover:text-subtitle group-data-[state=open]:text-title',
              )}
            />
          </button>
        </MenuTrigger>
        <MenuContent
          align="end"
          sideOffset={8}
          className="z-[60] w-auto min-w-[8.25rem] rounded-lg border border-border-light bg-surface-strong p-1.5 shadow-popover ring-0"
        >
          <MenuRadioGroup
            className="flex flex-col gap-0.5"
            value={selectedOverflow ? value : undefined}
            onValueChange={(next) => onChange(next as V)}
          >
            {overflow.map((o) => (
              <MenuRadioItem
                key={o.value}
                value={o.value}
                className={cn(
                  'min-h-8 cursor-pointer rounded-sm py-1.5 pl-2.5 pr-8 font-medium tabular-nums text-subtitle transition-[background-color,color] duration-100',
                  size === 'sm' ? 'text-sm' : 'text-base',
                  'data-[highlighted]:bg-fill data-[highlighted]:text-title',
                  'data-[state=checked]:bg-fill data-[state=checked]:text-title data-[state=checked]:data-[highlighted]:bg-fill-medium',
                )}
              >
                {o.label}
              </MenuRadioItem>
            ))}
          </MenuRadioGroup>
        </MenuContent>
      </Menu>
    </div>
  )
}

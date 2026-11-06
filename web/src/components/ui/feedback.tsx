import * as React from 'react'
import { useSyncExternalStore } from 'react'
import { CircleAlert, CircleCheck, Info, TriangleAlert, type LucideIcon } from 'lucide-react'
import { cn } from '@/lib/utils'
import { Tile } from './card'
import { LoadingBar } from '../loading'

export function Skeleton({ className }: { className?: string }) {
  return <LoadingBar><div className={cn('skeleton h-4', className)} aria-hidden /></LoadingBar>
}

export function EmptyState({
  icon: Icon,
  title,
  body,
  action,
  className,
}: {
  icon: LucideIcon
  title: React.ReactNode
  body?: React.ReactNode
  action?: React.ReactNode
  className?: string
}) {
  return (
    <div className={cn('flex flex-col items-center justify-center px-4 py-12 text-center', className)}>
      <Tile>
        <Icon strokeWidth={1.8} />
      </Tile>
      <h3 className="mt-4 text-xl font-medium text-title">{title}</h3>
      {body && <p className="mt-1 max-w-md text-pretty font-desc text-base text-description">{body}</p>}
      {action && <div className="mt-5 flex flex-wrap justify-center gap-2">{action}</div>}
    </div>
  )
}

// Alerts: neutral (info), warning, danger, success. The icon and the title take the tone's color;
// the text stays in the body color for contrast.
const calloutTone = {
  info: { cls: 'border-border-light bg-fill-weak', icon: Info, iconCls: 'text-description', titleCls: 'text-title' },
  warn: { cls: 'border-warning-border bg-warning-bg', icon: TriangleAlert, iconCls: 'text-warning-fg', titleCls: 'text-warning-fg' },
  danger: { cls: 'border-danger-border bg-danger-bg', icon: CircleAlert, iconCls: 'text-danger-fg', titleCls: 'text-danger-fg' },
  ok: { cls: 'border-success-border bg-success-bg', icon: CircleCheck, iconCls: 'text-success-fg', titleCls: 'text-success-fg' },
}

export function Callout({
  tone = 'info',
  title,
  children,
  action,
  className,
}: {
  tone?: keyof typeof calloutTone
  title?: React.ReactNode
  children?: React.ReactNode
  action?: React.ReactNode
  className?: string
}) {
  const t = calloutTone[tone]
  const Icon = t.icon
  // Info is a quiet note: one paragraph, the title inline in bold ("单机模式 面板和…"), small type.
  // The other tones ask for attention, so they keep the title on its own line.
  if (tone === 'info') {
    return (
      <div className={cn('flex flex-wrap items-start gap-x-2 gap-y-2 rounded-md border px-3 py-2 sm:flex-nowrap', t.cls, className)}>
        <Icon className={cn('mt-[3px] size-3.5 shrink-0', t.iconCls)} />
        <div className="min-w-0 flex-1 font-desc text-sm text-subtitle [overflow-wrap:anywhere]">
          {title && <span className="mr-1.5 font-medium text-title">{title}</span>}
          {children}
        </div>
        {action && <div className="ml-5 shrink-0 self-center sm:ml-0">{action}</div>}
      </div>
    )
  }
  return (
    <div
      className={cn('flex flex-wrap items-start gap-x-2 gap-y-2 rounded-md border px-3 py-2 sm:flex-nowrap', t.cls, className)}
      role={tone === 'danger' ? 'alert' : undefined}
    >
      <div className="flex min-w-0 flex-1 gap-2">
        <Icon className={cn('mt-0.5 size-4 shrink-0', t.iconCls)} />
        <div className="min-w-0 flex-1">
          {title && <div className={cn('text-base font-medium', t.titleCls)}>{title}</div>}
          {children && (
            <div className={cn('font-desc text-base text-body [overflow-wrap:anywhere]', title && 'mt-0.5 text-subtitle')}>
              {children}
            </div>
          )}
        </div>
      </div>
      {action && <div className="ml-6 shrink-0 self-center sm:ml-0">{action}</div>}
    </div>
  )
}

// ---------- Toasts: tiny module store, no provider needed ----------

type Toast = { id: number; tone: 'ok' | 'danger' | 'info' | 'warn'; text: string }
let toasts: Toast[] = []
const subs = new Set<() => void>()
let seq = 0

export function toast(text: string, tone: Toast['tone'] = 'ok') {
  const id = ++seq
  toasts = [...toasts, { id, tone, text }]
  subs.forEach((f) => f())
  setTimeout(() => {
    toasts = toasts.filter((t) => t.id !== id)
    subs.forEach((f) => f())
  }, tone === 'warn' ? 9000 : 4200)
}

export function Toaster() {
  const list = useSyncExternalStore(
    (f) => {
      subs.add(f)
      return () => subs.delete(f)
    },
    () => toasts,
    () => toasts,
  )
  return (
    <div
      className="pointer-events-none fixed inset-x-0 bottom-6 z-[60] flex flex-col items-center gap-2 px-4 sm:bottom-12"
      aria-live="polite"
    >
      {list.map((t) => {
        const Icon = t.tone === 'ok' ? CircleCheck : t.tone === 'danger' || t.tone === 'warn' ? CircleAlert : Info
        return (
          <div
            key={t.id}
            className="pointer-events-auto flex max-w-[min(28rem,calc(100vw-2rem))] animate-reveal items-center gap-2.5 rounded-xl bg-surface-strong py-2.5 pl-3 pr-4 text-base font-medium text-body shadow-popover ring-[0.5px] ring-border-light"
          >
            <Icon
              className={cn(
                'size-[18px] shrink-0',
                t.tone === 'ok' ? 'text-success' : t.tone === 'danger' ? 'text-danger' : t.tone === 'warn' ? 'text-warning' : 'text-description',
              )}
            />
            <span className="min-w-0">{t.text}</span>
          </div>
        )
      })}
    </div>
  )
}

import { useSyncExternalStore } from 'react'
import { cn } from '@/lib/utils'

// ---------- Toasts: tiny module store, no provider or Lucide icon chunk needed ----------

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

function ToastIcon({ tone, className }: { tone: Toast['tone']; className?: string }) {
  if (tone === 'ok') {
    return (
      <svg viewBox="0 0 24 24" className={className} fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden>
        <circle cx="12" cy="12" r="10" />
        <path d="m9 12 2 2 4-4" />
      </svg>
    )
  }
  if (tone === 'danger' || tone === 'warn') {
    return (
      <svg viewBox="0 0 24 24" className={className} fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden>
        <circle cx="12" cy="12" r="10" />
        <line x1="12" x2="12" y1="8" y2="12" />
        <line x1="12" x2="12.01" y1="16" y2="16" />
      </svg>
    )
  }
  return (
    <svg viewBox="0 0 24 24" className={className} fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden>
      <circle cx="12" cy="12" r="10" />
      <path d="M12 16v-4" />
      <path d="M12 8h.01" />
    </svg>
  )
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
      {list.map((t) => (
        <div
          key={t.id}
          className="pointer-events-auto flex max-w-[min(28rem,calc(100vw-2rem))] animate-reveal items-center gap-2.5 rounded-xl bg-surface-strong py-2.5 pl-3 pr-4 text-base font-medium text-body shadow-popover ring-[0.5px] ring-border-light"
        >
          <ToastIcon
            tone={t.tone}
            className={cn(
              'size-[18px] shrink-0',
              t.tone === 'ok' ? 'text-success' : t.tone === 'danger' ? 'text-danger' : t.tone === 'warn' ? 'text-warning' : 'text-description',
            )}
          />
          <span className="min-w-0">{t.text}</span>
        </div>
      ))}
    </div>
  )
}

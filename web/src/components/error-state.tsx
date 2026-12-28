import { Button } from '@/components/ui/button'
import { cn } from '@/lib/utils'
import { useT, errorText } from '@/i18n'

/** Lightweight error block without Radix Menu/Tooltip or Lucide bundle overhead. */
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
        <svg viewBox="0 0 24 24" className="size-5" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden>
          <path d="m21.73 18-8-14a2 2 0 0 0-3.48 0l-8 14A2 2 0 0 0 4 21h16a2 2 0 0 0 1.73-3" />
          <path d="M12 9v4" />
          <path d="M12 17h.01" />
        </svg>
      </span>
      <p className="max-w-md font-desc text-base text-body">{errorText(t, error)}</p>
      {onRetry && (
        <Button size="sm" variant="secondary" className="bg-surface" onClick={onRetry}>
          <svg viewBox="0 0 24 24" className="size-4" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden>
            <path d="M3 12a9 9 0 0 1 9-9 9.75 9.75 0 0 1 6.74 2.74L21 8" />
            <path d="M21 3v5h-5" />
            <path d="M21 12a9 9 0 0 1-9 9 9.75 9.75 0 0 1-6.74-2.74L3 16" />
            <path d="M8 16H3v5" />
          </svg>
          {t.common.retry}
        </Button>
      )}
    </div>
  )
}

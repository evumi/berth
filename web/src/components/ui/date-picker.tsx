import * as React from 'react'
import { Popover as P } from 'radix-ui'
import { CalendarDays, ChevronLeft, ChevronRight } from 'lucide-react'
import { localeFor, type Lang } from '@/i18n'
import { addDays, addMonths, monthGrid, parseYMD, today, ymd } from '@/lib/calendar'
import { cn } from '@/lib/utils'
import { Button } from './button'
import { triggerBase } from './select'

const WEEK_START = 1 // Monday, like the rest of the app (backup schedules)

/**
 * A date ("YYYY-MM-DD", local) picked from a month grid in a popover. The trigger is a field
 * like every other; the grid moves with the arrow keys, Page Up/Down change the month.
 */
export function DatePicker({
  id,
  value,
  onChange,
  disabled,
  lang,
  labels,
  min,
  max,
  className,
  'aria-invalid': invalid,
  'aria-label': ariaLabel,
}: {
  id?: string
  value: string
  onChange: (v: string) => void
  disabled?: boolean
  lang: Lang
  labels: { previous: string; next: string; choose: string }
  /** The first and last day that can be chosen ("YYYY-MM-DD"); days outside are shown, disabled. */
  min?: string
  max?: string
  className?: string
  'aria-invalid'?: boolean
  'aria-label'?: string
}) {
  const locale = localeFor(lang)
  const [open, setOpen] = React.useState(false)
  const now = today()
  // The day the keyboard is on; also decides which month shows.
  const [cursor, setCursor] = React.useState(parseYMD(value) ? value : now)
  const grid = React.useRef<HTMLDivElement>(null)
  const shown = parseYMD(cursor) ?? parseYMD(now)!
  const weeks = monthGrid(shown.year, shown.month, WEEK_START)
  const selected = parseYMD(value)
  const text = selected ? new Date(selected.year, selected.month, selected.day).toLocaleDateString(locale, { dateStyle: 'medium' }) : labels.choose
  const monthLabel = new Date(shown.year, shown.month, 1).toLocaleDateString(locale, { year: 'numeric', month: 'long' })
  const dayName = (d: string, style: 'short' | 'long') => {
    const p = parseYMD(d)!
    return new Date(p.year, p.month, p.day).toLocaleDateString(locale, style === 'short' ? { weekday: 'short' } : { dateStyle: 'full' })
  }
  const move = (to: string) => {
    setCursor(to)
    // Focus follows the cursor once the (possibly new) month has rendered.
    requestAnimationFrame(() => grid.current?.querySelector<HTMLButtonElement>(`[data-day="${to}"]`)?.focus())
  }
  const onKey = (e: React.KeyboardEvent) => {
    const step: Record<string, () => string> = {
      ArrowLeft: () => addDays(cursor, -1),
      ArrowRight: () => addDays(cursor, 1),
      ArrowUp: () => addDays(cursor, -7),
      ArrowDown: () => addDays(cursor, 7),
      PageUp: () => addMonths(cursor, -1),
      PageDown: () => addMonths(cursor, 1),
    }
    const next = step[e.key]
    if (!next) return
    e.preventDefault()
    move(next())
  }
  return (
    <P.Root
      open={open}
      onOpenChange={(o) => {
        if (o) setCursor(parseYMD(value) ? value : now)
        setOpen(o)
      }}
    >
      <P.Trigger asChild>
        <button
          type="button"
          id={id}
          disabled={disabled}
          aria-invalid={invalid || undefined}
          aria-label={ariaLabel}
          className={cn(triggerBase, 'group flex h-10 items-center justify-between gap-2 px-3 text-left data-[state=open]:border-focus', !selected && 'text-helper', className)}
        >
          <span className="min-w-0 truncate tabular-nums">{text}</span>
          <CalendarDays aria-hidden strokeWidth={1.8} className="size-4 shrink-0 text-helper group-disabled:text-disabled" />
        </button>
      </P.Trigger>
      <P.Portal>
        <P.Content
          align="start"
          sideOffset={4}
          collisionPadding={16}
          onOpenAutoFocus={(e) => {
            e.preventDefault()
            grid.current?.querySelector<HTMLButtonElement>('[tabindex="0"]')?.focus()
          }}
          className="z-[60] w-[19rem] max-w-[calc(100vw-32px)] rounded-md border border-border-light bg-surface-medium p-3 text-body shadow-popover data-[state=open]:animate-fade-in motion-reduce:animate-none"
        >
          <div className="flex items-center justify-between gap-2 pb-2">
            <Button type="button" size="icon-sm" variant="ghost" aria-label={labels.previous} onClick={() => setCursor(addMonths(cursor, -1))}>
              <ChevronLeft />
            </Button>
            <span className="text-base font-medium text-title" aria-live="polite">
              {monthLabel}
            </span>
            <Button type="button" size="icon-sm" variant="ghost" aria-label={labels.next} onClick={() => setCursor(addMonths(cursor, 1))}>
              <ChevronRight />
            </Button>
          </div>
          <div ref={grid} role="grid" aria-label={monthLabel} onKeyDown={onKey} className="flex flex-col gap-0.5">
            <div role="row" className="grid grid-cols-7">
              {(weeks[0] ?? []).map((d) => (
                <span key={d} role="columnheader" className="grid h-8 place-items-center font-desc text-xs text-description">
                  {dayName(d, 'short')}
                </span>
              ))}
            </div>
            {weeks.map((week) => (
              <div key={week[0]} role="row" className="grid grid-cols-7">
                {week.map((d) => {
                  const p = parseYMD(d)!
                  const isSelected = d === value
                  const outside = (!!min && d < min) || (!!max && d > max)
                  return (
                    <button
                      key={d}
                      type="button"
                      role="gridcell"
                      data-day={d}
                      tabIndex={d === cursor ? 0 : -1}
                      aria-selected={isSelected}
                      aria-current={d === now ? 'date' : undefined}
                      aria-label={dayName(d, 'long')}
                      aria-disabled={outside || undefined}
                      onClick={() => {
                        if (outside) return
                        onChange(d)
                        setOpen(false)
                      }}
                      // A press must not move focus: focusing a day of the next month turns the page,
                      // and the release would land on another day. The keyboard still moves the cursor.
                      onMouseDown={(e) => e.preventDefault()}
                      onFocus={() => setCursor(d)}
                      className={cn(
                        'mx-auto grid size-9 place-items-center rounded-sm text-base tabular-nums transition-colors duration-100 ease-out focus-visible:outline-none focus-visible:shadow-[0_0_0_2px_var(--bg),0_0_0_4px_var(--focus)]',
                        isSelected ? 'bg-primary font-medium text-on-primary' : outside ? 'cursor-default text-disabled' : 'hover:bg-fill-weak',
                        !isSelected && !outside && (p.month === shown.month ? 'text-title' : 'text-helper'),
                        !isSelected && d === now && 'font-medium underline decoration-border underline-offset-4',
                      )}
                    >
                      {p.day}
                    </button>
                  )
                })}
              </div>
            ))}
          </div>
        </P.Content>
      </P.Portal>
    </P.Root>
  )
}

/** The date part and the time part ("YYYY-MM-DD", "HH:MM") of a `datetime-local` value. */
export function splitLocal(v: string): [string, string] {
  const [d = '', t = ''] = v.split('T')
  return [parseYMD(d) ? d : '', /^\d{2}:\d{2}/.test(t) ? t.slice(0, 5) : '']
}

/** `ymd` re-exported for callers that build a default date. */
export { ymd }

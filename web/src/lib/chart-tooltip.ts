import { tooltip } from '@tanstack/charts/tooltip'
import type { ChartPoint, ChartTooltipContent } from '@tanstack/charts'
import { localeFor, type Lang } from '@/i18n'

/** A time-series row: t is epoch ms, v the series value. */
export interface TimeRow {
  t: number
  series: string
  v: number
}

/** Tooltip for a time-series chart: the time as the title, one row per series with its value.
 * The library default prints the raw epoch ms as "x" and the unformatted value as "y". */
export function timeTooltip(lang: Lang, value: (v: number) => string, label?: string, spanMs = 0) {
  const multiYear = spanMs > 200 * 24 * 3600e3
  const f = new Intl.DateTimeFormat(
    lang === 'en' ? 'en-GB' : localeFor(lang),
    multiYear
      ? { year: 'numeric', month: 'short', day: 'numeric' }
      : {
          month: 'numeric',
          day: 'numeric',
          hour: '2-digit',
          minute: '2-digit',
          hour12: false,
        },
  )
  return {
    use: tooltip,
    content: (points: readonly ChartPoint[]): ChartTooltipContent => {
      const first = points[0]
      if (!first) return { rows: [] }
      return {
        title: f.format((first.datum as TimeRow).t),
        rows: points.map((p) => ({
          // datum.v, not yValue: in a stacked chart yValue is the running total
          label: label ?? (p.datum as TimeRow).series,
          value: value((p.datum as TimeRow).v),
          color: p.color,
        })),
      }
    },
  }
}

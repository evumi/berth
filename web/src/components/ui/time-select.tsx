import * as React from 'react'
import { timeOptions } from '@/lib/calendar'
import { NativeSelect, type SelectProps } from './select'

const HHMM_RE = /^([01]\d|2[0-3]):[0-5]\d$/

/**
 * A time of day ("HH:MM") picked from a list, in the app's own select. The list steps by
 * `step` minutes; a saved value (and optional `min`/`max` boundaries) off that grid stays selectable.
 */
export function TimeSelect({
  value,
  onChange,
  step = 15,
  min,
  max,
  ...props
}: Omit<SelectProps, 'value' | 'onChange' | 'children' | 'multiple' | 'size'> & {
  value: string
  onChange: (v: string) => void
  step?: number
  min?: string
  max?: string
}) {
  const options = React.useMemo(() => {
    const out = timeOptions(step, value)
    for (const bound of [min, max]) {
      if (bound && HHMM_RE.test(bound) && !out.includes(bound)) out.push(bound)
    }
    out.sort()
    return out
  }, [step, value, min, max])
  return (
    <NativeSelect {...props} value={value} onChange={(e) => onChange(e.target.value)}>
      {options.map((o) => (
        <option key={o} value={o} disabled={(!!min && o < min) || (!!max && o > max)}>
          {o}
        </option>
      ))}
    </NativeSelect>
  )
}

import * as React from 'react'
import { timeOptions } from '@/lib/calendar'
import { NativeSelect, type SelectProps } from './select'

/**
 * A time of day ("HH:MM") picked from a list, in the app's own select. The list steps by
 * `step` minutes; a saved value off that grid stays selectable.
 */
export function TimeSelect({
  value,
  onChange,
  step = 15,
  ...props
}: Omit<SelectProps, 'value' | 'onChange' | 'children' | 'multiple' | 'size'> & { value: string; onChange: (v: string) => void; step?: number }) {
  const options = React.useMemo(() => timeOptions(step, value), [step, value])
  return (
    <NativeSelect {...props} value={value} onChange={(e) => onChange(e.target.value)}>
      {options.map((o) => (
        <option key={o} value={o}>
          {o}
        </option>
      ))}
    </NativeSelect>
  )
}

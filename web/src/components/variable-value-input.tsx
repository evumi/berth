import * as React from 'react'
import { plainSecretTextProps } from '@/lib/form'
import { cn } from '@/lib/utils'
import { Textarea } from '@/components/ui/input'

/**
 * The value field of every variable editor: visible plain text (a masked field hides nothing
 * from the person editing it), multi-line so PEM keys and JSON fit, monospace, and kept away
 * from autofill, spell-check and password managers.
 */
export const VariableValueInput = React.forwardRef<
  HTMLTextAreaElement,
  Omit<React.TextareaHTMLAttributes<HTMLTextAreaElement>, 'onChange' | 'value'> & {
    value: string
    onChange: (v: string) => void
    /** `compact` grows from one line (draft rows); otherwise starts at four lines. */
    compact?: boolean
  }
>(function VariableValueInput({ value, onChange, compact, className, ...props }, ref) {
  return (
    <Textarea
      ref={ref}
      {...plainSecretTextProps}
      {...props}
      rows={compact ? 1 : 4}
      wrap="soft"
      value={value}
      onChange={(e) => onChange(e.target.value)}
      className={cn(
        'resize-y break-all font-mono text-sm leading-5 [field-sizing:content]',
        compact ? 'min-h-10 max-h-40 py-2' : 'min-h-24 max-h-80',
        className,
      )}
    />
  )
})

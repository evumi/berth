import * as React from 'react'
import { ChevronDown } from 'lucide-react'
import { cn } from '@/lib/utils'

export type SelectProps = React.SelectHTMLAttributes<HTMLSelectElement> & { inputSize?: 'sm' | 'md' | 'lg' }

/** Preserve native picker, validation, focus and form semantics while sharing input styling. */
export const NativeSelect = React.forwardRef<HTMLSelectElement, SelectProps>(function NativeSelect(
  { className, children, inputSize = 'lg', ...props }, ref,
) {
  const listbox = props.multiple || (props.size ?? 0) > 1
  return <div className={cn('relative min-w-0', className)}>
    <select {...props} ref={ref} data-select-trigger="" className={cn(
      'w-full min-w-0 appearance-none border border-input bg-surface-medium text-base text-title transition-colors hover:border-input-hover focus-visible:border-focus focus-visible:shadow-none disabled:cursor-not-allowed disabled:bg-fill-weak disabled:text-description aria-invalid:border-danger',
      listbox ? 'rounded-lg p-3' : 'rounded-full pr-9',
      !listbox && (inputSize === 'sm' ? 'h-8 pl-3' : inputSize === 'md' ? 'h-9 pl-3.5' : 'h-10 pl-3.5'),
    )}>{children}</select>
    {!listbox && <ChevronDown aria-hidden className="pointer-events-none absolute right-3 top-1/2 size-3.5 -translate-y-1/2 text-description" />}
  </div>
})

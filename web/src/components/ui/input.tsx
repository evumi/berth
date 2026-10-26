import * as React from 'react'
import { cn } from '@/lib/utils'

// Inputs follow the portal: a pill with a warm border that darkens on hover and turns to the
// focus color on focus. The global :focus-visible ring is replaced by the border here.
const fieldBase =
  'w-full min-w-0 border border-input bg-surface-medium text-title transition-[border-color] duration-100 ease-in-out placeholder:text-helper hover:border-input-hover focus-visible:border-focus focus-visible:shadow-none disabled:cursor-not-allowed disabled:bg-fill-weak disabled:text-description disabled:hover:border-input aria-invalid:border-danger aria-invalid:hover:border-danger read-only:bg-fill-weak'

const inputSize = {
  sm: 'h-8 px-3',
  md: 'h-9 px-3.5',
  lg: 'h-10 px-3.5',
}

type InputProps = React.InputHTMLAttributes<HTMLInputElement> & { inputSize?: keyof typeof inputSize }

export const Input = React.forwardRef<HTMLInputElement, InputProps>(function Input(
  { className, inputSize: s = 'lg', ...props },
  ref,
) {
  return (
    <input ref={ref} className={cn(fieldBase, 'rounded-full text-base', inputSize[s], className)} {...props} />
  )
})

export const Textarea = React.forwardRef<HTMLTextAreaElement, React.TextareaHTMLAttributes<HTMLTextAreaElement>>(
  function Textarea({ className, ...props }, ref) {
    return (
      <textarea
        ref={ref}
        className={cn(fieldBase, 'min-h-20 rounded-lg px-3.5 py-2.5 text-base read-only:bg-surface-medium', className)}
        {...props}
      />
    )
  },
)

type SelectProps = React.SelectHTMLAttributes<HTMLSelectElement> & { inputSize?: keyof typeof inputSize }

export const NativeSelect = React.forwardRef<HTMLSelectElement, SelectProps>(function NativeSelect(
  { className, children, inputSize: s = 'lg', ...props },
  ref,
) {
  return (
    <div className={cn('relative min-w-0', className)}>
      <select
        ref={ref}
        className={cn(fieldBase, 'cursor-pointer appearance-none truncate rounded-full pr-9 text-base', inputSize[s])}
        {...props}
      >
        {children}
      </select>
      <svg
        className="pointer-events-none absolute right-3.5 top-1/2 size-3.5 -translate-y-1/2 text-description"
        viewBox="0 0 16 16"
        fill="none"
        aria-hidden
      >
        <path d="m4 6 4 4 4-4" stroke="currentColor" strokeWidth="1.6" strokeLinecap="round" strokeLinejoin="round" />
      </svg>
    </div>
  )
})

/** A search-style input with a leading icon inside the pill. */
export const IconInput = React.forwardRef<
  HTMLInputElement,
  InputProps & { icon: React.ReactNode; wrapperClassName?: string }
>(function IconInput({ icon, wrapperClassName, className, inputSize: s = 'md', ...props }, ref) {
  return (
    <div className={cn('relative min-w-0', wrapperClassName)}>
      <span className="pointer-events-none absolute left-3.5 top-1/2 -translate-y-1/2 text-helper [&_svg]:size-4">
        {icon}
      </span>
      <Input ref={ref} inputSize={s} className={cn('pl-10', className)} {...props} />
    </div>
  )
})

export function Label({ className, ...props }: React.LabelHTMLAttributes<HTMLLabelElement>) {
  return <label className={cn('text-base font-medium text-title', className)} {...props} />
}

export function Field({
  label,
  hint,
  error,
  htmlFor,
  optional,
  children,
  className,
}: {
  label?: React.ReactNode
  hint?: React.ReactNode
  error?: React.ReactNode
  htmlFor?: string
  optional?: string
  children: React.ReactNode
  className?: string
}) {
  return (
    <div className={cn('flex min-w-0 flex-col gap-1.5', className)}>
      {label && (
        <Label htmlFor={htmlFor} className="flex items-baseline gap-1.5">
          {label}
          {optional && <span className="font-desc text-xs font-normal text-description">{optional}</span>}
        </Label>
      )}
      {children}
      {error ? (
        <p className="font-desc text-xs text-danger-fg" role="alert">
          {error}
        </p>
      ) : hint ? (
        <p className="font-desc text-xs text-description">{hint}</p>
      ) : null}
    </div>
  )
}

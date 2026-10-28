import * as React from 'react'
import { cn } from '@/lib/utils'

const fieldBase =
  'w-full min-w-0 border border-input bg-surface-medium text-title transition-[border-color] duration-100 ease-out placeholder:text-helper enabled:hover:border-input-hover focus-visible:border-focus focus-visible:outline-none focus-visible:shadow-[0_0_0_2px_var(--bg),0_0_0_4px_var(--focus)] disabled:cursor-default disabled:border-border-light disabled:bg-fill-weak disabled:text-disabled disabled:placeholder:text-disabled aria-invalid:border-danger aria-invalid:hover:border-danger aria-invalid:focus-visible:border-danger read-only:border-border-light read-only:bg-fill-weak'

const inputSize = {
  sm: 'h-8 px-3',
  md: 'h-9 px-3',
  lg: 'h-10 px-3',
}

type InputProps = React.InputHTMLAttributes<HTMLInputElement> & { inputSize?: keyof typeof inputSize }

export const Input = React.forwardRef<HTMLInputElement, InputProps>(function Input(
  { className, inputSize: s = 'lg', ...props },
  ref,
) {
  return (
    <input ref={ref} className={cn(fieldBase, 'rounded-sm text-base', inputSize[s], className)} {...props} />
  )
})

export const Textarea = React.forwardRef<HTMLTextAreaElement, React.TextareaHTMLAttributes<HTMLTextAreaElement>>(
  function Textarea({ className, ...props }, ref) {
    return (
      <textarea
        ref={ref}
        className={cn(fieldBase, 'min-h-20 rounded-sm px-3.5 py-2.5 text-base read-only:bg-surface-medium', className)}
        {...props}
      />
    )
  },
)

export { NativeSelect } from './select'

const choiceBase = 'relative grid size-4 shrink-0 cursor-pointer appearance-none place-content-center border border-input bg-surface text-on-primary transition-colors duration-100 ease-out enabled:hover:border-input-hover enabled:hover:bg-fill-weak checked:border-primary checked:bg-primary checked:enabled:hover:bg-primary-hover checked:enabled:active:bg-primary-pressed focus-visible:outline-none focus-visible:shadow-[0_0_0_2px_var(--bg),0_0_0_4px_var(--focus)] disabled:cursor-default disabled:border-border-light disabled:bg-fill-weak disabled:checked:bg-primary-disabled aria-invalid:border-danger'

export const Checkbox = React.forwardRef<HTMLInputElement, React.InputHTMLAttributes<HTMLInputElement>>(function Checkbox({ className, ...props }, ref) {
  return <input {...props} ref={ref} type="checkbox" className={cn(choiceBase,
    "rounded after:hidden after:size-3 after:bg-on-primary checked:after:block after:mask-[url('data:image/svg+xml,%3Csvg%20xmlns=%22http://www.w3.org/2000/svg%22%20viewBox=%220%200%2024%2024%22%20fill=%22none%22%20stroke=%22currentColor%22%20stroke-width=%222%22%20stroke-linecap=%22round%22%20stroke-linejoin=%22round%22%3E%3Cpath%20d=%22m20%206-11%2011-5-5%22/%3E%3C/svg%3E')] indeterminate:border-primary indeterminate:bg-primary indeterminate:after:block indeterminate:after:h-0.5 indeterminate:after:w-2.5 indeterminate:after:mask-none disabled:indeterminate:bg-primary-disabled", className)} />
})

export const Radio = React.forwardRef<HTMLInputElement, React.InputHTMLAttributes<HTMLInputElement>>(function Radio({ className, ...props }, ref) {
  return <input {...props} ref={ref} type="radio" className={cn(choiceBase, 'rounded-full after:hidden after:size-1.5 after:rounded-full after:bg-on-primary checked:after:block', className)} />
})

/** A text input with a decorative leading icon. */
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

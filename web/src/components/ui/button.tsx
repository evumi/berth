import * as React from 'react'
import { Slot } from 'radix-ui'
import { cva, type VariantProps } from 'class-variance-authority'
import { cn } from '@/lib/utils'

// Pill buttons. primary = black on light / white on dark; secondary = a warm tint; outline and
// ghost for quieter actions. Sizes follow the portal scale: xs 24, sm 32, md 36, lg 40, xl 48.
export const buttonVariants = cva(
  'relative inline-flex shrink-0 select-none items-center justify-center whitespace-nowrap rounded-full border border-transparent font-medium transition-[background-color,border-color,color,transform] duration-100 ease-in-out active:scale-[0.98] disabled:pointer-events-none aria-disabled:pointer-events-none [&_svg]:shrink-0',
  {
    variants: {
      variant: {
        primary:
          'bg-primary text-on-primary hover:bg-primary-hover active:bg-primary-pressed disabled:bg-primary-disabled disabled:text-on-primary-disabled aria-disabled:bg-primary-disabled aria-disabled:text-on-primary-disabled',
        secondary:
          'bg-secondary text-title hover:bg-secondary-hover active:bg-secondary-pressed disabled:bg-secondary-disabled disabled:text-disabled aria-disabled:bg-secondary-disabled aria-disabled:text-disabled',
        outline:
          'border-border bg-transparent text-subtitle hover:bg-tertiary-hover hover:text-title active:bg-tertiary-pressed disabled:text-disabled',
        ghost:
          'bg-transparent text-subtitle hover:bg-tertiary-hover hover:text-title active:bg-tertiary-pressed disabled:text-disabled',
        danger:
          'bg-danger text-white hover:bg-danger-hover active:bg-danger-pressed disabled:bg-primary-disabled disabled:text-on-primary-disabled',
        'danger-ghost': 'bg-transparent text-danger-fg hover:bg-danger-bg active:bg-danger-bg disabled:text-disabled',
        link: 'h-auto rounded-xs border-0 px-0 text-title underline decoration-border underline-offset-4 hover:decoration-current active:scale-100',
      },
      size: {
        xs: 'h-6 gap-1 px-2.5 text-xs [&_svg]:size-3',
        sm: 'h-8 gap-1 px-3 text-base [&_svg]:size-4 has-[>svg:first-child]:pl-2',
        md: 'h-9 gap-1.5 px-3.5 text-base [&_svg]:size-4 has-[>svg:first-child]:pl-2.5',
        lg: 'h-10 gap-1.5 px-4 text-base [&_svg]:size-[18px] has-[>svg:first-child]:pl-3',
        xl: 'h-12 gap-2 px-6 text-lg [&_svg]:size-5 has-[>svg:first-child]:pl-4',
        'icon-xs': 'size-6 [&_svg]:size-3',
        'icon-sm': 'size-8 [&_svg]:size-4',
        icon: 'size-9 [&_svg]:size-4',
        'icon-lg': 'size-10 [&_svg]:size-[18px]',
      },
    },
    compoundVariants: [{ variant: 'link', className: 'h-auto px-0' }],
    defaultVariants: { variant: 'secondary', size: 'md' },
  },
)

export interface ButtonProps
  extends React.ButtonHTMLAttributes<HTMLButtonElement>,
    VariantProps<typeof buttonVariants> {
  asChild?: boolean
  loading?: boolean
}

export const Button = React.forwardRef<HTMLButtonElement, ButtonProps>(function Button(
  { className, variant, size, asChild, loading, children, disabled, ...props },
  ref,
) {
  const Comp = asChild ? Slot.Root : 'button'
  return (
    <Comp
      ref={ref}
      className={cn(buttonVariants({ variant, size }), className)}
      disabled={disabled || loading}
      aria-busy={loading || undefined}
      {...props}
    >
      {asChild ? (
        children
      ) : (
        <>
          {loading && <Spinner />}
          {children}
        </>
      )}
    </Comp>
  )
})

export function Spinner({ className }: { className?: string }) {
  return (
    <svg className={cn('size-4 animate-spin', className)} viewBox="0 0 16 16" fill="none" aria-hidden>
      <circle cx="8" cy="8" r="6" stroke="currentColor" strokeOpacity="0.25" strokeWidth="1.8" />
      <path d="M14 8a6 6 0 0 0-6-6" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" />
    </svg>
  )
}

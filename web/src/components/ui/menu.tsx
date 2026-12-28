import * as React from 'react'
import { DropdownMenu as M, Tooltip as T, Switch as S, Collapsible as C } from 'radix-ui'
import { cn } from '@/lib/utils'

export const Menu = M.Root
export const MenuTrigger = M.Trigger
export const MenuGroup = M.Group
export const MenuRadioGroup = M.RadioGroup

export function MenuContent({
  className,
  align = 'start',
  onCloseAutoFocus,
  ...props
}: React.ComponentProps<typeof M.Content>) {
  const content = React.useRef<HTMLDivElement>(null)
  const trigger = React.useRef<HTMLElement | null>(null)
  return (
    <M.Portal>
      <M.Content
        ref={(element) => {
          content.current = element
          const id = element?.getAttribute('aria-labelledby')
          if (id) trigger.current = document.getElementById(id)
        }}
        onCloseAutoFocus={(event) => {
          onCloseAutoFocus?.(event)
          if (event.defaultPrevented) return
          // Menu dismissal must not take focus back out of the dialog its item just opened.
          const replacement = Array.from(document.querySelectorAll<HTMLElement>('[role="dialog"][data-state="open"], [role="alertdialog"][data-state="open"], [role="menu"][data-state="open"]'))
            .some((element) => element !== content.current && !element.contains(trigger.current))
          if (replacement) event.preventDefault()
        }}
        align={align}
        sideOffset={6}
        collisionPadding={8}
        className={cn(
          'z-50 max-h-[var(--radix-dropdown-menu-content-available-height)] min-w-52 overflow-x-hidden overflow-y-auto rounded-lg bg-surface-medium p-1 shadow-popover ring-[0.5px] ring-border-light data-[state=open]:animate-pop-in',
          className,
        )}
        {...props}
      />
    </M.Portal>
  )
}

const itemCls =
  'relative flex min-h-9 cursor-default select-none items-center gap-2 rounded-md px-2 py-2 text-base text-body outline-none focus-visible:shadow-none data-[disabled]:text-disabled data-[highlighted]:bg-fill-weak [&_svg]:size-4 [&_svg]:shrink-0 [&_svg]:text-subtitle'

export function MenuItem({ className, ...props }: React.ComponentProps<typeof M.Item>) {
  return <M.Item className={cn(itemCls, className)} {...props} />
}

export function MenuRadioItem({ className, children, ...props }: React.ComponentProps<typeof M.RadioItem>) {
  return (
    <M.RadioItem className={cn(itemCls, 'pr-8', className)} {...props}>
      {children}
      <M.ItemIndicator className="absolute right-2.5 inline-flex">
        <svg viewBox="0 0 16 16" className="size-3.5 !text-title" fill="none" aria-hidden>
          <path d="m3.5 8.5 3 3 6-7" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" />
        </svg>
      </M.ItemIndicator>
    </M.RadioItem>
  )
}

export function MenuLabel({ className, ...props }: React.ComponentProps<typeof M.Label>) {
  return <M.Label className={cn('px-2 pb-1 pt-2 text-xs font-medium text-description', className)} {...props} />
}

export function MenuSeparator() {
  return <M.Separator className="mx-2 my-1 h-px bg-border-light" />
}

const HasTooltipProvider = React.createContext(false)

/** Single app-level Tooltip.Provider hoisted into the shell so Tooltips share skip-delay state. */
export function TooltipProvider({ children }: { children: React.ReactNode }) {
  return (
    <T.Provider delayDuration={300} skipDelayDuration={150}>
      <HasTooltipProvider.Provider value>{children}</HasTooltipProvider.Provider>
    </T.Provider>
  )
}

export function Tooltip({
  content,
  children,
  side = 'top',
}: {
  content: React.ReactNode
  children: React.ReactNode
  side?: 'top' | 'bottom' | 'left' | 'right'
}) {
  const hasProvider = React.useContext(HasTooltipProvider)
  const tree = (
    <T.Root>
      <T.Trigger asChild>{children}</T.Trigger>
      <T.Portal>
        <T.Content
          side={side}
          sideOffset={6}
          className="z-50 max-w-80 rounded-sm bg-surface-strong px-2 py-1 font-desc text-xs text-body shadow-popover ring-[0.5px] ring-border-light data-[state=delayed-open]:animate-fade-in"
        >
          {content}
        </T.Content>
      </T.Portal>
    </T.Root>
  )
  return hasProvider ? tree : <T.Provider delayDuration={300} skipDelayDuration={150}>{tree}</T.Provider>
}

export function Switch({ className, ...props }: React.ComponentProps<typeof S.Root>) {
  return (
    <S.Root
      className={cn(
        'peer inline-flex h-6 w-[42px] shrink-0 cursor-pointer items-center rounded-full bg-border p-[3px] transition-colors duration-100 disabled:cursor-not-allowed disabled:opacity-50 data-[state=checked]:bg-primary',
        className,
      )}
      {...props}
    >
      <S.Thumb className="block size-[18px] rounded-full bg-white shadow-xs transition-transform duration-200 ease-out data-[state=checked]:translate-x-[18px] dark:data-[state=checked]:bg-black" />
    </S.Root>
  )
}

export const Collapsible = C.Root
export const CollapsibleTrigger = C.Trigger
export const CollapsibleContent = C.Content

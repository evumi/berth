import * as React from 'react'
import { Dialog as D } from 'radix-ui'
import { X } from 'lucide-react'
import { cn } from '@/lib/utils'

export const Dialog = D.Root
export const DialogTrigger = D.Trigger
export const DialogClose = D.Close

// A bottom sheet on phones, a centered 480 px card from sm up.
export function DialogContent({
  title,
  description,
  children,
  className,
  footer,
  onCloseAutoFocus,
}: {
  title: React.ReactNode
  description?: React.ReactNode
  children?: React.ReactNode
  footer?: React.ReactNode
  className?: string
  onCloseAutoFocus?: (event: Event) => void
}) {
  return (
    <D.Portal>
      <D.Overlay className="fixed inset-0 z-50 bg-overlay data-[state=open]:animate-fade-in" />
      <D.Content
        onCloseAutoFocus={onCloseAutoFocus}
        // In a code editor that keeps Tab for indenting, the first Esc releases Tab (WCAG 2.1.2)
        // instead of closing the dialog and dropping what was typed; the next Esc closes it.
        onEscapeKeyDown={(e) => {
          if (e.target instanceof HTMLElement && e.target.dataset.codeEditor === 'capture') {
            // Radix listens during capture; let the editor receive Esc and release Tab.
            e.preventDefault()
          } else {
            e.stopPropagation()
          }
        }}
        className={cn(
          'fixed inset-x-0 bottom-0 z-50 flex max-h-[92dvh] flex-col rounded-t-xl bg-surface shadow-modal outline-none ring-[0.5px] ring-border data-[state=open]:animate-pop-in',
          'sm:inset-auto sm:left-1/2 sm:top-[12vh] sm:max-h-[80vh] sm:w-[calc(100vw-2rem)] sm:max-w-[480px] sm:-translate-x-1/2 sm:rounded-lg',
          className,
        )}
      >
        <div className="flex items-start gap-2 pb-1 pl-5 pr-4 pt-4">
          <div className="min-w-0 flex-1 pt-[3px]">
            <D.Title className="text-xl font-medium text-title [overflow-wrap:anywhere]">{title}</D.Title>
            {description ? (
              <D.Description className="mt-1 font-desc text-base text-description">{description}</D.Description>
            ) : (
              <D.Description className="sr-only">{typeof title === 'string' ? title : ''}</D.Description>
            )}
          </div>
          <D.Close className="grid size-8 shrink-0 place-items-center rounded-full text-subtitle transition-colors hover:bg-tertiary-hover hover:text-title">
            <X className="size-4" />
            <span className="sr-only">Close</span>
          </D.Close>
        </div>
        {children ? (
          <div className="min-h-0 flex-1 overflow-y-auto px-5 pb-4 pt-2 text-base text-body scrollbar-thin">{children}</div>
        ) : (
          <div className="h-3" />
        )}
        {footer && (
          <div className="flex flex-col-reverse gap-2 px-4 pb-4 pt-1 sm:flex-row sm:justify-end">{footer}</div>
        )}
      </D.Content>
    </D.Portal>
  )
}

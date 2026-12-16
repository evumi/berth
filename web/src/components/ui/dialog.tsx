import * as React from 'react'
import { Dialog as D } from 'radix-ui'
import { X } from 'lucide-react'
import { cn } from '@/lib/utils'

const ReturnFocus = React.createContext<React.RefObject<HTMLElement | null> | null>(null)

export function Dialog({ open, defaultOpen, onOpenChange, ...props }: React.ComponentProps<typeof D.Root>) {
  const [internalOpen, setInternalOpen] = React.useState(defaultOpen ?? false)
  const visible = open ?? internalOpen
  const wasOpen = React.useRef(false)
  const opener = React.useRef<HTMLElement | null>(null)
  // Capture before portal mounting and field autofocus, including controlled openings.
  if (visible && !wasOpen.current && typeof document !== 'undefined') opener.current = returnTarget()
  wasOpen.current = visible
  return <ReturnFocus.Provider value={opener}><D.Root {...props} open={visible} onOpenChange={(value) => {
    if (open === undefined) setInternalOpen(value)
    onOpenChange?.(value)
  }} /></ReturnFocus.Provider>
}
export const DialogTrigger = D.Trigger
export const DialogClose = D.Close

// A menu item disappears when it opens a dialog; return to its persistent trigger instead.
function returnTarget(): HTMLElement | null {
  const active = document.activeElement
  if (!(active instanceof HTMLElement) || active === document.body) return null
  const menu = active.closest('[role="menu"]')
  const trigger = menu?.getAttribute('aria-labelledby')
  return trigger ? document.getElementById(trigger) : active
}

type DialogContentProps = {
  title: React.ReactNode
  description?: React.ReactNode
  children?: React.ReactNode
  footer?: React.ReactNode
  className?: string
  dismissible?: boolean
  /** Adds hairline header/footer dividers and roomier scroll padding for tall form dialogs. */
  divided?: boolean
  onOpenAutoFocus?: (event: Event) => void
  onCloseAutoFocus?: (event: Event) => void
}

// Mount the surface inside the portal so each opening captures focus before child autofocus.
export function DialogContent(props: DialogContentProps) {
  return <D.Portal><DialogSurface {...props} /></D.Portal>
}

// A bottom sheet on phones, a centered 480 px card from sm up.
function DialogSurface({
  title,
  description,
  children,
  className,
  footer,
  onCloseAutoFocus,
  onOpenAutoFocus,
  dismissible = true,
  divided = false,
}: DialogContentProps) {
  const returnFocus = React.useContext(ReturnFocus)
  const [opener] = React.useState(() => returnFocus?.current ?? returnTarget())
  const content = React.useRef<HTMLDivElement>(null)
  return (
    <>
      <D.Overlay className="fixed inset-0 z-50 bg-overlay data-[state=open]:animate-fade-in" />
      <D.Content
        ref={content}
        onOpenAutoFocus={onOpenAutoFocus}
        onCloseAutoFocus={(event) => {
          if (onCloseAutoFocus) {
            onCloseAutoFocus(event)
            return
          }
          event.preventDefault()
          if (!opener?.isConnected || opener.closest('[inert]') || !opener.getClientRects().length) return
          // A replacement dialog/menu owns focus; a parent overlay may still receive it.
          const other = Array.from(document.querySelectorAll<HTMLElement>('[role="dialog"][data-state="open"], [role="alertdialog"][data-state="open"], [role="menu"][data-state="open"]'))
            .some((element) => element !== content.current && !element.contains(opener))
          if (!other) opener.focus({ preventScroll: true })
        }}
        onPointerDownOutside={(event) => { event.preventDefault() }}
        onInteractOutside={(event) => { event.preventDefault() }}
        // In a code editor that keeps Tab for indenting, the first Esc releases Tab (WCAG 2.1.2)
        // instead of closing the dialog and dropping what was typed; the next Esc closes it.
        onEscapeKeyDown={(e) => {
          if (!dismissible || (e.target instanceof HTMLElement && e.target.dataset.codeEditor === 'capture')) {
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
        <div className={cn('flex items-start gap-2', divided ? 'border-b border-border-light pb-3.5 pl-6 pr-4 pt-4' : 'pb-1 pl-5 pr-4 pt-4')}>
          <div className="min-w-0 flex-1 pt-[3px]">
            <D.Title className="text-xl font-medium text-title [overflow-wrap:anywhere]">{title}</D.Title>
            {description ? (
              <D.Description className="mt-1 font-desc text-base text-description">{description}</D.Description>
            ) : (
              <D.Description className="sr-only">{typeof title === 'string' ? title : ''}</D.Description>
            )}
          </div>
          <D.Close disabled={!dismissible} className="grid size-8 shrink-0 place-items-center rounded-full text-subtitle transition-colors hover:bg-tertiary-hover hover:text-title">
            <X className="size-4" />
            <span className="sr-only">Close</span>
          </D.Close>
        </div>
        {children ? (
          <div className={cn('min-h-0 flex-1 overflow-y-auto text-base text-body scrollbar-thin', divided ? 'px-6 py-5' : 'px-5 pb-4 pt-2')}>{children}</div>
        ) : (
          <div className="h-3" />
        )}
        {footer && (
          <div className={cn('flex flex-col-reverse gap-2 sm:flex-row sm:justify-end', divided ? 'border-t border-border-light px-6 py-3.5' : 'px-4 pb-4 pt-1')}>{footer}</div>
        )}
      </D.Content>
    </>
  )
}

import * as React from 'react'
import { Button } from './ui/button'
import { Dialog, DialogContent } from './ui/dialog'
import { useT } from '@/i18n'

/** Promise-free confirm: render it with `open`, act in `onConfirm`. */
export function ConfirmDialog({
  open,
  onOpenChange,
  title,
  body,
  children,
  confirmLabel,
  danger,
  loading,
  confirmDisabled,
  onConfirm,
}: {
  open: boolean
  onOpenChange: (v: boolean) => void
  title: React.ReactNode
  body?: React.ReactNode
  /** Below the description (form fields, notices). */
  children?: React.ReactNode
  /** Keeps the confirm button disabled (e.g. a required reason is missing). */
  confirmDisabled?: boolean
  confirmLabel?: React.ReactNode
  danger?: boolean
  loading?: boolean
  onConfirm: () => void
}) {
  const t = useT()
  const cancel = React.useRef<HTMLButtonElement>(null)
  const confirm = React.useRef<HTMLButtonElement>(null)
  return (
    <Dialog open={open} onOpenChange={(value) => { if (!loading) onOpenChange(value) }}>
      <DialogContent
        title={title}
        description={body}
        className="sm:max-w-md"
        dismissible={!loading}
        onOpenAutoFocus={(event) => {
          event.preventDefault()
          const target = danger ? cancel : confirm
          target.current?.focus()
        }}
        footer={
          <>
            <Button ref={cancel} disabled={loading} onClick={() => { if (!loading) onOpenChange(false) }}>{t.common.cancel}</Button>
            <Button ref={confirm} variant={danger ? 'danger' : 'primary'} loading={loading} disabled={confirmDisabled} onClick={() => { if (!loading && !confirmDisabled) onConfirm() }}>
              {confirmLabel ?? t.common.confirm}
            </Button>
          </>
        }
      >
        {children}
      </DialogContent>
    </Dialog>
  )
}

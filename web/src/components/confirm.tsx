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
  confirmLabel,
  danger,
  loading,
  onConfirm,
}: {
  open: boolean
  onOpenChange: (v: boolean) => void
  title: React.ReactNode
  body?: React.ReactNode
  confirmLabel?: React.ReactNode
  danger?: boolean
  loading?: boolean
  onConfirm: () => void
}) {
  const t = useT()
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        title={title}
        description={body}
        className="sm:max-w-md"
        footer={
          <>
            <Button onClick={() => onOpenChange(false)}>{t.common.cancel}</Button>
            <Button variant={danger ? 'danger' : 'primary'} loading={loading} onClick={onConfirm} autoFocus>
              {confirmLabel ?? t.common.confirm}
            </Button>
          </>
        }
      />
    </Dialog>
  )
}

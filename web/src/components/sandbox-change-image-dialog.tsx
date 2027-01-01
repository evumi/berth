import * as React from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { api } from '@/lib/api'
import { qk } from '@/lib/queries'
import type { Sandbox } from '@/lib/types'
import { useT } from '@/i18n'
import { useSandboxText } from '@/i18n/sandboxes'
import { toastError } from '@/components/toast-error'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { toast } from '@/components/ui/feedback'
import { Field, Input } from '@/components/ui/input'

/** Mounted only while open, so the field always starts from the current image. */
export function SandboxChangeImageDialog({
  org,
  sandbox,
  onClose,
}: {
  org: string
  sandbox: Sandbox
  onClose: () => void
}) {
  const t = useT()
  const st = useSandboxText()
  const qc = useQueryClient()
  const [image, setImage] = React.useState(sandbox.image)
  const next = image.trim()
  const unchanged = !next || next === sandbox.image

  const save = useMutation({
    mutationFn: () => api.updateSandbox(org, sandbox.id, { image: next }),
    onSuccess: (updated) => {
      qc.setQueryData(qk.sandbox(org, sandbox.id), updated)
      void qc.invalidateQueries({ queryKey: qk.sandboxesLists(org) })
      toast(st.changeImage.saved)
      onClose()
    },
    onError: (e) => toastError(t, e),
  })

  return (
    <Dialog open onOpenChange={(v) => { if (!v && !save.isPending) onClose() }}>
      <DialogContent
        title={st.changeImage.title}
        description={st.changeImage.body}
        className="sm:max-w-md"
        dismissible={!save.isPending}
        footer={
          <>
            <Button type="button" disabled={save.isPending} onClick={onClose}>
              {t.common.cancel}
            </Button>
            <Button type="submit" form="sbx-image-form" variant="primary" loading={save.isPending} disabled={unchanged}>
              {st.changeImage.submit}
            </Button>
          </>
        }
      >
        <form
          id="sbx-image-form"
          onSubmit={(e) => {
            e.preventDefault()
            if (!unchanged && !save.isPending) save.mutate()
          }}
        >
          <Field label={st.createDialog.imageLabel}>
            <Input
              value={image}
              onChange={(e) => setImage(e.target.value)}
              placeholder={st.createDialog.imagePlaceholder}
              className="font-mono"
              required
            />
          </Field>
        </form>
      </DialogContent>
    </Dialog>
  )
}

import * as React from 'react'
import { Folder, Upload } from 'lucide-react'
import { useMutation } from '@tanstack/react-query'
import { errorText, useT } from '@/i18n'
import { storageApi } from '@/lib/storage'
import { directoryPrefix, folderKey, MAX_UPLOAD_FILES, MAX_UPLOAD_SIZE, uploadKey, validObjectKey } from '@/lib/storage-upload'
import { fmtBytes } from '@/lib/utils'
import { useStorageRefresh, useStorageReturnFocus, type StorageBucketProps } from './storage'
import { Button } from './ui/button'
import { Dialog, DialogContent } from './ui/dialog'
import { Callout, toast } from './ui/feedback'
import { Checkbox, Field, Input } from './ui/input'

type Props = Pick<StorageBucketProps, 'ctx' | 'bucket'> & { prefix: string; onClose: () => void }
type UploadEntry = { file: File; state: 'pending' | 'uploading' | 'done' | 'failed'; error?: string }

export function UploadObjects({ ctx, bucket, prefix, mode, onClose }: Props & { mode: 'files' | 'folder' }) {
  const t = useT()
  const refresh = useStorageRefresh(ctx)
  const returnFocus = useStorageReturnFocus()
  const picker = React.useRef<HTMLInputElement>(null)
  const [entries, setEntries] = React.useState<UploadEntry[]>([])
  const [destination, setDestination] = React.useState(directoryPrefix(prefix))
  const [key, setKey] = React.useState('')
  const [overwrite, setOverwrite] = React.useState(false)
  const [selectionError, setSelectionError] = React.useState('')
  const single = mode === 'files' && entries.length === 1
  const objectKeys = entries.map(({ file }) => single ? key : uploadKey(destination, file, mode === 'folder'))
  const valid = entries.length > 0 && entries.length <= MAX_UPLOAD_FILES && entries.every(({ file }, index) => file.size <= MAX_UPLOAD_SIZE && !!objectKeys[index] && validObjectKey(objectKeys[index]!)) && new Set(objectKeys).size === entries.length
  const done = entries.filter((entry) => entry.state === 'done').length
  const started = entries.some((entry) => entry.state !== 'pending')
  const update = (index: number, change: Partial<UploadEntry>) => setEntries((all) => all.map((entry, i) => i === index ? { ...entry, ...change } : entry))
  const upload = useMutation({ mutationFn: async () => {
    let failures = 0
    for (let index = 0; index < entries.length; index++) {
      if (entries[index]!.state === 'done') continue
      update(index, { state: 'uploading', error: undefined })
      try {
        await storageApi.upload(ctx, bucket.id, objectKeys[index]!, entries[index]!.file, overwrite)
        update(index, { state: 'done' })
      } catch (error) {
        failures++
        update(index, { state: 'failed', error: errorText(t, error) })
      }
    }
    return failures
  }, onSuccess: (failures) => { refresh(); if (!failures) { toast(t.storage.uploaded); onClose() } } })
  function choose(files: FileList | null) {
    if (!files?.length) return
    if (files.length > MAX_UPLOAD_FILES) { setEntries([]); setSelectionError(t.storage.uploadLimit); return }
    setSelectionError('')
    setEntries(Array.from(files, (file) => ({ file, state: 'pending' })))
    if (files.length === 1) setKey(directoryPrefix(prefix) + files[0]!.name)
  }
  return <Dialog open onOpenChange={(open) => { if (!open && !upload.isPending) onClose() }}><DialogContent onCloseAutoFocus={returnFocus} title={mode === 'folder' ? t.storage.uploadFolder : t.storage.upload} footer={<><Button disabled={upload.isPending} onClick={onClose}>{t.common.cancel}</Button><Button form="storage-upload" type="submit" variant="primary" disabled={!valid || upload.isPending} loading={upload.isPending}>{entries.some((entry) => entry.state === 'failed') ? t.storage.retryFailed : t.storage.upload}</Button></>}>
    <form id="storage-upload" className="flex min-w-0 flex-col gap-4" onSubmit={(event) => { event.preventDefault(); if (valid && !upload.isPending) upload.mutate() }}>
      <input ref={picker} id="storage-file" className="sr-only" aria-label={t.storage.file} type="file" multiple {...(mode === 'folder' ? { webkitdirectory: '', directory: '' } : {})} disabled={upload.isPending || started} onChange={(event) => choose(event.target.files)} />
      <Button type="button" variant="outline" className="h-auto min-h-20 justify-center rounded-lg border-dashed py-4" disabled={upload.isPending || started} onClick={() => picker.current?.click()}>{mode === 'folder' ? <Folder /> : <Upload />}{mode === 'folder' ? t.storage.chooseFolder : t.storage.chooseFiles}</Button>
      <p className="font-desc text-xs text-description">{mode === 'folder' ? t.storage.folderUploadHint : t.storage.uploadHint}</p>
      <Field label={single ? t.storage.key : t.storage.uploadDestination} htmlFor="storage-key" hint={single ? t.storage.keyHint : t.storage.folderPathHint}><Input id="storage-key" value={single ? key : destination} disabled={upload.isPending || started} onChange={(event) => single ? setKey(event.target.value) : setDestination(event.target.value)} spellCheck={false} /></Field>
      {!!entries.length && <div className="max-h-52 overflow-auto rounded-lg border border-border-light text-xs" aria-live="polite"><div className="sticky top-0 bg-surface px-3 py-2 font-desc text-description">{t.storage.uploadProgress(done, entries.length)}</div>{entries.map((entry, index) => <div key={index} className="border-t border-border-light px-3 py-2"><div className="flex min-w-0 items-start gap-2"><span className="min-w-0 flex-1 break-all font-mono">{objectKeys[index] || entry.file.name}</span><span className="shrink-0 text-helper">{fmtBytes(entry.file.size)}</span><span className="shrink-0">{t.storage.uploadStates[entry.state]}</span></div>{entry.error && <p className="mt-1 break-words text-danger-fg">{entry.error}</p>}</div>)}</div>}
      {(selectionError || (entries.length > 0 && !valid)) && <Callout tone="danger">{selectionError || t.storage.uploadLimit}</Callout>}
      <label className="flex items-center gap-2 font-desc text-sm text-title"><Checkbox type="checkbox" checked={overwrite} disabled={upload.isPending} onChange={(event) => setOverwrite(event.target.checked)} />{t.storage.overwrite}</label>
      <p className="font-desc text-xs text-description">{t.storage.overwriteHint}</p>
    </form>
  </DialogContent></Dialog>
}

export function CreateStorageFolder({ ctx, bucket, prefix, onClose, onCreated }: Props & { onCreated: (key: string) => void }) {
  const t = useT()
  const refresh = useStorageRefresh(ctx)
  const returnFocus = useStorageReturnFocus()
  const [name, setName] = React.useState('')
  const key = folderKey(prefix, name)
  const create = useMutation({ mutationFn: () => storageApi.upload(ctx, bucket.id, key!, new Blob([], { type: 'application/x-directory' })), onSuccess: () => { refresh(); onCreated(key!) } })
  return <Dialog open onOpenChange={(open) => { if (!open && !create.isPending) onClose() }}><DialogContent onCloseAutoFocus={returnFocus} title={t.storage.createFolder} footer={<><Button disabled={create.isPending} onClick={onClose}>{t.common.cancel}</Button><Button form="storage-create-folder" type="submit" variant="primary" disabled={!key} loading={create.isPending}>{t.common.create}</Button></>}>
    <form id="storage-create-folder" className="flex flex-col gap-4" onSubmit={(event) => { event.preventDefault(); if (key && !create.isPending) create.mutate() }}><Field label={t.storage.folderName} htmlFor="storage-folder-name" hint={key || t.storage.folderNameHint}><Input id="storage-folder-name" autoFocus value={name} disabled={create.isPending} onChange={(event) => setName(event.target.value)} /></Field>{create.error && <Callout tone="danger">{errorText(t, create.error)}</Callout>}</form>
  </DialogContent></Dialog>
}

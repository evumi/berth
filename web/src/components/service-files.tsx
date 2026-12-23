import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { FileText, Pencil, Trash2 } from 'lucide-react'
import { api } from '@/lib/api'
import { utf8Length } from '@/lib/dotenv'
import { plainSecretTextProps } from '@/lib/form'
import { q, qk } from '@/lib/queries'
import type { Environment, Service, ServiceFile, ServiceFileInput } from '@/lib/types'
import { errorText, useT } from '@/i18n'
import { toastError } from '@/components/toast-error'
import { Mono } from '@/components/common'
import { TableSkeleton } from '@/components/ui/data-table'
import { ConfirmDialog } from '@/components/confirm'
import { Button } from '@/components/ui/button'
import { Card, CardHeader } from '@/components/ui/card'
import { Field, Input, Textarea } from '@/components/ui/input'
import { Callout, toast } from '@/components/ui/feedback'
import { SEC_HEAD } from '@/components/project-settings'

const MAX_FILE = 64 * 1024
const MAX_PATH_BYTES = 512

/** Mirrors core.ValidServiceFilePath on the trimmed path. */
export function validatePath(raw: string): boolean {
  const p = raw.trim()
  if (!p.startsWith('/') || p === '/' || utf8Length(p) > MAX_PATH_BYTES) return false
  if (/[\u0000-\u001f\u007f-\u009f]/.test(p)) return false
  if (/^\/(proc|sys|dev)(\/|$)/.test(p)) return false
  return p.slice(1).split('/').every((seg) => seg !== '' && seg !== '.' && seg !== '..')
}

/**
 * The PUT body for a save. A save replaces the whole row, so what the user left blank keeps the
 * replaced file's mode and owner; the server's defaults (444, 0:0) apply only to a new path.
 */
export function fileInput(
  items: Pick<ServiceFile, 'path' | 'mode' | 'uid' | 'gid'>[],
  f: { path: string; content: string; mode: string; uid: string; gid: string },
): ServiceFileInput {
  const path = f.path.trim()
  const replaced = items.find((x) => x.path === path)
  const m = f.mode.trim() ? parseInt(f.mode, 8) : replaced?.mode
  const u = f.uid.trim() ? parseInt(f.uid, 10) : replaced?.uid
  const g = f.gid.trim() ? parseInt(f.gid, 10) : replaced?.gid
  return { path, content: f.content, ...(m !== undefined ? { mode: m } : {}), ...(u !== undefined ? { uid: u } : {}), ...(g !== undefined ? { gid: g } : {}) }
}

/**
 * The service's config files in this environment: path, size and mode. The content is write-only
 * (it is never sent back), so replacing a file means typing it again.
 */
export function ServiceFilesCard({ org, svc, env, canWrite }: { org: string; svc: Service; env: Environment; canWrite: boolean }) {
  const t = useT()
  const s = t.serviceFiles
  const qc = useQueryClient()
  const files = useQuery(q.serviceFiles(org, env.id, svc.id))
  const [path, setPath] = React.useState('')
  const [content, setContent] = React.useState('')
  const [mode, setMode] = React.useState('')
  const [uid, setUid] = React.useState('')
  const [gid, setGid] = React.useState('')
  const [attempted, setAttempted] = React.useState(false)
  const [removing, setRemoving] = React.useState<ServiceFile | null>(null)
  const items = files.data?.items ?? []
  const refresh = () => qc.invalidateQueries({ queryKey: qk.serviceFiles(org, env.id, svc.id) })

  const pathOk = validatePath(path)
  const modeOk = mode.trim() === '' || (/^[0-7]{1,4}$/.test(mode.trim()) && parseInt(mode, 8) <= 0o777)
  const idOk = (v: string) => v.trim() === '' || (/^\d{1,10}$/.test(v.trim()) && parseInt(v, 10) <= 2147483647)
  const ownerOk = idOk(uid) && idOk(gid)
  const sizeOk = utf8Length(content) <= MAX_FILE
  const save = useMutation({
    mutationFn: (input: ServiceFileInput) => api.putServiceFile(org, env.id, svc.id, input),
    // The content is a secret: never keep it in the mutation cache.
    gcTime: 0,
    onSuccess: (f) => {
      toast(s.saved(f.path))
      setPath('')
      setContent('')
      setMode('')
      setUid('')
      setGid('')
      setAttempted(false)
      void refresh()
    },
    onError: (e) => toastError(t, e),
  })
  const remove = useMutation({
    mutationFn: (f: ServiceFile) => api.deleteServiceFile(org, env.id, svc.id, f.id),
    onSuccess: () => {
      setRemoving(null)
      void refresh()
    },
    onError: (e) => toastError(t, e),
  })
  const submit = (e: React.FormEvent) => {
    e.preventDefault()
    if (files.isPending) return
    setAttempted(true)
    if (pathOk && modeOk && ownerOk && sizeOk) {
      save.mutate(fileInput(items, { path, content, mode, uid, gid }))
    }
  }

  return (
    <Card data-testid="service-files">
      <CardHeader className={SEC_HEAD} icon={<FileText />} title={s.title} description={s.description} />
      {files.isPending ? (
        <div className="py-4" data-testid="service-files-loading">
          <TableSkeleton rows={2} cols={1} />
        </div>
      ) : files.isError ? (
        <p className="py-4 text-sm text-subtitle">{errorText(t, files.error)}</p>
      ) : items.length === 0 ? (
        <p className="py-4 text-sm text-subtitle">{s.empty}</p>
      ) : (
        <ul className="flex flex-col divide-y divide-border-light py-2">
          {items.map((f) => (
            <li key={f.id} className="flex flex-wrap items-center justify-between gap-2 py-2">
              <span className="flex min-w-0 items-center gap-3">
                <Mono className="break-all text-sm text-title">{f.path}</Mono>
                <span className="font-desc text-xs text-description">
                  {s.size(f.size)} · {f.mode.toString(8).padStart(3, '0')} · {f.uid}:{f.gid}
                </span>
              </span>
              {canWrite && (
                <span className="flex items-center gap-1">
                  <Button
                    type="button"
                    size="icon-sm"
                    variant="ghost"
                    aria-label={s.replace(f.path)}
                    onClick={() => {
                      setPath(f.path)
                      setMode(f.mode.toString(8))
                      setUid(String(f.uid))
                      setGid(String(f.gid))
                      setContent('')
                    }}
                  >
                    <Pencil />
                  </Button>
                  <Button type="button" size="icon-sm" variant="ghost" aria-label={s.remove(f.path)} onClick={() => setRemoving(f)}>
                    <Trash2 />
                  </Button>
                </span>
              )}
            </li>
          ))}
        </ul>
      )}
      {env.kind === 'preview' && !files.isPending && items.length === 0 && (
        <div className="pb-4">
          <Callout>{s.previewNote}</Callout>
        </div>
      )}
      {canWrite && (
        <form onSubmit={submit} className="flex flex-col gap-4 border-t border-border-light pt-4" noValidate>
          <div className="grid gap-4 sm:grid-cols-[1fr_7rem_6rem_6rem]">
            <Field label={s.path} hint={s.pathHint} error={attempted && !pathOk ? s.badPath : undefined} htmlFor="sf-path">
              <Input id="sf-path" value={path} spellCheck={false} placeholder="/etc/app/config.yml" onChange={(e) => setPath(e.target.value)} className="font-mono text-sm" />
            </Field>
            <Field label={s.mode} hint={s.modeHint} error={attempted && !modeOk ? s.badMode : undefined} htmlFor="sf-mode">
              <Input id="sf-mode" value={mode} spellCheck={false} placeholder="444" onChange={(e) => setMode(e.target.value)} className="font-mono text-sm" />
            </Field>
            <Field label={s.uid} hint={s.ownerHint} error={attempted && !idOk(uid) ? s.badOwner : undefined} htmlFor="sf-uid">
              <Input id="sf-uid" value={uid} inputMode="numeric" spellCheck={false} placeholder="0" onChange={(e) => setUid(e.target.value)} className="font-mono text-sm" />
            </Field>
            <Field label={s.gid} error={attempted && !idOk(gid) ? s.badOwner : undefined} htmlFor="sf-gid">
              <Input id="sf-gid" value={gid} inputMode="numeric" spellCheck={false} placeholder="0" onChange={(e) => setGid(e.target.value)} className="font-mono text-sm" />
            </Field>
          </div>
          <Field label={s.content} hint={s.contentHint} error={attempted && !sizeOk ? s.tooLarge : undefined} htmlFor="sf-content">
            <Textarea id="sf-content" {...plainSecretTextProps} value={content} rows={8} onChange={(e) => setContent(e.target.value)} className="font-mono text-sm" />
          </Field>
          <div>
            <Button type="submit" disabled={files.isPending} loading={save.isPending}>
              {s.add}
            </Button>
          </div>
        </form>
      )}
      <ConfirmDialog
        open={removing !== null}
        onOpenChange={(v) => !v && setRemoving(null)}
        title={s.deleteTitle}
        body={removing ? s.deleteBody(removing.path) : undefined}
        confirmLabel={s.deleteConfirm}
        danger
        loading={remove.isPending}
        onConfirm={() => removing && remove.mutate(removing)}
      />
    </Card>
  )
}

import * as React from 'react'
import { useNavigate } from '@tanstack/react-router'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { CloudUpload, FileUp, FolderOpen, X } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { qk } from '@/lib/queries'
import {
  droppedFiles,
  packStaticFiles,
  pickedFiles,
  selectSiteFiles,
  StaticPackError,
  type SiteFile,
  type StaticSelection,
} from '@/lib/static-pack'
import { cn, fmtBytes } from '@/lib/utils'
import { errorText, useT } from '@/i18n'
import { useServiceEnv } from '../service-ctx'
import { Button } from '../ui/button'
import { Dialog, DialogContent } from '../ui/dialog'
import { Callout, toast } from '../ui/feedback'
import { Field, Input } from '../ui/input'

type Progress = { stage: 'packing' | 'sending'; percent: number }
export function useStaticFiles() {
  const t = useT()
  const [selection, setSelection] = React.useState<StaticSelection>()
  const [error, setError] = React.useState('')
  const [reading, setReading] = React.useState(false)
  const [progress, setProgress] = React.useState<Progress>()
  const request = React.useRef(0)
  const choose = React.useCallback(
    async (files?: SiteFile[] | Promise<SiteFile[]>) => {
      const id = ++request.current
      setReading(!!files)
      setSelection(undefined)
      setError('')
      if (!files) return
      try {
        const next = await selectSiteFiles(await files)
        if (id === request.current) setSelection(next)
      } catch (err) {
        if (id === request.current) setError(t.staticSite.workbench[err instanceof StaticPackError ? err.code : 'read'])
      } finally {
        if (id === request.current) setReading(false)
      }
    },
    [t],
  )
  async function publish(org: string, service: string, environment_id: string, message?: string, base_deployment_id = '') {
    if (!selection) throw new StaticPackError('empty')
    const update = (stage: Progress['stage']) => (n: number, total: number) => {
      const percent = total ? Math.floor((100 * n) / total) : 0
      setProgress((prev) => (prev?.stage === stage && prev.percent === percent ? prev : { stage, percent }))
    }
    try {
      update('packing')(0, 0)
      const file = await packStaticFiles(selection, update('packing'))
      update('sending')(0, 0)
      return await api.uploadStatic(
        org,
        service,
        file,
        {
          environment_id,
          message: message?.trim(),
          base_deployment_id,
          strip_root: selection.archive ? 'auto' : false,
        },
        update('sending'),
      )
    } finally {
      setProgress(undefined)
    }
  }
  return { selection, choose, error, reading, progress, publish }
}

type Picker = ReturnType<typeof useStaticFiles>

export function StaticDropzone({ files, disabled }: { files: Picker; disabled: boolean }) {
  const t = useT()
  const w = t.staticSite.workbench
  const file = React.useRef<HTMLInputElement>(null)
  const folder = React.useRef<HTMLInputElement>(null)
  const [over, setOver] = React.useState(false)
  const { choose, selection, reading, progress, error } = files
  function pick(e: React.ChangeEvent<HTMLInputElement>) {
    if (e.target.files?.length) void choose(pickedFiles(e.target.files))
    e.target.value = ''
  }
  return (
    <div className="grid min-w-0 gap-3">
      <div
        className={cn(
          'flex min-w-0 flex-col items-center gap-3 rounded-lg border border-dashed border-border px-4 py-6 text-center',
          over && 'border-primary bg-fill-weak',
        )}
        onDragOver={(e) => {
          e.preventDefault()
          e.stopPropagation()
          if (!disabled) setOver(true)
        }}
        onDragLeave={() => setOver(false)}
        onDrop={(e) => {
          e.preventDefault()
          e.stopPropagation()
          setOver(false)
          if (!disabled) void choose(droppedFiles(e.dataTransfer))
        }}
      >
        <input type="file" multiple hidden ref={file} onChange={pick} />
        <input type="file" multiple hidden ref={folder} {...{ webkitdirectory: '' }} onChange={pick} />
        {selection ? (
          <div className="flex max-w-full items-center gap-2 text-sm">
            <span className="min-w-0 [overflow-wrap:anywhere]">
              {selection.files.length === 1 ? selection.files[0]!.path : t.staticSite.deployment.files(selection.files.length)} ·{' '}
              {fmtBytes(selection.bytes)}
            </span>
            <Button
              type="button"
              size="icon"
              variant="ghost"
              disabled={disabled}
              title={t.common.remove}
              aria-label={t.common.remove}
              onClick={() => void choose()}
            >
              <X />
            </Button>
          </div>
        ) : (
          <>
            <CloudUpload aria-hidden className="size-6 text-description" />
            <p className="text-sm font-medium text-title">{reading ? t.common.loading : w.drop}</p>
            <p className="font-desc text-xs text-description">{w.dropHint}</p>
          </>
        )}
        {!selection && (
          <div className="flex flex-wrap justify-center gap-2">
            <Button type="button" variant="outline" disabled={disabled || reading} onClick={() => file.current?.click()}>
              <FileUp />
              {w.choose}
            </Button>
            <Button type="button" variant="outline" disabled={disabled || reading} onClick={() => folder.current?.click()}>
              <FolderOpen />
              {w.folder}
            </Button>
          </div>
        )}
      </div>
      {progress && (
        <div role="status" className="grid gap-2 text-sm tabular-nums text-subtitle">
          {w[progress.stage]} {progress.percent}%
          <progress className="h-2 w-full accent-primary" aria-label={w[progress.stage]} value={progress.percent} max={100} />
        </div>
      )}
      {error && <Callout tone="danger">{error}</Callout>}
    </div>
  )
}

export const StaticUploadContext = React.createContext<(() => void) | null>(null)

export function StaticUploadArea({
  children,
  enabled,
  liveId,
}: {
  children: React.ReactNode
  enabled: boolean
  liveId?: string
}) {
  const { org, svc, env } = useServiceEnv()
  const t = useT()
  const w = t.staticSite.workbench
  const navigate = useNavigate()
  const qc = useQueryClient()
  const [open, setOpen] = React.useState(false)
  const [over, setOver] = React.useState(false)
  const [message, setMessage] = React.useState('')
  const [base, setBase] = React.useState<string>()
  const files = useStaticFiles()
  const { choose } = files
  const publish = useMutation({
    mutationFn: () => files.publish(org, svc.id, env.id, message, base),
    onError: (err) => {
      if (err instanceof ApiError && err.code === 'version_conflict') {
        void qc.invalidateQueries({ queryKey: qk.deployments(org, svc.id, env.id) })
        void qc.invalidateQueries({ queryKey: qk.services(org, svc.project_id) })
      }
    },
    onSuccess: (d) => {
      setOpen(false)
      void choose()
      setMessage('')
      toast(d.unchanged ? w.unchanged : d.awaiting_approval ? t.status.awaiting_approval : t.deployments.deployOk)
      void qc.invalidateQueries({ queryKey: qk.deployments(org, svc.id, env.id) })
      void qc.invalidateQueries({ queryKey: qk.services(org, svc.project_id) })
      void qc.invalidateQueries({ queryKey: qk.artifacts(org) })
      void qc.invalidateQueries({ queryKey: qk.quota(org) })
      void qc.invalidateQueries({ queryKey: qk.pendingApprovals(org) })
      void navigate({
        to: '/o/$org/services/$service',
        params: { org, service: svc.id },
        search: env.kind === 'production' ? {} : { env: env.id },
      })
    },
  })
  const show = React.useCallback(() => {
    setBase(liveId)
    setOpen(true)
  }, [liveId])
  React.useEffect(() => {
    if (!enabled) return
    const drag = (e: DragEvent) => {
      if (!e.dataTransfer?.types.includes('Files')) return
      e.preventDefault()
      if (!open && !document.querySelector('[role="dialog"]')) setOver(true)
    }
    const leave = (e: DragEvent) => {
      if (!e.relatedTarget) setOver(false)
    }
    const drop = (e: DragEvent) => {
      setOver(false)
      if (!e.dataTransfer?.types.includes('Files')) return
      e.preventDefault()
      if (open || document.querySelector('[role="dialog"]')) return
      show()
      void choose(droppedFiles(e.dataTransfer))
    }
    window.addEventListener('dragover', drag)
    window.addEventListener('dragleave', leave)
    window.addEventListener('drop', drop)
    return () => {
      window.removeEventListener('dragover', drag)
      window.removeEventListener('dragleave', leave)
      window.removeEventListener('drop', drop)
    }
  }, [enabled, open, show, choose])
  function close() {
    if (publish.isPending) return
    void choose()
    setOpen(false)
    setMessage('')
    publish.reset()
  }
  return (
    <StaticUploadContext.Provider value={enabled ? show : null}>
      {children}
      {enabled && over && (
        <div role="status" className="pointer-events-none fixed inset-0 z-50 grid place-items-center bg-overlay p-4">
          <div className="flex flex-col items-center gap-3 rounded-2xl bg-surface p-8 shadow-modal">
            <CloudUpload className="size-6 text-description" aria-hidden />
            <p className="text-lg font-medium text-title">{w.review}</p>
            <p className="font-mono text-sm text-subtitle">{env.name}</p>
          </div>
        </div>
      )}
      <Dialog open={enabled && open} onOpenChange={(v) => !v && close()}>
        <DialogContent
          title={w.upload}
          description={env.name}
          dismissible={!publish.isPending}
          footer={
            <>
              <Button disabled={publish.isPending} onClick={close}>
                {t.common.cancel}
              </Button>
              <Button variant="primary" disabled={!files.selection} loading={publish.isPending} onClick={() => publish.mutate()}>
                {w.publish}
              </Button>
            </>
          }
        >
          <div className="grid min-w-0 gap-4">
            <StaticDropzone files={files} disabled={publish.isPending} />
            <Field label={w.message} htmlFor="static-message">
              <Input
                id="static-message"
                value={message}
                maxLength={256}
                disabled={publish.isPending}
                onChange={(e) => setMessage(e.target.value)}
              />
            </Field>
            {publish.error && (
              <Callout tone="danger">
                {publish.error instanceof StaticPackError ? w[publish.error.code] : errorText(t, publish.error)}
              </Callout>
            )}
          </div>
        </DialogContent>
      </Dialog>
    </StaticUploadContext.Provider>
  )
}

export function StaticPublishStrip({ empty }: { empty: boolean }) {
  const w = useT().staticSite.workbench
  const open = React.useContext(StaticUploadContext)
  if (!open) return null
  return (
    <div
      className={cn(
        'flex flex-wrap items-center justify-between gap-3 rounded-lg border border-dashed border-border p-4',
        empty && 'flex-col justify-center py-8 text-center',
      )}
    >
      <CloudUpload className={cn('size-4 text-description', empty && 'size-6')} aria-hidden />
      <div className="min-w-0 flex-1">
        <p className="text-sm font-medium text-title">{w.drop}</p>
        {empty && <p className="mt-2 font-desc text-xs text-description">{w.dropHint}</p>}
      </div>
      <Button variant="outline" className="max-sm:w-full" onClick={open}>
        {w.choose}
      </Button>
    </div>
  )
}

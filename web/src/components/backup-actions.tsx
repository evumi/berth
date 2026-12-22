import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Check, Download, HardDrive, Loader2, RotateCcw, ShieldAlert } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type {
  Backup,
  BackupConsistencyMode,
  BackupDownloadResponse,
  BackupNodeOption,
  BackupRestore,
  DatabaseKind,
  Service,
  ServiceBackupSettings,
  VolumeBackupManifest,
} from '@/lib/types'
import { useT } from '@/i18n'
import { cn } from '@/lib/utils'
import { toastError } from '@/components/toast-error'
import { CopyButton, Mono } from '@/components/common'
import { SEC_BODY, SEC_FOOT, SEC_HEAD } from '@/components/project-settings'
import { Badge, StatusPill } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardFooter, CardHeader } from '@/components/ui/card'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Field, Input, NativeSelect, Radio, Textarea } from '@/components/ui/input'
import { Callout, toast } from '@/components/ui/feedback'

export function parseVolumeManifest(backup: Backup): VolumeBackupManifest | null {
  if (!backup.manifest_json) return null
  try {
    const parsed = JSON.parse(backup.manifest_json) as VolumeBackupManifest
    if (parsed && Array.isArray(parsed.volumes)) return parsed
  } catch {
    // ignore malformed manifest
  }
  return null
}

function parseGlobLines(raw: string): string[] {
  return raw
    .split(/[\n,]/)
    .map((s) => s.trim())
    .filter(Boolean)
}

function sameList(a: string[], b: string[]): boolean {
  return a.length === b.length && a.every((v, i) => v === b[i])
}

/**
 * Per-service volume snapshot settings: online (default, with SQLite warning) vs quiesce
 * consistency toggle, exclude globs editor, and active Blue-Green volume generation display.
 */
export function VolumeBackupSettingsCard({
  org,
  service,
  environment,
  settings,
  canWrite,
  embedded = false,
}: {
  org: string
  service: string
  environment: string
  settings: ServiceBackupSettings
  canWrite: boolean
  embedded?: boolean
}) {
  const t = useT()
  const vs = t.backups.volumeSettings
  const qc = useQueryClient()
  const [mode, setMode] = React.useState<BackupConsistencyMode>(settings.consistency_mode || 'online')
  const [globsText, setGlobsText] = React.useState((settings.exclude_globs ?? []).join('\n'))

  React.useEffect(() => {
    setMode(settings.consistency_mode || 'online')
    setGlobsText((settings.exclude_globs ?? []).join('\n'))
  }, [settings.consistency_mode, settings.exclude_globs])

  const parsedGlobs = React.useMemo(() => parseGlobLines(globsText), [globsText])
  const dirty = mode !== (settings.consistency_mode || 'online') || !sameList(parsedGlobs, settings.exclude_globs ?? [])

  const save = useMutation({
    mutationFn: () => api.putServiceBackupSettings(org, service, { consistency_mode: mode, exclude_globs: parsedGlobs }, environment),
    onSuccess: (next) => {
      qc.setQueryData(qk.backupSettings(org, service, environment), next)
      toast(vs.saved)
    },
    onError: (e) => toastError(t, e),
  })

  return (
    <Card>
      <CardHeader
        className={SEC_HEAD}
        icon={embedded ? undefined : <HardDrive />}
        title={
          embedded ? undefined : (
            <span className="inline-flex flex-wrap items-center gap-2">
              {vs.title}
              <Badge tone="neutral">{vs.generation(settings.volume_generation)}</Badge>
            </span>
          )
        }
        description={vs.subtitle}
        actions={embedded ? <Badge tone="neutral">{vs.generation(settings.volume_generation)}</Badge> : undefined}
      />
      <CardBody className={cn(SEC_BODY, 'flex flex-col gap-5')}>
        <div className="flex flex-col gap-2">
          <span className="text-base font-medium text-title">{vs.mode}</span>
          <div className="grid gap-3 sm:grid-cols-2">
            <label
              className={cn(
                'flex cursor-pointer items-start gap-2.5 rounded-lg border border-border-light bg-surface-medium p-3.5 transition-[border-color,background-color] duration-100 hover:border-border hover:bg-fill-weak',
                mode === 'online' && 'border-primary bg-fill-weak hover:border-primary',
              )}
            >
              <Radio
                name="vol-consistency-mode"
                className="mt-0.5"
                checked={mode === 'online'}
                disabled={!canWrite || save.isPending}
                onChange={() => setMode('online')}
              />
              <span className="min-w-0">
                <span className="block text-base font-medium text-title">{vs.online}</span>
                <span className="mt-0.5 block font-desc text-xs text-description">{vs.onlineHint}</span>
              </span>
            </label>
            <label
              className={cn(
                'flex cursor-pointer items-start gap-2.5 rounded-lg border border-border-light bg-surface-medium p-3.5 transition-[border-color,background-color] duration-100 hover:border-border hover:bg-fill-weak',
                mode === 'quiesce' && 'border-primary bg-fill-weak hover:border-primary',
              )}
            >
              <Radio
                name="vol-consistency-mode"
                className="mt-0.5"
                checked={mode === 'quiesce'}
                disabled={!canWrite || save.isPending}
                onChange={() => setMode('quiesce')}
              />
              <span className="min-w-0">
                <span className="block text-base font-medium text-title">{vs.quiesce}</span>
                <span className="mt-0.5 block font-desc text-xs text-description">{vs.quiesceHint}</span>
              </span>
            </label>
          </div>
        </div>

        {mode === 'online' && (
          <Callout tone="warn" title={vs.sqliteWarnTitle}>
            {vs.sqliteWarnBody}
          </Callout>
        )}

        <Field label={vs.excludeGlobs} htmlFor="vol-exclude-globs" hint={vs.excludeHint}>
          <Textarea
            id="vol-exclude-globs"
            rows={3}
            disabled={!canWrite || save.isPending}
            value={globsText}
            onChange={(e) => setGlobsText(e.target.value)}
            placeholder={'cache/**\n*.tmp'}
            className="font-mono text-xs"
          />
        </Field>
      </CardBody>
      {canWrite && (
        <CardFooter className={cn(SEC_FOOT, 'justify-end gap-2')}>
          {dirty && (
            <Button
              type="button"
              size="sm"
              variant="ghost"
              disabled={save.isPending}
              onClick={() => {
                setMode(settings.consistency_mode || 'online')
                setGlobsText((settings.exclude_globs ?? []).join('\n'))
              }}
            >
              {t.backups.sched.reset}
            </Button>
          )}
          <Button type="button" size="sm" variant="primary" disabled={!dirty} loading={save.isPending} onClick={() => save.mutate()}>
            {vs.save}
          </Button>
        </CardFooter>
      )}
    </Card>
  )
}

/**
 * Downloads a backup either via short-lived presigned S3 URL ("raw") or single-use panel
 * decryption stream ("decrypted"). Never caches URLs/tokens in storage or query cache.
 */
export function BackupDownloadDialog({
  open,
  onOpenChange,
  org,
  service,
  backup,
}: {
  open: boolean
  onOpenChange: (v: boolean) => void
  org: string
  service: string
  backup: Backup | null
}) {
  const t = useT()
  const dl = t.backups.download
  const manifest = React.useMemo(() => (backup ? parseVolumeManifest(backup) : null), [backup])
  const volumes = manifest?.volumes ?? []
  const isEncrypted = !!backup?.encryption

  const [format, setFormat] = React.useState<'raw' | 'decrypted'>(isEncrypted ? 'decrypted' : 'raw')
  const [volume, setVolume] = React.useState('')
  const [lastRaw, setLastRaw] = React.useState<BackupDownloadResponse | null>(null)

  React.useEffect(() => {
    if (open && backup) {
      setFormat(backup.encryption ? 'decrypted' : 'raw')
      setVolume(volumes[0]?.name ?? '')
      setLastRaw(null)
    }
  }, [open, backup, volumes.length])

  const prepare = useMutation({
    mutationFn: () => {
      if (!backup) throw new Error('no backup selected')
      return api.prepareBackupDownload(org, service, backup.id, {
        format,
        ...(volumes.length > 0 && volume ? { volume } : {}),
      })
    },
    gcTime: 0,
    onSuccess: (resp) => {
      toast(dl.started)
      // Trigger browser file download without persisting the URL or token.
      const a = document.createElement('a')
      a.href = resp.url
      a.download = resp.filename
      a.rel = 'noopener noreferrer'
      document.body.appendChild(a)
      a.click()
      document.body.removeChild(a)
      if (resp.format === 'raw' && resp.encrypted) {
        setLastRaw(resp)
      } else {
        onOpenChange(false)
      }
    },
    onError: (e) => toastError(t, e),
  })

  if (!backup) return null

  const shellQuote = (s: string) => `'${s.replace(/'/g, `'\\''`)}'`
  const offlineCmd = lastRaw
    ? `berth backup decrypt --passphrase-file passphrase.txt --org ${shellQuote(lastRaw.org_id)} --service ${shellQuote(lastRaw.service_id)} --key ${shellQuote(lastRaw.object_key)} --in ${shellQuote(lastRaw.filename)} --out ${shellQuote(lastRaw.filename.replace(/\.enc$/, ''))}`
    : ''

  return (
    <Dialog open={open} onOpenChange={(v) => { if (!prepare.isPending) onOpenChange(v) }}>
      <DialogContent
        title={dl.title}
        description={dl.body}
        className="sm:max-w-lg"
        dismissible={!prepare.isPending}
        footer={
          <>
            <Button disabled={prepare.isPending} onClick={() => onOpenChange(false)}>
              {t.common.close}
            </Button>
            <Button variant="primary" loading={prepare.isPending} onClick={() => prepare.mutate()}>
              {!prepare.isPending && <Download className="size-4" />}
              {dl.start}
            </Button>
          </>
        }
      >
        <div className="flex flex-col gap-4">
          {volumes.length > 1 && (
            <Field label={dl.volume} htmlFor="dl-volume">
              <NativeSelect id="dl-volume" value={volume} onChange={(e) => setVolume(e.target.value)}>
                {volumes.map((v) => (
                  <option key={v.name} value={v.name}>{v.name}</option>
                ))}
              </NativeSelect>
            </Field>
          )}

          <div className="flex flex-col gap-2">
            <span className="text-sm font-medium text-title">{dl.format}</span>
            {isEncrypted && (
              <label
                className={cn(
                  'flex cursor-pointer items-start gap-2.5 rounded-lg border border-border-light bg-surface-medium p-3 transition-[border-color,background-color] duration-100 hover:border-border hover:bg-fill-weak',
                  format === 'decrypted' && 'border-primary bg-fill-weak hover:border-primary',
                )}
              >
                <Radio name="dl-format" className="mt-0.5" checked={format === 'decrypted'} onChange={() => setFormat('decrypted')} />
                <span className="min-w-0">
                  <span className="block text-sm font-medium text-title">{dl.decrypted}</span>
                  <span className="block font-desc text-xs text-description">{dl.decryptedHint}</span>
                </span>
              </label>
            )}
            <label
              className={cn(
                'flex cursor-pointer items-start gap-2.5 rounded-lg border border-border-light bg-surface-medium p-3 transition-[border-color,background-color] duration-100 hover:border-border hover:bg-fill-weak',
                format === 'raw' && 'border-primary bg-fill-weak hover:border-primary',
              )}
            >
              <Radio name="dl-format" className="mt-0.5" checked={format === 'raw'} onChange={() => setFormat('raw')} />
              <span className="min-w-0">
                <span className="block text-sm font-medium text-title">{dl.raw}</span>
                <span className="block font-desc text-xs text-description">{dl.rawHint}</span>
              </span>
            </label>
          </div>

          {offlineCmd && (
            <div className="rounded-lg bg-fill-weak p-3.5">
              <div className="mb-1 flex items-center justify-between gap-2">
                <span className="text-xs font-medium text-title">{dl.offlineCommand}</span>
                <CopyButton value={offlineCmd} />
              </div>
              <Mono className="block break-all text-xs text-subtitle">{offlineCmd}</Mono>
            </div>
          )}
        </div>
      </DialogContent>
    </Dialog>
  )
}

function RestoreStatusBanner({
  org,
  service,
  backupId,
  initial,
  labels,
  openLabel,
  onFinished,
}: {
  org: string
  service: string
  backupId: string
  initial: BackupRestore
  labels: Record<string, string>
  openLabel: string
  onFinished: () => void
}) {
  const statusQuery = useQuery(q.backupRestore(org, service, backupId, initial.id))
  const cur = statusQuery.data ?? initial
  const done = cur.status === 'succeeded' || cur.status === 'failed'

  React.useEffect(() => {
    if (done) onFinished()
  }, [done, onFinished])

  return (
    <Callout tone={cur.status === 'failed' ? 'danger' : cur.status === 'succeeded' ? 'ok' : 'info'}>
      <div className="flex flex-col gap-2">
        <div className="flex items-center gap-2">
          {!done ? <Loader2 className="size-4 animate-spin shrink-0" /> : cur.status === 'succeeded' ? <Check className="size-4 shrink-0" /> : <ShieldAlert className="size-4 shrink-0" />}
          <span className="text-sm font-medium">{labels[cur.status] ?? cur.status}</span>
          <StatusPill tone={cur.status === 'succeeded' ? 'live' : cur.status === 'failed' ? 'failed' : 'building'}>
            {cur.status}
          </StatusPill>
        </div>
        {cur.error && <p className="text-xs text-danger-fg [overflow-wrap:anywhere]">{cur.error}</p>}
        {cur.status === 'succeeded' && cur.target_service_id && cur.target_service_id !== service && (
          <div>
            <Button size="sm" variant="primary" asChild>
              <Link to="/o/$org/services/$service" params={{ org, service: cur.target_service_id }}>
                {openLabel}
              </Link>
            </Button>
          </div>
        )}
      </div>
    </Callout>
  )
}

/**
 * One-click restore of a logical database backup into a brand-new database service (never in-place).
 */
export function DatabaseRestoreDialog({
  open,
  onOpenChange,
  org,
  svc,
  backup,
  nodes,
  onStarted,
}: {
  open: boolean
  onOpenChange: (v: boolean) => void
  org: string
  svc: Service
  backup: Backup | null
  nodes: BackupNodeOption[]
  onStarted?: (r: BackupRestore) => void
}) {
  const t = useT()
  const dr = t.backups.dbRestore
  const qc = useQueryClient()
  const catalog = useQuery(q.databaseCatalog())
  const kind = (svc.source.database_kind ?? 'postgres') as DatabaseKind
  const versions = catalog.data?.engines.find((k) => k.kind === kind)?.versions ?? []

  const defaultName = React.useMemo(() => {
    const stamp = new Date().toISOString().slice(0, 16).replace(/[-T:]/g, '')
    return `${svc.slug}-restore-${stamp.slice(4)}`
  }, [svc.slug, open])

  const [name, setName] = React.useState(defaultName)
  const [version, setVersion] = React.useState('')
  const [targetNode, setTargetNode] = React.useState('')
  const [started, setStarted] = React.useState<BackupRestore | null>(null)

  React.useEffect(() => {
    if (open) {
      setName(defaultName)
      setVersion('')
      setTargetNode('')
      setStarted(null)
    }
  }, [open, defaultName])

  const submit = useMutation({
    mutationFn: () => {
      if (!backup) throw new Error('no backup selected')
      return api.restoreBackup(org, svc.id, backup.id, {
        name: name.trim(),
        ...(version ? { version } : {}),
        ...(targetNode ? { target_node_id: targetNode } : {}),
      })
    },
    onSuccess: (r) => {
      setStarted(r)
      onStarted?.(r)
      void qc.invalidateQueries({ queryKey: qk.backupRestores(org, svc.id, r.backup_id) })
      toast(dr.started)
    },
    onError: (e) => toastError(t, e),
  })

  const refresh = React.useCallback(() => {
    void qc.invalidateQueries({ queryKey: ['org', org] })
  }, [qc, org])

  if (!backup) return null

  return (
    <Dialog open={open} onOpenChange={(v) => { if (!submit.isPending) onOpenChange(v) }}>
      <DialogContent
        title={dr.title}
        description={dr.body}
        className="sm:max-w-lg"
        dismissible={!submit.isPending}
        footer={
          <>
            <Button disabled={submit.isPending} onClick={() => onOpenChange(false)}>
              {started ? t.common.close : t.common.cancel}
            </Button>
            {!started && (
              <Button variant="primary" disabled={!name.trim()} loading={submit.isPending} onClick={() => submit.mutate()}>
                {!submit.isPending && <RotateCcw className="size-4" />}
                {dr.submit}
              </Button>
            )}
          </>
        }
      >
        <div className="flex flex-col gap-4">
          {started ? (
            <RestoreStatusBanner
              org={org}
              service={svc.id}
              backupId={backup.id}
              initial={started}
              labels={dr.status}
              openLabel={dr.openNew}
              onFinished={refresh}
            />
          ) : (
            <>
              <Field label={dr.name} htmlFor="db-rst-name">
                <Input id="db-rst-name" value={name} onChange={(e) => setName(e.target.value)} maxLength={64} className="font-mono" />
              </Field>
              {versions.length > 0 && (
                <Field label={dr.version} htmlFor="db-rst-ver" optional={t.common.optional}>
                  <NativeSelect id="db-rst-ver" value={version} onChange={(e) => setVersion(e.target.value)}>
                    <option value="">{dr.versionSame}</option>
                    {versions.map((v) => (
                      <option key={v.id} value={v.id}>{v.label}</option>
                    ))}
                  </NativeSelect>
                </Field>
              )}
              {nodes.length > 1 && (
                <Field label={dr.targetNode} htmlFor="db-rst-node" optional={t.common.optional}>
                  <NativeSelect id="db-rst-node" value={targetNode} onChange={(e) => setTargetNode(e.target.value)}>
                    <option value="">{dr.targetNodeAuto}</option>
                    {nodes.map((n) => (
                      <option key={n.id} value={n.id}>{n.name}{n.region ? ` (${n.region})` : ''}</option>
                    ))}
                  </NativeSelect>
                </Field>
              )}
            </>
          )}
        </div>
      </DialogContent>
    </Dialog>
  )
}

/**
 * Restores an application volume backup either via Blue-Green volume generation swap (in_place)
 * or into a brand-new cloned service (clone), with optional cross-node DR target selection.
 */
export function VolumeRestoreDialog({
  open,
  onOpenChange,
  org,
  svc,
  backup,
  nodes,
  onStarted,
}: {
  open: boolean
  onOpenChange: (v: boolean) => void
  org: string
  svc: Service
  backup: Backup | null
  nodes: BackupNodeOption[]
  onStarted?: (r: BackupRestore) => void
}) {
  const t = useT()
  const vr = t.backups.volumeRestore
  const qc = useQueryClient()

  const defaultCloneName = React.useMemo(() => {
    const stamp = new Date().toISOString().slice(0, 16).replace(/[-T:]/g, '')
    return `${svc.slug}-restore-${stamp.slice(4)}`
  }, [svc.slug, open])

  const [mode, setMode] = React.useState<'in_place' | 'clone'>('in_place')
  const [targetNode, setTargetNode] = React.useState('')
  const [newName, setNewName] = React.useState(defaultCloneName)
  const [confirm, setConfirm] = React.useState('')
  const [started, setStarted] = React.useState<BackupRestore | null>(null)

  React.useEffect(() => {
    if (open) {
      setMode('in_place')
      setTargetNode('')
      setNewName(defaultCloneName)
      setConfirm('')
      setStarted(null)
    }
  }, [open, defaultCloneName])

  const valid = confirm.trim() === svc.slug && (mode === 'in_place' || !!newName.trim())

  const submit = useMutation({
    mutationFn: () => {
      if (!backup) throw new Error('no backup selected')
      return api.restoreBackup(org, svc.id, backup.id, {
        confirm: confirm.trim(),
        mode,
        ...(targetNode ? { target_node_id: targetNode } : {}),
        ...(mode === 'clone' ? { new_service_name: newName.trim() } : {}),
      })
    },
    onSuccess: (r) => {
      setStarted(r)
      onStarted?.(r)
      void qc.invalidateQueries({ queryKey: qk.backupRestores(org, svc.id, r.backup_id) })
      toast(vr.started)
    },
    onError: (e) => toastError(t, e),
  })

  const refresh = React.useCallback(() => {
    void qc.invalidateQueries({ queryKey: ['org', org] })
  }, [qc, org])

  if (!backup) return null

  return (
    <Dialog open={open} onOpenChange={(v) => { if (!submit.isPending) onOpenChange(v) }}>
      <DialogContent
        title={vr.title}
        description={vr.body}
        className="sm:max-w-lg"
        dismissible={!submit.isPending}
        footer={
          <>
            <Button disabled={submit.isPending} onClick={() => onOpenChange(false)}>
              {started ? t.common.close : t.common.cancel}
            </Button>
            {!started && (
              <Button variant={mode === 'in_place' ? 'danger' : 'primary'} disabled={!valid} loading={submit.isPending} onClick={() => submit.mutate()}>
                {!submit.isPending && <RotateCcw className="size-4" />}
                {mode === 'in_place' ? vr.submitInPlace : vr.submitClone}
              </Button>
            )}
          </>
        }
      >
        <div className="flex flex-col gap-4">
          {started ? (
            <RestoreStatusBanner
              org={org}
              service={svc.id}
              backupId={backup.id}
              initial={started}
              labels={vr.status}
              openLabel={vr.openNew}
              onFinished={refresh}
            />
          ) : (
            <>
              <div className="flex flex-col gap-2">
                <span className="text-sm font-medium text-title">{vr.mode}</span>
                <label
                  className={cn(
                    'flex cursor-pointer items-start gap-2.5 rounded-lg border border-border-light bg-surface-medium p-3 transition-[border-color,background-color] duration-100 hover:border-border hover:bg-fill-weak',
                    mode === 'in_place' && 'border-primary bg-fill-weak hover:border-primary',
                  )}
                >
                  <Radio name="vol-rst-mode" className="mt-0.5" checked={mode === 'in_place'} onChange={() => setMode('in_place')} />
                  <span className="min-w-0">
                    <span className="block text-sm font-medium text-title">{vr.inPlace}</span>
                    <span className="block font-desc text-xs text-description">{vr.inPlaceHint}</span>
                  </span>
                </label>
                <label
                  className={cn(
                    'flex cursor-pointer items-start gap-2.5 rounded-lg border border-border-light bg-surface-medium p-3 transition-[border-color,background-color] duration-100 hover:border-border hover:bg-fill-weak',
                    mode === 'clone' && 'border-primary bg-fill-weak hover:border-primary',
                  )}
                >
                  <Radio name="vol-rst-mode" className="mt-0.5" checked={mode === 'clone'} onChange={() => setMode('clone')} />
                  <span className="min-w-0">
                    <span className="block text-sm font-medium text-title">{vr.clone}</span>
                    <span className="block font-desc text-xs text-description">{vr.cloneHint}</span>
                  </span>
                </label>
              </div>

              {mode === 'clone' && (
                <Field label={vr.newName} htmlFor="vol-rst-new-name">
                  <Input id="vol-rst-new-name" value={newName} onChange={(e) => setNewName(e.target.value)} maxLength={64} className="font-mono" />
                </Field>
              )}

              {nodes.length > 0 && (
                <Field label={vr.targetNode} htmlFor="vol-rst-node" optional={t.common.optional}>
                  <NativeSelect id="vol-rst-node" value={targetNode} onChange={(e) => setTargetNode(e.target.value)}>
                    <option value="">{vr.targetNodeCurrent}</option>
                    {nodes.map((n) => (
                      <option key={n.id} value={n.id}>{n.name}{n.region ? ` (${n.region})` : ''}</option>
                    ))}
                  </NativeSelect>
                </Field>
              )}

              <Field label={vr.confirmLabel(svc.slug)} htmlFor="vol-rst-confirm">
                <Input
                  id="vol-rst-confirm"
                  value={confirm}
                  onChange={(e) => setConfirm(e.target.value)}
                  placeholder={svc.slug}
                  className="font-mono"
                />
              </Field>
            </>
          )}
        </div>
      </DialogContent>
    </Dialog>
  )
}

import * as React from 'react'
import { Link, createFileRoute } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ArchiveRestore, CalendarClock, ChevronDown, DatabaseBackup, Download, HardDriveUpload, Lock, LockOpen, RotateCcw } from 'lucide-react'
import { BackupSchedulePicker, ScheduleActions } from '@/components/backup-schedule'
import {
  BackupDownloadDialog,
  DatabaseRestoreDialog,
  VolumeBackupSettingsCard,
  VolumeRestoreDialog,
  parseVolumeManifest,
} from '@/components/backup-actions'
import { clean, defaultSchedule, describeSchedule, sameSchedule } from '@/lib/backup-schedule'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { Backup, BackupSchedule, BackupScheduleView, BackupStatus, DatabaseKind, DatabaseView, ServiceBackupSettings } from '@/lib/types'
import { cn, fmtBytes } from '@/lib/utils'
import { fmtDateTime, relTime, useLang, useT } from '@/i18n'
import { can, toastError, useOrgRole } from '@/components/shell'
import { useServiceEnv } from '@/components/service-ctx'
import { CopyButton, ErrorState, Mono } from '@/components/common'
import { RestoreSteps } from '@/components/backups'
import { DatabaseStorageCard } from '@/components/database-storage'
import { DatabasePitrCard } from '@/components/database-pitr'
import { envLabel } from '@/components/preview'
import { Badge, StatusPill, type StatusTone } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardHeader } from '@/components/ui/card'
import { DataTable, TableSkeleton, columnHelper } from '@/components/ui/data-table'
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from '@/components/ui/menu'
import { Callout, EmptyState, toast } from '@/components/ui/feedback'

export const Route = createFileRoute('/o/$org/services/$service/backups')({
  component: BackupsTab,
})

const col = columnHelper<Backup>()
const tone: Record<BackupStatus, StatusTone> = {
  running: 'building',
  succeeded: 'live',
  failed: 'failed',
  expired: 'idle',
}

function toSchedule(v: BackupScheduleView | undefined, legacyHour: number | undefined): BackupSchedule {
  if (v) {
    const { next_runs: _n, default_timezone: _d, ...s } = v
    return { ...s, retention: s.retention ?? {} }
  }
  const h = legacyHour ?? -1
  return { ...defaultSchedule(h >= 0), hour: h >= 0 ? h : 3, timezone: 'UTC' }
}

/** The stored schedule from either backup-settings (works for both DB and volume services) or legacy database links. */
function storedSchedule(settings: ServiceBackupSettings | undefined, dbView: DatabaseView | undefined): BackupSchedule {
  if (settings?.schedule) return toSchedule(settings.schedule, settings.schedule_hour)
  return toSchedule(dbView?.backup_schedule, dbView?.backup_hour)
}

function BackupFile({ backup }: { backup: Backup }) {
  const t = useT()
  const manifest = React.useMemo(() => parseVolumeManifest(backup), [backup])
  return (
    <div className="min-w-0 max-w-[28rem]">
      {backup.object_key && (
        <div className="flex min-w-0 items-start gap-1">
          <Mono className="min-w-0 break-all text-xs text-subtitle sm:truncate">{backup.object_key}</Mono>
          <CopyButton value={backup.object_key} className="shrink-0" />
        </div>
      )}
      {manifest && (
        <div className="mt-1 flex flex-wrap items-center gap-1.5 text-xs text-description">
          <span>{t.backups.volumeCount(manifest.volumes.length)}</span>
          <span>·</span>
          <span className="font-mono">{manifest.consistency_mode}</span>
          <span>·</span>
          <span>{manifest.volumes.map((v) => v.name).join(', ')}</span>
        </div>
      )}
      {backup.error && <p className="mt-0.5 text-xs text-danger-fg [overflow-wrap:anywhere]">{backup.error}</p>}
    </div>
  )
}

function BackupsTab() {
  const t = useT()
  const lang = useLang()
  const { org, svc, env } = useServiceEnv()
  const qc = useQueryClient()
  const role = useOrgRole(org)
  const canWrite = can(role, 'member')
  const isOwner = can(role, 'owner')
  const isDb = svc.source.type === 'database'
  const hasVolumes = (svc.volumes?.length ?? 0) > 0 && !svc.owner_service_id
  const isBackupable = isDb || hasVolumes

  const target = useQuery(q.backupTarget(org))
  const backups = useQuery({ ...q.backups(org, svc.id), enabled: isBackupable })
  const settings = useQuery({ ...q.backupSettings(org, svc.id, env.id), enabled: isBackupable })
  const links = useQuery({ ...q.links(org, svc.id), enabled: isDb })

  const [restoreOpen, setRestoreOpen] = React.useState(false)
  const [downloadTarget, setDownloadTarget] = React.useState<Backup | null>(null)
  const [restoreTarget, setRestoreTarget] = React.useState<Backup | null>(null)

  const run = useMutation({
    mutationFn: () => api.runBackup(org, svc.id, env.id),
    onSuccess: (b) => {
      qc.setQueryData(qk.backups(org, svc.id), (old: { items: Backup[]; next: string } | undefined) =>
        old ? { ...old, items: [b, ...old.items] } : old,
      )
      void qc.invalidateQueries({ queryKey: qk.backups(org, svc.id) })
      toast(t.backups.started)
    },
    onError: (e) => toastError(t, e),
  })

  const stored = React.useMemo(() => storedSchedule(settings.data, links.data), [settings.data, links.data])
  const [draft, setDraft] = React.useState<BackupSchedule>(stored)
  React.useEffect(() => setDraft(stored), [stored])

  const schedule = useMutation({
    mutationFn: (s: BackupSchedule) => api.putBackupSchedule(org, svc.id, clean(s)),
    onSuccess: (r) => {
      qc.setQueryData(qk.links(org, svc.id), (old: typeof links.data) => (old ? { ...old, backup_hour: r.hour, backup_schedule: r.schedule } : old))
      qc.setQueryData(qk.backupSettings(org, svc.id, env.id), (old: typeof settings.data) => (old ? { ...old, schedule_hour: r.hour, schedule: r.schedule } : old))
      toast(r.schedule.enabled ? t.backups.sched.saved(describeSchedule(t, lang, r.schedule, r.schedule.timezone)) : t.backups.scheduleOff)
    },
    onError: (e) => toastError(t, e),
  })

  const columns = React.useMemo(
    () => [
      col.accessor('status', {
        header: t.backups.columns.status,
        cell: (c) => {
          const b = c.row.original
          return (
            <div className="flex flex-col items-start gap-1">
              <StatusPill tone={tone[c.getValue()]}>{t.backups.status[c.getValue()]}</StatusPill>
              {b.encryption ? (
                <Badge tone="ok" className="gap-1">
                  <Lock className="size-3" />
                  {t.backups.encryptedBadge(b.key_version)}
                </Badge>
              ) : (
                <Badge tone="neutral" className="gap-1">
                  <LockOpen className="size-3" />
                  {t.backups.unencryptedBadge}
                </Badge>
              )}
            </div>
          )
        },
      }),
      col.accessor('at', {
        header: t.backups.columns.time,
        cell: (c) => (
          <div className="whitespace-nowrap">
            <div className="text-base text-title">{relTime(lang, c.getValue())}</div>
            <div className="text-xs text-description">
              {fmtDateTime(lang, c.getValue())} · {t.backups.trigger[c.row.original.trigger] ?? c.row.original.trigger}
            </div>
            <div className="mt-2 whitespace-normal sm:hidden">
              <span className="text-xs tabular-nums text-description">{t.backups.columns.size}: {c.row.original.size_bytes ? fmtBytes(c.row.original.size_bytes) : '—'}</span>
              <BackupFile backup={c.row.original} />
            </div>
          </div>
        ),
      }),
      col.accessor('size_bytes', {
        header: t.backups.columns.size,
        cell: (c) => <span className="whitespace-nowrap tabular-nums text-subtitle">{c.getValue() ? fmtBytes(c.getValue()) : '—'}</span>,
      }),
      col.accessor('object_key', {
        header: t.backups.columns.object,
        cell: (c) => <BackupFile backup={c.row.original} />,
      }),
      col.display({
        id: 'actions',
        header: t.backups.columns.actions,
        cell: (c) => {
          const b = c.row.original
          if (!isOwner || b.status !== 'succeeded') return null
          return (
            <div className="flex flex-wrap items-center justify-end gap-1.5">
              <Button size="sm" variant="secondary" onClick={() => setRestoreTarget(b)}>
                <RotateCcw className="size-3.5" />
                {t.backups.actions.restore}
              </Button>
              <Button size="sm" variant="ghost" onClick={() => setDownloadTarget(b)}>
                <Download className="size-3.5" />
                {t.backups.actions.download}
              </Button>
            </div>
          )
        },
      }),
    ],
    [t, lang, isOwner],
  )

  if (!isBackupable) return <EmptyState icon={DatabaseBackup} title={t.backups.notBackupable} />
  if (backups.isError) return <ErrorState error={backups.error} onRetry={() => backups.refetch()} />
  if (settings.isError) return <ErrorState error={settings.error} onRetry={() => settings.refetch()} />

  const noTarget = target.isSuccess && !target.data
  const running = backups.data?.items.some((b) => b.status === 'running')
  const savedSched = settings.data?.schedule ?? links.data?.backup_schedule
  const availableNodes = settings.data?.available_nodes ?? []

  return (
    <div className="flex flex-col gap-6">
      {noTarget && (
        <Callout
          tone="warn"
          title={t.backups.noTargetTitle}
          action={
            <Button size="sm" asChild>
              <Link to="/o/$org/settings/backups" params={{ org }}>
                {t.backups.setTarget}
              </Link>
            </Button>
          }
        >
          {t.backups.noTargetBody}
        </Callout>
      )}

      {!isDb && settings.data && (
        <VolumeBackupSettingsCard
          org={org}
          service={svc.id}
          environment={env.id}
          settings={settings.data}
          canWrite={canWrite}
        />
      )}

      <Card>
        <CardHeader
          className="pt-5"
          icon={<DatabaseBackup />}
          title={t.backups.title}
          description={isDb ? t.backups.subtitle(envLabel(t, env)) : t.backups.volumeSubtitle(envLabel(t, env))}
          actions={
            canWrite && (
              <Button variant="primary" loading={run.isPending} disabled={noTarget || running} onClick={() => run.mutate()}>
                {!run.isPending && <HardDriveUpload />}
                {t.backups.runNow}
              </Button>
            )
          }
        />
        <section className="mx-5 mt-4 flex flex-col gap-4 rounded-lg border border-border-light p-4" aria-labelledby="backup-schedule-title">
          <div className="flex min-w-0 items-start gap-2.5">
            <CalendarClock className="mt-0.5 size-4 shrink-0 text-description" />
            <div className="min-w-0">
              <h3 id="backup-schedule-title" className="text-base font-medium text-title">{t.backups.sched.title}</h3>
              <p className="font-desc text-xs text-description">{t.backups.sched.hint}</p>
            </div>
          </div>
          <BackupSchedulePicker
            org={org}
            value={draft}
            onChange={setDraft}
            disabled={!canWrite || settings.isPending || schedule.isPending}
            saved={savedSched}
            targetRetentionDays={target.data?.retention_days}
          />
          <ScheduleActions dirty={canWrite && !sameSchedule(draft, stored)} saving={schedule.isPending} onSave={() => schedule.mutate(draft)} onReset={() => setDraft(stored)} />
        </section>
        {backups.isPending ? (
          <TableSkeleton rows={3} cols={5} />
        ) : backups.data.items.length === 0 ? (
          <p className="px-5 py-12 text-center font-desc text-base text-description">{t.backups.empty}</p>
        ) : (
          <DataTable
            className="max-sm:[&_table]:table-fixed"
            columns={columns}
            data={backups.data.items}
            getRowId={(b) => b.id}
            meta={{ status: { className: 'max-sm:w-28' }, size_bytes: { hideOnMobile: true }, object_key: { hideOnMobile: true } }}
          />
        )}
      </Card>

      {isDb && svc.source.database_kind === 'postgres' && (
        <DatabasePitrCard org={org} service={svc.id} serviceName={svc.name} environment={env.id} canWrite={canWrite} isOwner={isOwner} />
      )}

      {isDb && <DatabaseStorageCard org={org} service={svc.id} environment={env.id} canWrite={canWrite} />}

      {isDb && (
        <Collapsible open={restoreOpen} onOpenChange={setRestoreOpen} className="rounded-lg bg-surface-medium shadow-xs">
          <CollapsibleTrigger className="flex w-full items-center justify-between gap-3 rounded-lg px-5 py-4 text-left transition-colors hover:bg-fill-weak">
            <span className="flex items-center gap-2.5">
              <ArchiveRestore className="size-4 shrink-0 text-description" />
              <span>
                <span className="block text-md font-medium text-title">{t.backups.restoreTitle}</span>
                <span className="block font-desc text-sm text-description">{t.backups.restoreSubtitle}</span>
              </span>
            </span>
            <ChevronDown className={cn('size-4 text-description transition-transform duration-200', restoreOpen && 'rotate-180')} />
          </CollapsibleTrigger>
          <CollapsibleContent className="border-t border-border-light py-5">
            <RestoreSteps kind={(svc.source.database_kind ?? 'postgres') as DatabaseKind} />
          </CollapsibleContent>
        </Collapsible>
      )}

      <BackupDownloadDialog
        open={!!downloadTarget}
        onOpenChange={(v) => { if (!v) setDownloadTarget(null) }}
        org={org}
        service={svc.id}
        backup={downloadTarget}
      />

      {isDb ? (
        <DatabaseRestoreDialog
          open={!!restoreTarget}
          onOpenChange={(v) => { if (!v) setRestoreTarget(null) }}
          org={org}
          svc={svc}
          backup={restoreTarget}
          nodes={availableNodes}
        />
      ) : (
        <VolumeRestoreDialog
          open={!!restoreTarget}
          onOpenChange={(v) => { if (!v) setRestoreTarget(null) }}
          org={org}
          svc={svc}
          backup={restoreTarget}
          nodes={availableNodes}
        />
      )}
    </div>
  )
}

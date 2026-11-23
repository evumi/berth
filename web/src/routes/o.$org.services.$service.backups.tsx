import * as React from 'react'
import { Link, createFileRoute } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ArchiveRestore, CalendarClock, ChevronDown, DatabaseBackup, HardDriveUpload } from 'lucide-react'
import { BackupSchedulePicker, ScheduleActions } from '@/components/backup-schedule'
import { clean, defaultSchedule, describeSchedule, sameSchedule } from '@/lib/backup-schedule'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { Backup, BackupSchedule, BackupStatus, DatabaseKind, DatabaseView } from '@/lib/types'
import { cn, fmtBytes } from '@/lib/utils'
import { fmtDateTime, relTime, useLang, useT } from '@/i18n'
import { can, toastError, useOrgRole } from '@/components/shell'
import { useServiceEnv } from '@/components/service-ctx'
import { CopyButton, ErrorState, Mono } from '@/components/common'
import { RestoreSteps } from '@/components/backups'
import { DatabaseStorageCard } from '@/components/database-storage'
import { DatabasePitrCard } from '@/components/database-pitr'
import { envLabel } from '@/components/preview'
import { StatusPill, type StatusTone } from '@/components/ui/badge'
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

/** The stored schedule; views from before backup_schedule existed map the legacy hour. */
function storedSchedule(v: DatabaseView | undefined): BackupSchedule {
  if (v?.backup_schedule) {
    const { next_runs: _n, default_timezone: _d, ...s } = v.backup_schedule
    return { ...s, retention: s.retention ?? {} }
  }
  const h = v?.backup_hour ?? -1
  return { ...defaultSchedule(h >= 0), hour: h >= 0 ? h : 3, timezone: 'UTC' }
}

function BackupFile({ backup }: { backup: Backup }) {
  return (
    <div className="min-w-0 max-w-[28rem]">
      {backup.object_key && (
        <div className="flex min-w-0 items-start gap-1">
          <Mono className="min-w-0 break-all text-xs text-subtitle sm:truncate">{backup.object_key}</Mono>
          <CopyButton value={backup.object_key} className="shrink-0" />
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
  const isDb = svc.source.type === 'database'
  const target = useQuery(q.backupTarget(org))
  const backups = useQuery({ ...q.backups(org, svc.id), enabled: isDb })
  const links = useQuery({ ...q.links(org, svc.id), enabled: isDb })
  const [restoreOpen, setRestoreOpen] = React.useState(false)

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
  const stored = React.useMemo(() => storedSchedule(links.data), [links.data])
  const [draft, setDraft] = React.useState<BackupSchedule>(stored)
  React.useEffect(() => setDraft(stored), [stored])
  const schedule = useMutation({
    mutationFn: (s: BackupSchedule) => api.putBackupSchedule(org, svc.id, clean(s)),
    onSuccess: (r) => {
      qc.setQueryData(qk.links(org, svc.id), (old: typeof links.data) => (old ? { ...old, backup_hour: r.hour, backup_schedule: r.schedule } : old))
      toast(r.schedule.enabled ? t.backups.sched.saved(describeSchedule(t, lang, r.schedule, r.schedule.timezone)) : t.backups.scheduleOff)
    },
    onError: (e) => toastError(t, e),
  })

  const columns = React.useMemo(
    () => [
      col.accessor('status', {
        header: t.backups.columns.status,
        cell: (c) => (
          <StatusPill tone={tone[c.getValue()]}>{t.backups.status[c.getValue()]}</StatusPill>
        ),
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
    ],
    [t, lang],
  )

  if (!isDb) return <EmptyState icon={DatabaseBackup} title={t.db.notDatabase} />
  if (backups.isError) return <ErrorState error={backups.error} onRetry={() => backups.refetch()} />

  const noTarget = target.isSuccess && !target.data
  const running = backups.data?.items.some((b) => b.status === 'running')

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

      <Card>
        <CardHeader
          className="pt-5"
          icon={<DatabaseBackup />}
          title={t.backups.title}
          description={t.backups.subtitle(envLabel(t, env))}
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
            disabled={!canWrite || links.isPending || schedule.isPending}
            saved={links.data?.backup_schedule}
            targetRetentionDays={target.data?.retention_days}
          />
          <ScheduleActions dirty={canWrite && !sameSchedule(draft, stored)} saving={schedule.isPending} onSave={() => schedule.mutate(draft)} onReset={() => setDraft(stored)} />
        </section>
        {backups.isPending ? (
          <TableSkeleton rows={3} cols={4} />
        ) : backups.data.items.length === 0 ? (
          <p className="px-5 py-12 text-center font-desc text-base text-description">{t.backups.empty}</p>
        ) : (
          <DataTable className="max-sm:[&_table]:table-fixed" columns={columns} data={backups.data.items} getRowId={(b) => b.id} meta={{ status: { className: 'max-sm:w-28' }, size_bytes: { hideOnMobile: true }, object_key: { hideOnMobile: true } }} />
        )}
      </Card>

      {svc.source.database_kind === 'postgres' && (
        <DatabasePitrCard org={org} service={svc.id} serviceName={svc.name} environment={env.id} canWrite={canWrite} isOwner={can(role, 'owner')} />
      )}

      <DatabaseStorageCard org={org} service={svc.id} environment={env.id} canWrite={canWrite} />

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
    </div>
  )
}

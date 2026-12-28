import * as React from 'react'
import { Link, createFileRoute } from '@tanstack/react-router'
import { useMutation, useQueries, useQuery, useQueryClient } from '@tanstack/react-query'
import { ArchiveRestore, ArrowUpRight, ChevronDown, DatabaseBackup, Download, HardDriveUpload, Lock, LockOpen, RotateCcw } from 'lucide-react'
import { BackupSchedulePicker, ScheduleActions } from '@/components/backup-schedule'
import {
  BackupDownloadDialog,
  DatabaseRestoreDialog,
  VolumeBackupSettingsCard,
  VolumeRestoreDialog,
  parseVolumeManifest,
} from '@/components/backup-actions'
import { ServiceBackupPanel, ServiceBackupTabList } from '@/components/service-backup-tabs'
import { isServiceBackupTab, type ServiceBackupTab } from '@/lib/route-sections'
import { useBackupStorage } from '@/components/backup-storage'
import { clean, defaultSchedule, describeSchedule, sameSchedule } from '@/lib/backup-schedule'
import { api, ApiError } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { ownVolumes, type Backup, type BackupRestore, type BackupSchedule, type BackupScheduleView, type BackupStatus, type DatabaseKind, type PitrRestore } from '@/lib/types'
import { cn, fmtBytes } from '@/lib/utils'
import { fmtDateTime, relTime, useLang, useT } from '@/i18n'
import { toastError } from '@/components/toast-error'
import { can, canEditArchitecture, useEffectiveProjectRole, useOrgRole } from '@/components/shell'
import { useServiceEnv } from '@/components/service-ctx'
import { CopyButton, ErrorState, Mono } from '@/components/common'
import { RestoreSteps } from '@/components/backups'
import { DatabaseStorageCard } from '@/components/database-storage'
import { DatabasePitrCard } from '@/components/database-pitr'
import { envLabel } from '@/components/preview'
import { SEC_BODY, SEC_FOOT, SEC_HEAD } from '@/components/project-settings'
import { SettingsSkeleton } from '@/components/settings-skeleton'
import { Badge, StatusPill, type StatusTone } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardFooter, CardHeader } from '@/components/ui/card'
import { DataTable, TableSkeleton, columnHelper } from '@/components/ui/data-table'
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from '@/components/ui/menu'
import { Callout, EmptyState, toast } from '@/components/ui/feedback'

export const Route = createFileRoute('/o/$org/services/$service/backups')({
  validateSearch: (s: Record<string, unknown>): { tab?: ServiceBackupTab } => ({
    tab: isServiceBackupTab(s.tab) && s.tab !== 'backups' ? s.tab : undefined,
  }),
  component: BackupsTab,
})

const col = columnHelper<Backup>()
const tone: Record<BackupStatus, StatusTone> = {
  running: 'building',
  succeeded: 'live',
  failed: 'failed',
  expired: 'idle',
}

const restoreTone = (status: string): StatusTone =>
  status === 'succeeded' ? 'live' : status === 'failed' ? 'failed' : 'building'

const isTerminalRestore = (status: string) => status === 'succeeded' || status === 'failed'

function toSchedule(v: BackupScheduleView | undefined, legacyHour: number | undefined): BackupSchedule {
  if (v) {
    const { next_runs: _n, default_timezone: _d, ...s } = v
    return { ...s, retention: s.retention ?? {} }
  }
  const h = legacyHour ?? -1
  return { ...defaultSchedule(h >= 0), hour: h >= 0 ? h : 3, timezone: 'UTC' }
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

interface UnifiedRestoreRow {
  id: string
  kind: string
  status: string
  statusLabel: string
  at: string
  targetServiceId?: string
  detail?: string
  error?: string
}

function BackupsTab() {
  const t = useT()
  const lang = useLang()
  const { org, svc, env } = useServiceEnv()
  const search = Route.useSearch()
  const qc = useQueryClient()
  const role = useOrgRole(org)
  const canWrite = canEditArchitecture(useEffectiveProjectRole(org, svc.project_id))
  const isOwner = can(role, 'owner')
  const isDb = svc.source.type === 'database'
  const isPostgres = isDb && svc.source.database_kind === 'postgres'
  const hasVolumes = ownVolumes(svc).length > 0 && !svc.owner_service_id
  const isBackupable = isDb || hasVolumes

  const tabs = React.useMemo<ServiceBackupTab[]>(
    () => [
      'backups',
      'schedule',
      ...(isPostgres ? (['pitr'] as const) : hasVolumes ? (['volume'] as const) : []),
      'restores',
    ],
    [isPostgres, hasVolumes],
  )
  const tab: ServiceBackupTab = search.tab && tabs.includes(search.tab) ? search.tab : 'backups'

  const { state: storage, canPreview, retentionDays, refresh } = useBackupStorage(org, svc.project_id, isBackupable)
  const backups = useQuery({ ...q.backups(org, svc.id), enabled: isBackupable })
  const settings = useQuery({
    ...q.backupSettings(org, svc.id, env.id),
    enabled: isBackupable && (tab === 'schedule' || tab === 'volume' || !isDb),
    refetchOnWindowFocus: 'always',
  })
  const canEnable = storage === 'configured'
  const legacy = isDb && tab === 'schedule' && settings.isSuccess && !settings.data.schedule
  const links = useQuery({ ...q.links(org, svc.id), enabled: legacy })
  const pitr = useQuery({ ...q.pitr(org, svc.id, env.id), enabled: isPostgres && (tab === 'pitr' || tab === 'restores') })

  const [restoreOpen, setRestoreOpen] = React.useState(false)
  const [downloadTarget, setDownloadTarget] = React.useState<Backup | null>(null)
  const [restoreTarget, setRestoreTarget] = React.useState<Backup | null>(null)
  const [sessionRestores, setSessionRestores] = React.useState<BackupRestore[]>([])

  // Load restore history for the most recent succeeded backups plus any older backup restored
  // in this session so in-flight restores always poll to completion and show their final status.
  const queriedBackupIds = React.useMemo(() => {
    const ids = new Set(
      (backups.data?.items ?? []).filter((b) => b.status === 'succeeded').slice(0, 10).map((b) => b.id),
    )
    for (const r of sessionRestores) {
      if (r.backup_id) ids.add(r.backup_id)
    }
    return [...ids]
  }, [backups.data?.items, sessionRestores])
  const restoreQueries = useQueries({
    queries: queriedBackupIds.map((backupId) => ({
      queryKey: qk.backupRestores(org, svc.id, backupId),
      queryFn: () => api.backupRestores(org, svc.id, backupId),
      enabled: isBackupable && (tab === 'restores' || sessionRestores.length > 0),
      staleTime: 15_000,
      refetchInterval: (query: { state: { data?: { items: BackupRestore[] } } }) => {
        const items = query.state.data?.items
        if (items) return items.some((r) => !isTerminalRestore(r.status)) ? 3_000 : false
        return sessionRestores.some((r) => r.backup_id === backupId && !isTerminalRestore(r.status)) ? 3_000 : false
      },
    })),
  })

  const restoreRows = React.useMemo<UnifiedRestoreRow[]>(() => {
    const byId = new Map<string, UnifiedRestoreRow>()
    const statusMap = (kind: string, status: string): string => {
      if (kind === 'pitr') {
        const s = t.pitr.steps[status as keyof typeof t.pitr.steps]
        if (s) return s
        if (status === 'succeeded') return t.backups.dbRestore.status.succeeded ?? status
        if (status === 'failed') return t.backups.dbRestore.status.failed ?? status
        return status
      }
      const map = kind === 'database' ? t.backups.dbRestore.status : t.backups.volumeRestore.status
      return map[status] ?? status
    }

    const pushBackupRestore = (r: BackupRestore) => {
      const parts: string[] = []
      if (r.kind === 'volume_in_place' && r.previous_generation != null && r.new_generation != null) {
        parts.push(t.backups.restores.generationSwap(r.previous_generation, r.new_generation))
      }
      if (r.restored_bytes && r.restored_bytes > 0) parts.push(fmtBytes(r.restored_bytes))
      byId.set(r.id, {
        id: r.id,
        kind: r.kind,
        status: r.status,
        statusLabel: statusMap(r.kind, r.status),
        at: r.created_at,
        targetServiceId: r.target_service_id,
        detail: parts.join(' · ') || undefined,
        error: r.error,
      })
    }

    for (const r of sessionRestores) pushBackupRestore(r)
    for (const rq of restoreQueries) {
      for (const r of rq.data?.items ?? []) pushBackupRestore(r)
    }
    if (isPostgres && pitr.data?.restores) {
      for (const pr of pitr.data.restores as PitrRestore[]) {
        byId.set(pr.id, {
          id: pr.id,
          kind: 'pitr',
          status: pr.status,
          statusLabel: statusMap('pitr', pr.status),
          at: pr.created_at,
          targetServiceId: pr.new_service_id,
          detail: t.backups.restores.targetTime(fmtDateTime(lang, pr.target_time)),
          error: pr.error,
        })
      }
    }
    return [...byId.values()].sort((a, b) => Date.parse(b.at) - Date.parse(a.at))
  }, [sessionRestores, restoreQueries, isPostgres, pitr.data?.restores, t, lang])

  const restoresLoading = backups.isPending || (queriedBackupIds.length > 0 && restoreQueries.every((rq) => rq.isPending))

  const onBackupError = (e: unknown) => {
    if (e instanceof ApiError && e.status === 422) void refresh()
    toastError(t, e)
  }
  const run = useMutation({
    mutationFn: () => api.runBackup(org, svc.id, env.id),
    onSuccess: (b) => {
      qc.setQueryData(qk.backups(org, svc.id), (old: { items: Backup[]; next: string } | undefined) =>
        old ? { ...old, items: [b, ...old.items] } : old,
      )
      void qc.invalidateQueries({ queryKey: qk.backups(org, svc.id) })
      toast(t.backups.started)
    },
    onError: onBackupError,
  })

  // Only fall back to links on older panels. A late links response must not overwrite an edit.
  const savedSched = settings.data?.schedule ?? (legacy ? links.data?.backup_schedule : undefined)
  const legacyHour = settings.data?.schedule_hour ?? (legacy ? links.data?.backup_hour : undefined)
  const stored = React.useMemo(() => toSchedule(savedSched, legacyHour), [savedSched, legacyHour])
  const [edit, setEdit] = React.useState<BackupSchedule>()
  const draft = edit ?? stored
  React.useEffect(() => {
    setEdit(undefined)
  }, [org, svc.id])
  React.useEffect(() => {
    if (!canEnable && edit?.enabled) setEdit(undefined)
  }, [canEnable, edit])

  const schedule = useMutation({
    mutationFn: (s: BackupSchedule) => api.putBackupSchedule(org, svc.id, clean(s)),
    onSuccess: (r) => {
      setEdit(undefined)
      qc.setQueryData(qk.links(org, svc.id), (old: typeof links.data) => (old ? { ...old, backup_hour: r.hour, backup_schedule: r.schedule } : old))
      qc.setQueryData(qk.backupSettings(org, svc.id, env.id), (old: typeof settings.data) => (old ? { ...old, schedule_hour: r.hour, schedule: r.schedule } : old))
      toast(r.schedule.enabled ? t.backups.sched.saved(describeSchedule(t, lang, r.schedule, r.schedule.timezone)) : t.backups.scheduleOff)
    },
    onError: onBackupError,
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

  const running = backups.data?.items.some((b) => b.status === 'running')
  const availableNodes = settings.data?.available_nodes ?? []
  const backupItems = backups.data?.items ?? []
  const scheduleDirty = canWrite && !sameSchedule(draft, stored)

  const runNowButton = canWrite && (
    <Button variant="primary" loading={run.isPending} disabled={!canEnable || running} onClick={() => run.mutate()}>
      {!run.isPending && <HardDriveUpload />}
      {t.backups.runNow}
    </Button>
  )

  return (
    <div className="flex flex-col gap-6">
      {storage !== 'configured' && storage !== 'missing' && <Callout>{t.backups.backupStorage[storage]}</Callout>}
      {storage === 'missing' && (
        <Callout
          tone="warn"
          title={t.backups.noTargetTitle}
          action={isOwner && (
            <Button size="sm" asChild>
              <Link to="/o/$org/settings/backups" params={{ org }}>
                {t.backups.setTarget}
              </Link>
            </Button>
          )}
        >
          {t.backups.noTargetBody}
        </Callout>
      )}

      <ServiceBackupTabList
        org={org}
        service={svc.id}
        tabs={tabs}
        current={tab}
        labels={t.backups.tabs}
        counts={{ backups: backupItems.length, restores: restoreRows.length }}
        label={t.backups.tabsLabel}
      />

      {tab === 'backups' && (
        <ServiceBackupPanel tab="backups">
          <Card>
            <CardHeader
              className={SEC_HEAD}
              description={isDb ? t.backups.subtitle(envLabel(t, env)) : t.backups.volumeSubtitle(envLabel(t, env))}
              actions={backupItems.length > 0 ? runNowButton : undefined}
            />
            <CardBody className={SEC_BODY}>
              {backups.isPending ? (
                <TableSkeleton rows={3} cols={5} />
              ) : backupItems.length === 0 ? (
                <EmptyState icon={DatabaseBackup} title={t.backups.empty} action={runNowButton} />
              ) : (
                <DataTable
                  className="max-sm:[&_table]:table-fixed"
                  columns={columns}
                  data={backupItems}
                  getRowId={(b) => b.id}
                  meta={{ status: { className: 'max-sm:w-28' }, size_bytes: { hideOnMobile: true }, object_key: { hideOnMobile: true } }}
                />
              )}
            </CardBody>
          </Card>

          {isDb && (
            <DatabaseStorageCard
              org={org}
              service={svc.id}
              environment={env.id}
              canWrite={canWrite}
              className="border-t border-border-light pt-6"
            />
          )}

          {isDb && (
            <Collapsible open={restoreOpen} onOpenChange={setRestoreOpen} className="border-t border-border-light pt-2">
              <CollapsibleTrigger className="flex w-full items-center justify-between gap-3 rounded-md py-3 text-left transition-colors hover:text-title">
                <span className="flex items-center gap-2.5">
                  <ArchiveRestore className="size-4 shrink-0 text-description" />
                  <span>
                    <span className="block text-base font-medium text-title">{t.backups.restoreTitle}</span>
                    <span className="block font-desc text-sm text-description">{t.backups.restoreSubtitle}</span>
                  </span>
                </span>
                <ChevronDown className={cn('size-4 shrink-0 text-description transition-transform duration-200', restoreOpen && 'rotate-180')} />
              </CollapsibleTrigger>
              <CollapsibleContent className="pb-2 pt-3">
                <RestoreSteps kind={(svc.source.database_kind ?? 'postgres') as DatabaseKind} />
              </CollapsibleContent>
            </Collapsible>
          )}
        </ServiceBackupPanel>
      )}

      {tab === 'schedule' && (
        <ServiceBackupPanel tab="schedule">
          <Card>
            <CardHeader className={SEC_HEAD} description={t.backups.sched.hint} />
            <CardBody className={SEC_BODY}>
              <BackupSchedulePicker
                org={org}
                value={draft}
                onChange={(value) => setEdit(value.enabled ? value : { ...stored, enabled: false })}
                canEnable={canEnable}
                canPreview={canPreview}
                disabled={!canWrite || settings.isPending || (legacy && links.isPending) || schedule.isPending}
                saved={savedSched}
                targetRetentionDays={retentionDays}
              />
            </CardBody>
            {scheduleDirty && (canEnable || !draft.enabled) && (
              <CardFooter className={cn(SEC_FOOT, 'justify-end')}>
                <ScheduleActions dirty saving={schedule.isPending} onSave={() => schedule.mutate(draft)} onReset={() => setEdit(undefined)} />
              </CardFooter>
            )}
          </Card>
        </ServiceBackupPanel>
      )}

      {tab === 'pitr' && isPostgres && (
        <ServiceBackupPanel tab="pitr">
          <DatabasePitrCard
            org={org}
            service={svc.id}
            serviceName={svc.name}
            environment={env.id}
            canWrite={canWrite}
            isOwner={isOwner}
            embedded
          />
        </ServiceBackupPanel>
      )}

      {tab === 'volume' && !isDb && hasVolumes && (
        <ServiceBackupPanel tab="volume">
          {settings.isPending ? (
            <SettingsSkeleton variant="form" titled={false} />
          ) : settings.data ? (
            <VolumeBackupSettingsCard
              org={org}
              service={svc.id}
              environment={env.id}
              settings={settings.data}
              canWrite={canWrite}
              embedded
            />
          ) : null}
        </ServiceBackupPanel>
      )}

      {tab === 'restores' && (
        <ServiceBackupPanel tab="restores">
          <Card>
            <CardHeader className={SEC_HEAD} description={t.backups.restores.subtitle} />
            <CardBody className={SEC_BODY}>
              {restoresLoading ? (
                <TableSkeleton rows={3} cols={4} />
              ) : restoreRows.length === 0 ? (
                <EmptyState
                  icon={RotateCcw}
                  title={t.backups.restores.emptyTitle}
                  body={t.backups.restores.emptyBody}
                  action={
                    <Button variant="secondary" asChild>
                      <Link
                        to="/o/$org/services/$service/backups"
                        params={{ org, service: svc.id }}
                        search={(prev) => ({ ...prev, tab: undefined })}
                      >
                        {t.backups.restores.goToBackups}
                      </Link>
                    </Button>
                  }
                />
              ) : (
                <ul className="divide-y divide-border-light border-t border-border-light">
                  {restoreRows.map((r) => (
                    <li key={r.id} className="flex flex-wrap items-center justify-between gap-3 py-4">
                      <div className="min-w-0 flex-1 space-y-1">
                        <div className="flex flex-wrap items-center gap-2">
                          <StatusPill tone={restoreTone(r.status)}>{r.statusLabel}</StatusPill>
                          <Badge tone="neutral">{t.backups.restores.kinds[r.kind] ?? r.kind}</Badge>
                          {r.detail && <span className="font-mono text-xs text-subtitle">{r.detail}</span>}
                        </div>
                        <p className="font-desc text-xs text-description">
                          {relTime(lang, r.at)} · {fmtDateTime(lang, r.at)}
                        </p>
                        {r.error && <p className="text-xs text-danger-fg [overflow-wrap:anywhere]">{r.error}</p>}
                      </div>
                      {r.status === 'succeeded' && r.targetServiceId && r.targetServiceId !== svc.id && (
                        <Button size="sm" variant="secondary" asChild>
                          <Link to="/o/$org/services/$service" params={{ org, service: r.targetServiceId }}>
                            {t.backups.restores.openTarget}
                            <ArrowUpRight className="size-3.5" />
                          </Link>
                        </Button>
                      )}
                    </li>
                  ))}
                </ul>
              )}
            </CardBody>
          </Card>
        </ServiceBackupPanel>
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
          onStarted={(r) => setSessionRestores((prev) => [r, ...prev.filter((x) => x.id !== r.id)])}
        />
      ) : (
        <VolumeRestoreDialog
          open={!!restoreTarget}
          onOpenChange={(v) => { if (!v) setRestoreTarget(null) }}
          org={org}
          svc={svc}
          backup={restoreTarget}
          nodes={availableNodes}
          onStarted={(r) => setSessionRestores((prev) => [r, ...prev.filter((x) => x.id !== r.id)])}
        />
      )}
    </div>
  )
}

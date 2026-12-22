import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  Activity,
  Container,
  Cpu,
  FileCode2,
  PenLine,
  Play,
  Plus,
  RefreshCw,
  ShieldCheck,
  Trash2,
  XCircle,
} from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import {
  EXECUTION_MODES,
  formatDurationSeconds,
  parseLabelList,
  runnerJobTone,
  runnerWorkflowSnippet,
} from '@/lib/cloud-compute'
import type {
  MachinePool,
  RunnerExecutionMode,
  RunnerJobStatus,
  RunnerProfile,
  RunnerProfileInput,
} from '@/lib/types'
import { fmtDateTime, relTime, useLang, useT } from '@/i18n'
import { useCloudComputeText } from '@/i18n/cloud-compute'
import { toastError } from '@/components/toast-error'
import { useMe } from '@/components/shell'
import { ErrorState, Mono } from '@/components/common'
import { CodeBlock } from '@/components/code-block'
import { ConfirmDialog } from '@/components/confirm'
import { Badge, Chip, StatusPill } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardHeader } from '@/components/ui/card'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Checkbox, Field, Input, NativeSelect } from '@/components/ui/input'
import { Callout, EmptyState, Skeleton, toast } from '@/components/ui/feedback'
import { Switch } from '@/components/ui/menu'
import { SEC_BODY, SEC_HEAD } from '@/components/project-settings'

const JOB_STATUSES: readonly RunnerJobStatus[] = [
  'queued',
  'provisioning',
  'running',
  'completed',
  'failed',
  'cancelled',
  'rejected',
]

export function GitHubRunnersSection({
  org,
  canWrite,
  isOwner,
}: {
  org: string
  canWrite: boolean
  isOwner: boolean
}) {
  const ct = useCloudComputeText()
  const profiles = useQuery(q.runnerProfiles(org))
  const firstLabels = profiles.data?.find((p) => p.enabled)?.match_labels ?? ['self-hosted', 'berth']

  return (
    <section className="flex flex-col gap-6" data-testid="github-runners-section">
      <div>
        <h2 className="text-lg font-medium text-title">{ct.runners.title}</h2>
        <p className="mt-1 font-desc text-sm text-description">{ct.runners.description}</p>
      </div>

      <Callout tone="info" title={ct.runners.prereqTitle}>
        {ct.runners.prereqBody}
      </Callout>

      <RunnerProfilesCard org={org} isOwner={isOwner} />

      <Card data-testid="runner-snippet-card">
        <CardHeader
          className={SEC_HEAD}
          icon={<FileCode2 />}
          title={ct.runners.snippet.title}
          description={ct.runners.snippet.note}
        />
        <CardBody className={SEC_BODY}>
          <CodeBlock
            code={runnerWorkflowSnippet(firstLabels)}
            language="yaml"
            label=".github/workflows/ci.yml"
            testId="runner-workflow-snippet"
          />
        </CardBody>
      </Card>

      <RunnerJobsCard org={org} canWrite={canWrite} />
    </section>
  )
}

function RunnerProfilesCard({ org, isOwner }: { org: string; isOwner: boolean }) {
  const t = useT()
  const ct = useCloudComputeText()
  const qc = useQueryClient()
  const me = useMe()
  const profiles = useQuery(q.runnerProfiles(org))
  const pools = useQuery({ ...q.machinePools(), enabled: me.platform_admin })
  const [dialogOpen, setDialogOpen] = React.useState(false)
  const [editing, setEditing] = React.useState<RunnerProfile | null>(null)
  const [deleting, setDeleting] = React.useState<RunnerProfile | null>(null)

  const poolNames = React.useMemo(
    () => new Map((pools.data ?? []).map((p) => [p.id, p.name])),
    [pools.data],
  )

  const del = useMutation({
    mutationFn: (id: string) => api.deleteRunnerProfile(org, id),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: qk.runnerProfiles(org) })
      toast(ct.runners.profiles.deleted)
      setDeleting(null)
    },
    onError: (e) => {
      setDeleting(null)
      toastError(t, e)
    },
  })

  const items = profiles.data ?? []

  return (
    <Card data-testid="runner-profiles-card">
      <CardHeader
        className={SEC_HEAD}
        icon={<Cpu />}
        title={ct.runners.profiles.title}
        description={ct.runners.profiles.description}
        actions={
          isOwner ? (
            <Button
              size="sm"
              variant="primary"
              onClick={() => {
                setEditing(null)
                setDialogOpen(true)
              }}
            >
              <Plus />
              {ct.runners.profiles.add}
            </Button>
          ) : undefined
        }
      />
      <CardBody className={`${SEC_BODY} flex flex-col gap-3`}>
        {!isOwner && (
          <p className="font-desc text-xs text-description">{ct.runners.profiles.ownerOnlyHint}</p>
        )}
        {profiles.isPending ? (
          <Skeleton className="h-24 w-full" />
        ) : profiles.isError ? (
          <ErrorState error={profiles.error} onRetry={() => void profiles.refetch()} />
        ) : items.length === 0 ? (
          <EmptyState
            icon={Play}
            title={ct.runners.profiles.emptyTitle}
            body={ct.runners.profiles.emptyBody}
            action={
              isOwner ? (
                <Button
                  size="sm"
                  variant="primary"
                  onClick={() => {
                    setEditing(null)
                    setDialogOpen(true)
                  }}
                >
                  <Plus />
                  {ct.runners.profiles.add}
                </Button>
              ) : undefined
            }
          />
        ) : (
          <div className="flex flex-col divide-y divide-border-light rounded-lg border border-border-light">
            {items.map((prof) => (
              <div key={prof.id} className="flex flex-col gap-3 p-4 sm:flex-row sm:items-center sm:justify-between">
                <div className="min-w-0 flex-1 space-y-2">
                  <div className="flex flex-wrap items-center gap-1.5">
                    <span className="font-medium text-title">{prof.name}</span>
                    <Badge tone="accent" className="font-mono">{prof.execution_mode}</Badge>
                    {prof.require_docker && (
                      <Badge tone="progress">
                        <Container />
                        {ct.runners.profiles.dockerBadge}
                      </Badge>
                    )}
                    {prof.arch && <Badge tone="outline" className="font-mono">{prof.arch}</Badge>}
                    {prof.cache_enabled && <Badge tone="ok">{ct.runners.profiles.cacheBadge}</Badge>}
                    <Badge tone={prof.allow_public_repos ? 'warn' : 'neutral'}>
                      {prof.allow_public_repos ? ct.runners.profiles.publicAllowedBadge : ct.runners.profiles.privateOnlyBadge}
                    </Badge>
                    <Badge tone={prof.allow_fork_prs ? 'danger' : 'outline'}>
                      <ShieldCheck />
                      {prof.allow_fork_prs ? ct.runners.profiles.forkAllowedBadge : ct.runners.profiles.forkBlockedBadge}
                    </Badge>
                    {!prof.enabled && <Badge tone="neutral">{ct.runners.profiles.disabledBadge}</Badge>}
                  </div>
                  <div className="flex flex-wrap items-center gap-1.5">
                    {prof.match_labels.map((lbl) => (
                      <Chip key={lbl} mono>{lbl}</Chip>
                    ))}
                  </div>
                  <div className="flex flex-wrap items-center gap-x-3 gap-y-1 font-desc text-xs text-description">
                    <span>{Math.round((prof.cpu_milli || 2000) / 100) / 10} vCPU · {prof.memory_mb || 4096} MB · {prof.timeout_minutes || 60}m</span>
                    {!!prof.pool_ids?.length && (
                      <span>
                        pools:{' '}
                        {prof.pool_ids.map((pid) => poolNames.get(pid) ?? pid).join(', ')}
                      </span>
                    )}
                    {prof.image && <Mono>{prof.image}</Mono>}
                  </div>
                </div>
                {isOwner && (
                  <div className="flex shrink-0 items-center gap-1">
                    <Button
                      size="icon-sm"
                      variant="ghost"
                      aria-label={`${ct.runners.profiles.edit} ${prof.name}`}
                      onClick={() => {
                        setEditing(prof)
                        setDialogOpen(true)
                      }}
                    >
                      <PenLine />
                    </Button>
                    <Button
                      size="icon-sm"
                      variant="danger-ghost"
                      aria-label={`${t.common.remove} ${prof.name}`}
                      onClick={() => setDeleting(prof)}
                    >
                      <Trash2 />
                    </Button>
                  </div>
                )}
              </div>
            ))}
          </div>
        )}
      </CardBody>

      <RunnerProfileDialog
        org={org}
        open={dialogOpen}
        profile={editing}
        availablePools={pools.data ?? []}
        isPlatformAdmin={me.platform_admin}
        onOpenChange={(open) => {
          setDialogOpen(open)
          if (!open) setEditing(null)
        }}
      />

      <ConfirmDialog
        open={!!deleting}
        onOpenChange={(o) => !o && setDeleting(null)}
        title={deleting ? ct.runners.profiles.deleteTitle(deleting.name) : ''}
        body={ct.runners.profiles.deleteBody}
        danger
        confirmLabel={t.common.remove}
        loading={del.isPending}
        onConfirm={() => deleting && del.mutate(deleting.id)}
      />
    </Card>
  )
}

function RunnerProfileDialog({
  org,
  open,
  profile,
  availablePools,
  isPlatformAdmin,
  onOpenChange,
}: {
  org: string
  open: boolean
  profile: RunnerProfile | null
  availablePools: MachinePool[]
  isPlatformAdmin: boolean
  onOpenChange: (open: boolean) => void
}) {
  const t = useT()
  const ct = useCloudComputeText()
  const qc = useQueryClient()
  const isEdit = !!profile

  const [name, setName] = React.useState('')
  const [labelsRaw, setLabelsRaw] = React.useState('self-hosted, berth')
  const [executionMode, setExecutionMode] = React.useState<RunnerExecutionMode>('auto')
  const [requireDocker, setRequireDocker] = React.useState(false)
  const [arch, setArch] = React.useState<'' | 'amd64' | 'arm64'>('')
  const [selectedPools, setSelectedPools] = React.useState<string[]>([])
  const [manualPools, setManualPools] = React.useState('')
  const [image, setImage] = React.useState('')
  const [cpuMilli, setCpuMilli] = React.useState('2000')
  const [memoryMB, setMemoryMB] = React.useState('4096')
  const [timeoutMin, setTimeoutMin] = React.useState('60')
  const [cacheEnabled, setCacheEnabled] = React.useState(true)
  const [allowPublic, setAllowPublic] = React.useState(false)
  const [allowForks, setAllowForks] = React.useState(false)
  const [enabled, setEnabled] = React.useState(true)

  React.useEffect(() => {
    if (!open) return
    if (profile) {
      setName(profile.name)
      setLabelsRaw((profile.match_labels ?? []).join(', '))
      setExecutionMode(profile.execution_mode || 'auto')
      setRequireDocker(!!profile.require_docker)
      setArch(profile.arch || '')
      setSelectedPools(profile.pool_ids ? [...profile.pool_ids] : [])
      setManualPools((profile.pool_ids ?? []).join(', '))
      setImage(profile.image ?? '')
      setCpuMilli(String(profile.cpu_milli || 2000))
      setMemoryMB(String(profile.memory_mb || 4096))
      setTimeoutMin(String(profile.timeout_minutes || 60))
      setCacheEnabled(!!profile.cache_enabled)
      setAllowPublic(!!profile.allow_public_repos)
      setAllowForks(!!profile.allow_fork_prs)
      setEnabled(profile.enabled)
    } else {
      setName('')
      setLabelsRaw('self-hosted, berth')
      setExecutionMode('auto')
      setRequireDocker(false)
      setArch('')
      setSelectedPools([])
      setManualPools('')
      setImage('')
      setCpuMilli('2000')
      setMemoryMB('4096')
      setTimeoutMin('60')
      setCacheEnabled(true)
      setAllowPublic(false)
      setAllowForks(false)
      setEnabled(true)
    }
    // Only initialize when opening or switching target profile, not on background refetches.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, profile?.id])

  const parsedLabels = parseLabelList(labelsRaw)

  const save = useMutation({
    mutationFn: () => {
      const poolIDs = isPlatformAdmin && availablePools.length > 0
        ? selectedPools
        : parseLabelList(manualPools)
      const body: RunnerProfileInput = {
        name: name.trim(),
        match_labels: parsedLabels,
        pool_ids: poolIDs,
        execution_mode: executionMode,
        require_docker: requireDocker,
        arch,
        image: isEdit ? image.trim() : (image.trim() || undefined),
        cpu_milli: Math.max(500, Number(cpuMilli) || 2000),
        memory_mb: Math.max(512, Number(memoryMB) || 4096),
        timeout_minutes: Math.max(5, Math.min(360, Number(timeoutMin) || 60)),
        cache_enabled: cacheEnabled,
        allow_public_repos: allowPublic,
        allow_fork_prs: allowForks,
        enabled,
      }
      if (isEdit && profile) return api.updateRunnerProfile(org, profile.id, body)
      return api.createRunnerProfile(org, body)
    },
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: qk.runnerProfiles(org) })
      toast(isEdit ? ct.runners.profiles.updated : ct.runners.profiles.created)
      onOpenChange(false)
    },
    onError: (e) => toastError(t, e),
  })

  const togglePool = (id: string, checked: boolean) => {
    setSelectedPools((prev) => (checked ? Array.from(new Set([...prev, id])) : prev.filter((x) => x !== id)))
  }

  const canSubmit = !!name.trim() && parsedLabels.length > 0

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        title={isEdit ? `${ct.runners.profiles.edit} · ${profile?.name}` : ct.runners.profiles.add}
        className="sm:max-w-2xl"
        footer={
          <>
            <Button onClick={() => onOpenChange(false)}>{t.common.cancel}</Button>
            <Button variant="primary" disabled={!canSubmit} loading={save.isPending} onClick={() => save.mutate()}>
              {t.common.save}
            </Button>
          </>
        }
      >
        <div className="flex flex-col gap-4">
          <div className="grid gap-4 sm:grid-cols-2">
            <Field label={ct.runners.profiles.nameLabel} htmlFor="rp-name">
              <Input
                id="rp-name"
                value={name}
                onChange={(e) => setName(e.target.value)}
                placeholder={ct.runners.profiles.namePlaceholder}
              />
            </Field>
            <Field label={ct.runners.profiles.archLabel} htmlFor="rp-arch">
              <NativeSelect id="rp-arch" value={arch} onChange={(e) => setArch(e.target.value as '' | 'amd64' | 'arm64')}>
                <option value="">{ct.runners.profiles.archAny}</option>
                <option value="amd64">amd64 (x86_64)</option>
                <option value="arm64">arm64 (ARM64)</option>
              </NativeSelect>
            </Field>
          </div>

          <Field label={ct.runners.profiles.labelsLabel} htmlFor="rp-labels" hint={ct.runners.profiles.labelsHint}>
            <Input
              id="rp-labels"
              className="font-mono"
              value={labelsRaw}
              onChange={(e) => setLabelsRaw(e.target.value)}
              placeholder={ct.runners.profiles.labelsPlaceholder}
            />
          </Field>

          <Field label={ct.runners.profiles.modeLabel} htmlFor="rp-mode">
            <NativeSelect
              id="rp-mode"
              value={executionMode}
              onChange={(e) => setExecutionMode(e.target.value as RunnerExecutionMode)}
            >
              {EXECUTION_MODES.map((m) => (
                <option key={m} value={m}>
                  {ct.runners.profiles.modes[m]}
                </option>
              ))}
            </NativeSelect>
          </Field>

          <label className="flex cursor-pointer items-start justify-between gap-4 rounded-lg bg-fill-weak p-3.5">
            <span className="min-w-0">
              <span className="block text-sm font-medium text-title">{ct.runners.profiles.requireDockerLabel}</span>
              <span className="mt-0.5 block font-desc text-xs text-description">{ct.runners.profiles.requireDockerHint}</span>
            </span>
            <Switch checked={requireDocker} onCheckedChange={setRequireDocker} aria-label={ct.runners.profiles.requireDockerLabel} className="mt-0.5 shrink-0" />
          </label>

          <Field label={ct.runners.profiles.poolsLabel} hint={availablePools.length === 0 ? ct.runners.profiles.poolsEmptyHint : undefined}>
            {isPlatformAdmin && availablePools.length > 0 ? (
              <div className="grid gap-2 sm:grid-cols-2">
                {availablePools.map((pool) => {
                  const checked = selectedPools.includes(pool.id)
                  return (
                    <label
                      key={pool.id}
                      className="flex cursor-pointer items-start gap-2.5 rounded-md border border-border-light bg-fill-weak px-3 py-2 text-sm"
                    >
                      <Checkbox checked={checked} onChange={(e) => togglePool(pool.id, e.target.checked)} className="mt-0.5" />
                      <span className="min-w-0 flex-1">
                        <span className="block font-medium text-title">{pool.name}</span>
                        <span className="block font-mono text-[11px] text-description">
                          {pool.bootstrap_mode} · {pool.region} · {pool.arch} · Tier {pool.cost_tier}
                        </span>
                      </span>
                    </label>
                  )
                })}
              </div>
            ) : (
              <Input
                className="font-mono text-sm"
                value={manualPools}
                onChange={(e) => setManualPools(e.target.value)}
                placeholder={ct.runners.profiles.poolsManualPlaceholder}
              />
            )}
          </Field>

          <Field label={ct.runners.profiles.imageLabel} htmlFor="rp-image">
            <Input
              id="rp-image"
              className="font-mono text-sm"
              value={image}
              onChange={(e) => setImage(e.target.value)}
              placeholder={ct.runners.profiles.imagePlaceholder}
            />
          </Field>

          <div className="grid gap-4 sm:grid-cols-3">
            <Field label={ct.runners.profiles.cpuLabel} htmlFor="rp-cpu">
              <Input id="rp-cpu" type="number" min={500} value={cpuMilli} onChange={(e) => setCpuMilli(e.target.value)} />
            </Field>
            <Field label={ct.runners.profiles.memoryLabel} htmlFor="rp-mem">
              <Input id="rp-mem" type="number" min={512} value={memoryMB} onChange={(e) => setMemoryMB(e.target.value)} />
            </Field>
            <Field label={ct.runners.profiles.timeoutLabel} htmlFor="rp-timeout">
              <Input id="rp-timeout" type="number" min={5} max={360} value={timeoutMin} onChange={(e) => setTimeoutMin(e.target.value)} />
            </Field>
          </div>

          <div className="flex flex-col gap-2">
            <label className="flex items-center justify-between gap-4 rounded-lg bg-fill-weak px-3.5 py-2.5">
              <span className="text-sm font-medium text-title">{ct.runners.profiles.cacheLabel}</span>
              <Switch checked={cacheEnabled} onCheckedChange={setCacheEnabled} aria-label={ct.runners.profiles.cacheLabel} />
            </label>
            <label className="flex items-center justify-between gap-4 rounded-lg bg-fill-weak px-3.5 py-2.5">
              <span className="text-sm font-medium text-title">{ct.runners.profiles.publicLabel}</span>
              <Switch checked={allowPublic} onCheckedChange={setAllowPublic} aria-label={ct.runners.profiles.publicLabel} />
            </label>
            <label className="flex items-center justify-between gap-4 rounded-lg bg-fill-weak px-3.5 py-2.5">
              <span className="text-sm font-medium text-title">{ct.runners.profiles.forkLabel}</span>
              <Switch checked={allowForks} onCheckedChange={setAllowForks} aria-label={ct.runners.profiles.forkLabel} />
            </label>
            {allowForks && <Callout tone="danger">{ct.runners.profiles.forkWarn}</Callout>}
            <label className="flex items-center justify-between gap-4 rounded-lg bg-fill-weak px-3.5 py-2.5">
              <span className="text-sm font-medium text-title">{ct.runners.profiles.enabledLabel}</span>
              <Switch checked={enabled} onCheckedChange={setEnabled} aria-label={ct.runners.profiles.enabledLabel} />
            </label>
          </div>
        </div>
      </DialogContent>
    </Dialog>
  )
}

function RunnerJobsCard({ org, canWrite }: { org: string; canWrite: boolean }) {
  const t = useT()
  const ct = useCloudComputeText()
  const lang = useLang()
  const qc = useQueryClient()
  const [statusFilter, setStatusFilter] = React.useState<RunnerJobStatus | ''>('')
  const jobs = useQuery(q.runnerJobs(org, statusFilter))

  const cancel = useMutation({
    mutationFn: (jobId: string) => api.cancelRunnerJob(org, jobId),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: ['org', org, 'runner-jobs'] })
      toast(ct.runners.jobs.cancelled)
    },
    onError: (e) => toastError(t, e),
  })

  const items = jobs.data ?? []

  return (
    <Card data-testid="runner-jobs-card">
      <CardHeader
        className={SEC_HEAD}
        icon={<Activity />}
        title={ct.runners.jobs.title}
        description={ct.runners.jobs.description}
        actions={
          <div className="flex items-center gap-2">
            <NativeSelect
              inputSize="sm"
              className="w-40"
              aria-label={ct.runners.jobs.colStatus}
              value={statusFilter}
              onChange={(e) => setStatusFilter(e.target.value as RunnerJobStatus | '')}
            >
              <option value="">{ct.runners.jobs.filterAll}</option>
              {JOB_STATUSES.map((s) => (
                <option key={s} value={s}>
                  {ct.runners.jobs.statuses[s]}
                </option>
              ))}
            </NativeSelect>
            <Button size="icon-sm" variant="ghost" aria-label="Refresh" onClick={() => void jobs.refetch()}>
              <RefreshCw />
            </Button>
          </div>
        }
      />
      <CardBody className={SEC_BODY}>
        {jobs.isPending ? (
          <Skeleton className="h-24 w-full" />
        ) : jobs.isError ? (
          <ErrorState error={jobs.error} onRetry={() => void jobs.refetch()} />
        ) : items.length === 0 ? (
          <EmptyState
            icon={Activity}
            title={ct.runners.jobs.emptyTitle}
            body={ct.runners.jobs.emptyBody}
          />
        ) : (
          <div className="overflow-x-auto rounded-lg border border-border-light">
            <table className="w-full min-w-[680px] text-left text-sm">
              <thead className="border-b border-border-light bg-fill-weak text-xs font-medium text-description">
                <tr>
                  <th className="px-3.5 py-2.5">{ct.runners.jobs.colRepo}</th>
                  <th className="px-3.5 py-2.5">{ct.runners.jobs.colStatus}</th>
                  <th className="px-3.5 py-2.5">{ct.runners.jobs.colTier}</th>
                  <th className="px-3.5 py-2.5">{ct.runners.jobs.colTarget}</th>
                  <th className="px-3.5 py-2.5">{ct.runners.jobs.colDuration}</th>
                  <th className="px-3.5 py-2.5 text-right">{ct.runners.jobs.colActions}</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-border-light">
                {items.map((job) => {
                  const active = job.status === 'queued' || job.status === 'provisioning' || job.status === 'running'
                  const tierLabel = job.tier_used ? (ct.runners.jobs.tiers[job.tier_used] ?? job.tier_used) : '—'
                  const tierTone =
                    job.tier_used === 'static_free'
                      ? 'ok'
                      : job.tier_used === 'hourly_reuse'
                        ? 'progress'
                        : 'accent'
                  return (
                    <tr key={job.id} className="align-top">
                      <td className="px-3.5 py-3">
                        <div className="flex flex-wrap items-center gap-1.5">
                          <Mono className="font-medium text-title">{job.github_repo_full_name}</Mono>
                          {job.is_fork_pr && <Badge tone="warn">fork PR</Badge>}
                          <Mono className="text-[11px] text-description">#{job.github_job_id}</Mono>
                        </div>
                        <div className="mt-1 flex flex-wrap gap-1">
                          {(job.labels ?? []).map((lbl) => (
                            <Chip key={lbl} mono className="h-5 text-[11px]">{lbl}</Chip>
                          ))}
                        </div>
                        {job.error && (
                          <p className="mt-1 max-w-sm font-mono text-[11px] text-danger-fg [overflow-wrap:anywhere]">
                            {job.error}
                          </p>
                        )}
                      </td>
                      <td className="px-3.5 py-3">
                        <StatusPill tone={runnerJobTone(job.status)}>
                          {ct.runners.jobs.statuses[job.status] ?? job.status}
                        </StatusPill>
                      </td>
                      <td className="px-3.5 py-3">
                        <div className="flex flex-col items-start gap-1">
                          {job.tier_used && <Badge tone={tierTone}>{tierLabel}</Badge>}
                          <Badge tone="neutral" className="font-mono text-[11px]">{job.execution_mode}</Badge>
                        </div>
                      </td>
                      <td className="px-3.5 py-3 font-mono text-xs text-subtitle">
                        {job.node_id && <div>node: {job.node_id}</div>}
                        {job.machine_id && <div>vm: {job.machine_id}</div>}
                        {!job.node_id && !job.machine_id && <span className="text-description">—</span>}
                      </td>
                      <td className="px-3.5 py-3 font-desc text-xs text-subtitle">
                        <div className="tabular-nums">{formatDurationSeconds(job.billable_seconds)}</div>
                        <div className="mt-0.5 text-description" title={fmtDateTime(lang, job.queued_at)}>
                          {relTime(lang, job.queued_at)}
                        </div>
                      </td>
                      <td className="px-3.5 py-3 text-right">
                        {canWrite && active && (
                          <Button
                            size="xs"
                            variant="danger-ghost"
                            disabled={cancel.isPending}
                            onClick={() => cancel.mutate(job.id)}
                          >
                            <XCircle />
                            {ct.runners.jobs.cancel}
                          </Button>
                        )}
                      </td>
                    </tr>
                  )
                })}
              </tbody>
            </table>
          </div>
        )}
      </CardBody>
    </Card>
  )
}

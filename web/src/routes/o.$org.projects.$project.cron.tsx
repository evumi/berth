import * as React from 'react'
import { createFileRoute, useNavigate } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient, useSuspenseQuery } from '@tanstack/react-query'
import { BookOpen, CalendarClock, FileCode2, History, MoreHorizontal, Pencil, Play, Plus, Square, Trash2 } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { CronHttpMethod, CronJob, CronJobInput, CronRun, CronTargetKind, Environment, ProjectCapabilities, ServiceWithStatus } from '@/lib/types'
import {
  BERTH_JSON_EXAMPLE,
  CRON_DOCS_URL,
  SCHEDULE_PRESETS,
  SIGNATURE_EXAMPLE,
  TIMEOUT_LIMITS,
  VERCEL_JSON_EXAMPLE,
  describeSchedule,
  fileJob,
  fmtTimeout,
  parseTimeout,
  runActive,
  runDuration,
  runTone,
  validSchedule,
} from '@/lib/cron'
import { cn } from '@/lib/utils'
import { shellQuote } from '@/lib/command'
import { errorText, fmtDateTime, fmtDuration, relTime, useLang, useT, type Lang } from '@/i18n'
import type { Messages } from '@/i18n/zh'
import { toastError } from '@/components/toast-error'
import { can, useOrgRole } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { Dot, ErrorState, PageHeader, Segmented } from '@/components/common'
import { CapabilityViews } from '@/components/capability-views'
import { CapabilityEnvTabs as EnvTabs, capabilityEnvironments } from '@/components/capability-env-tabs'
import { CapabilityEmpty } from '@/components/capabilities'
import { CommandEditor } from '@/components/command-editor'
import { CodeBlock, InlineCode } from '@/components/code-block'
import { ConfirmDialog } from '@/components/confirm'
import { TerminalLog } from '@/components/deploy'
import { useUserName } from '@/components/deployment'
import { SEC_BODY, SEC_FOOT, SEC_HEAD } from '@/components/project-settings'
import { Badge, Chip } from '@/components/ui/badge'
import { Button, Spinner } from '@/components/ui/button'
import { Card, CardBody, CardFooter, CardHeader } from '@/components/ui/card'
import { DataTable, TableSkeleton, columnHelper } from '@/components/ui/data-table'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Callout, EmptyState, Skeleton, toast } from '@/components/ui/feedback'
import { Field, Input, NativeSelect } from '@/components/ui/input'
import { Menu, MenuContent, MenuItem, MenuSeparator, MenuTrigger, Switch } from '@/components/ui/menu'

export const Route = createFileRoute('/o/$org/projects/$project/cron')({
  validateSearch: (s: Record<string, unknown>): { env?: string } => (typeof s.env === 'string' ? { env: s.env } : {}),
  loader: ({ context: { queryClient: qc }, params: { org, project } }) =>
    Promise.all([qc.ensureQueryData(q.project(org, project)), qc.ensureQueryData(q.environments(org, project))]),
  ...pageDefaults,
  component: CronPage,
})

// ---------- describing schedules and runs ----------

function describe(t: Messages, expr: string): string {
  const c = t.cron.describe
  const d = describeSchedule(expr)
  const utc = (s: string) => `${s} ${c.utc}`
  switch (d.k) {
    case 'everyMinute':
      return c.everyMinute
    case 'everyNMinutes':
      return c.everyNMinutes(d.n)
    case 'hourly':
      return c.hourly(String(d.minute).padStart(2, '0'))
    case 'everyNHours':
      return c.everyNHours(d.n, String(d.minute).padStart(2, '0'))
    case 'daily':
      return utc(c.daily(d.time))
    case 'weekdays':
      return utc(c.weekdays(d.time))
    case 'weekly':
      return utc(c.weekly(d.days.map((i) => c.days[i]).join(c.daySep), d.time))
    case 'monthly':
      return utc(c.monthly(d.day, d.time))
    case 'yearly':
      return utc(c.yearly(d.month, d.day, d.time))
    default:
      return utc(c.custom(expr))
  }
}

function RunBadge({ run, className }: { run: Pick<CronRun, 'status'>; className?: string }) {
  const t = useT()
  const tone = runTone(run.status)
  return (
    <Badge tone={tone} className={className} data-testid="cron-run-status">
      {(tone === 'progress' || tone === 'neutral') && <Dot tone={tone === 'progress' ? 'progress' : 'neutral'} pulse />}
      {t.cron.runStatus[run.status]}
    </Badge>
  )
}

/** HTTP jobs often take well under a second: show milliseconds there. */
function durText(t: Messages, ms: number): string {
  return ms < 1000 ? `${Math.round(ms)} ms` : fmtDuration(t, ms)
}

function runResult(t: Messages, r: CronRun): string | undefined {
  if (typeof r.exit_code === 'number') return t.cron.runs.exitCode(r.exit_code)
  if (typeof r.http_status === 'number' && r.http_status > 0) return t.cron.runs.httpStatus(r.http_status)
  return undefined
}


// ---------- page ----------

function CronPage() {
  const t = useT()
  const { org, project } = Route.useParams()
  const { data } = useSuspenseQuery(q.project(org, project))
  const canWrite = can(useOrgRole(org), 'member')
  const caps = useQuery(q.capabilities(org, project))
  const [creating, setCreating] = React.useState(false)
  const on = !!caps.data?.cron.enabled
  return (
    <>
      <PageHeader
        title={t.capPage.cron.title}
        description={t.cron.description}
      />
      {caps.isError ? (
        <ErrorState error={caps.error} onRetry={() => caps.refetch()} />
      ) : !caps.data ? (
        <Skeleton className="h-80 w-full rounded-xl" />
      ) : on ? (
        <CronView org={org} project={project} caps={caps.data} canWrite={canWrite} creating={creating} setCreating={setCreating} />
      ) : (
        <>
          <CapabilityEmpty org={org} project={project} projectName={data.name} tab="cron" canWrite={canWrite} />
          <OffJobs org={org} project={project} />
        </>
      )}
    </>
  )
}

/** Cron is off: the definitions are kept (read-only) and nothing runs. */
function OffJobs({ org, project }: { org: string; project: string }) {
  const t = useT()
  const { data: envs } = useSuspenseQuery(q.environments(org, project))
  const prod = envs.items.find((e) => e.kind === 'production')
  const jobs = useQuery({ queryKey: qk.cronJobs(org, project, prod?.id ?? ''), queryFn: () => api.cronJobs(org, project, prod?.id), retry: false })
  if (!prod || !jobs.data?.items.length) return null
  return (
    <Card data-testid="cron-off-jobs">
      <CardHeader className={SEC_HEAD} icon={<CalendarClock />} title={t.cron.offTitle} description={t.cron.offBody} />
      <JobsTable org={org} project={project} env={prod} jobs={jobs.data.items} canWrite={false} readOnly />
    </Card>
  )
}

function CronView({
  org,
  project,
  canWrite,
  creating,
  setCreating,
}: {
  org: string
  project: string
  caps: ProjectCapabilities
  canWrite: boolean
  creating: boolean
  setCreating: (v: boolean) => void
}) {
  const t = useT()
  const search = Route.useSearch()
  const navigate = useNavigate({ from: Route.fullPath })
  const { data: envs } = useSuspenseQuery(q.environments(org, project))
  const shown = capabilityEnvironments(envs.items)
  const prod = shown.find((e) => e.kind === 'production')
  const env = shown.find((e) => e.id === (envs.items.some((old) => old.id === search.env && old.kind === 'preview') ? 'preview' : search.env)) ?? prod
  const select = (id: string) => navigate({ search: id === prod?.id ? {} : { env: id }, replace: true })
  const [view, setView] = React.useState<'jobs' | 'runs' | 'docs'>('jobs')
  return (
    <>
      {shown.length > 1 && <EnvTabs envs={shown} current={env?.id} onSelect={select} actions={canWrite && <Button size="sm" variant="primary" onClick={() => setCreating(true)}><Plus />{t.cron.add}</Button>} />}
      {!canWrite && <Callout>{t.cron.viewerHint}</Callout>}
      {env?.kind === 'preview' && <Callout>{t.cron.previewNote}</Callout>}
      <CapabilityViews value={view} onChange={setView} label={t.capPage.cron.title} options={[
        { value: 'jobs', label: t.capabilityViews.jobs },
        { value: 'runs', label: t.cron.history },
        { value: 'docs', label: t.capabilityViews.documentation },
      ]}>
        {view === 'jobs' && env && <JobsCard key={env.id} org={org} project={project} env={env} canWrite={canWrite} />}
        {view === 'runs' && env && <CronHistory key={env.id} org={org} project={project} env={env} canWrite={canWrite} />}
        {view === 'docs' && <FilesCard />}
      </CapabilityViews>
      {creating && <JobDialog org={org} project={project} environment={env?.id} onClose={() => setCreating(false)} />}
    </>
  )
}

/** The history endpoint is job-scoped; pick a real job before loading its runs. */
function CronHistory({ org, project, env, canWrite }: { org: string; project: string; env: Environment; canWrite: boolean }) {
  const t = useT()
  const jobs = useQuery({ queryKey: qk.cronJobs(org, project, env.id), queryFn: () => api.cronJobs(org, project, env.id), retry: false })
  const [jobID, setJobID] = React.useState('')
  const job = jobs.data?.items.find((item) => item.id === jobID) ?? jobs.data?.items[0]
  if (jobs.isError) return <ErrorState error={jobs.error} onRetry={() => jobs.refetch()} />
  if (jobs.isPending) return <TableSkeleton rows={4} />
  return <div className="flex min-w-0 flex-col gap-4">
    {job ? <>
      <NativeSelect aria-label={t.cron.history} value={job.id} onChange={(event) => setJobID(event.target.value)} className="max-w-md">
        {jobs.data?.items.map((item) => <option key={item.id} value={item.id}>{item.name}</option>)}
      </NativeSelect>
      <RunsDialog key={job.id} org={org} project={project} env={env} job={job} canWrite={canWrite} onClose={() => {}} inline />
    </> : <EmptyState icon={History} title={t.cron.runs.empty} />}
  </div>
}

function JobsCard({ org, project, env, canWrite }: { org: string; project: string; env: Environment; canWrite: boolean }) {
  const t = useT()
  const qc = useQueryClient()
  const jobs = useQuery({
    queryKey: qk.cronJobs(org, project, env.id),
    queryFn: () => api.cronJobs(org, project, env.id),
    retry: false,
    // Follow runs in progress, and the "next run" times, without hammering the panel.
    refetchInterval: (query) => (query.state.data?.items.some((j) => runActive(j.last_run?.status)) ? 3_000 : 30_000),
  })
  React.useEffect(() => {
    if (jobs.error instanceof ApiError && jobs.error.code === 'capability_disabled') void qc.invalidateQueries({ queryKey: qk.capabilities(org, project) })
  }, [jobs.error, qc, org, project])
  if (jobs.isError) return <ErrorState error={jobs.error} onRetry={() => jobs.refetch()} />
  const items = jobs.data?.items ?? []
  return (
    <Card data-testid="cron-jobs">
      {jobs.isPending ? (
        <TableSkeleton rows={4} cols={5} />
      ) : items.length === 0 ? (
        env.kind === 'preview' ? (
          <EmptyState icon={CalendarClock} title={t.cron.emptyPreview} body={t.cron.emptyPreviewHint} />
        ) : (
          <EmptyState icon={CalendarClock} title={t.cron.empty} body={t.cron.emptyHint} />
        )
      ) : (
        <JobsTable org={org} project={project} env={env} jobs={items} canWrite={canWrite} />
      )}
    </Card>
  )
}

const col = columnHelper<CronJob>()

function SourceBadge({ job }: { job: CronJob }) {
  const t = useT()
  if (!fileJob(job)) return null
  return (
    <Badge tone="outline" className="font-normal" title={t.cron.fileReadOnly(job.source)}>
      <FileCode2 />
      {t.cron.fromFile(job.source)}
    </Badge>
  )
}

function TargetView({ job, compact }: { job: CronJob; compact?: boolean }) {
  const tg = job.target
  if (tg.kind === 'http')
    return (
      <span className="flex min-w-0 items-center gap-1.5">
        <Badge tone="accent" className="font-mono">
          {tg.method}
        </Badge>
        <span className="truncate font-mono text-sm text-title" title={tg.path}>
          {tg.path}
        </span>
      </span>
    )
  const max = compact ? 2 : 4
  const args = tg.command.slice(0, max)
  return (
    <span className="flex min-w-0 flex-wrap items-center gap-1" title={JSON.stringify(tg.command)}>
      {args.map((a, i) => (
        <Chip key={i} mono className="max-w-[12rem] truncate">
          <InlineCode code={shellQuote(a)} language="bash" className="truncate" />
        </Chip>
      ))}
      {tg.command.length > max && <span className="font-mono text-xs text-description">…</span>}
    </span>
  )
}

function ScheduleView({ job }: { job: CronJob }) {
  const t = useT()
  const lang = useLang()
  return (
    <div className="flex min-w-0 flex-col">
      <span className="truncate text-sm text-title" title={job.schedule}>
        {describe(t, job.schedule)}
      </span>
      <span className="truncate font-desc text-xs text-description">
        {job.paused_reason ? (
          <span className="text-warning-fg">{t.cron.paused[job.paused_reason]}</span>
        ) : job.next_run_at ? (
          <>
            <code className="font-mono">{job.schedule}</code> · {t.cron.nextIn(relTime(lang, job.next_run_at))}
          </>
        ) : (
          <code className="font-mono">{job.schedule}</code>
        )}
      </span>
    </div>
  )
}

function LastRun({ job }: { job: CronJob }) {
  const t = useT()
  const lang = useLang()
  const r = job.last_run
  if (!r) return <span className="whitespace-nowrap font-desc text-sm text-helper">{t.cron.never}</span>
  const d = runDuration(r)
  return (
    <div className="flex flex-col items-start gap-0.5">
      <RunBadge run={r} />
      <span className="whitespace-nowrap font-desc text-xs tabular-nums text-description">
        {relTime(lang, r.started_at || r.scheduled_at)}
        {d !== undefined && !runActive(r.status) && ` · ${durText(t, d)}`}
      </span>
    </div>
  )
}

function JobsTable({
  org,
  project,
  env,
  jobs,
  canWrite,
  readOnly,
}: {
  org: string
  project: string
  env: Environment
  jobs: CronJob[]
  canWrite: boolean
  readOnly?: boolean
}) {
  const t = useT()
  const qc = useQueryClient()
  const [editing, setEditing] = React.useState<CronJob>()
  const [deleting, setDeleting] = React.useState<CronJob>()
  const [history, setHistory] = React.useState<{ job: CronJob; run?: string }>()
  const run = useRunNow(org, project, env, (job, r) => setHistory({ job, run: r.id }))
  const del = useMutation({
    mutationFn: (job: CronJob) => api.deleteCronJob(org, project, job.id),
    onSuccess: () => {
      setDeleting(undefined)
      toast(t.cron.deleted)
      void qc.invalidateQueries({ queryKey: qk.cron(org, project) })
    },
    onError: (e) => {
      setDeleting(undefined)
      toastError(t, e)
    },
  })
  const write = canWrite && !readOnly
  const columns = React.useMemo(
    () => [
      col.accessor('name', {
        header: t.cron.columns.name,
        cell: (c) => {
          const j = c.row.original
          return (
            <div className="flex min-w-0 flex-col gap-0.5">
              <span className="flex min-w-0 flex-wrap items-center gap-1.5">
                <span className={cn('truncate font-mono text-sm font-medium text-title', !j.enabled && 'text-description line-through')}>{j.name}</span>
                <SourceBadge job={j} />
                {!j.enabled && <Badge tone="outline">{t.cron.paused.disabled}</Badge>}
                {j.previews && env.kind === 'production' && (
                  <Badge tone="outline" className="font-normal max-sm:hidden">
                    {t.cron.dialog.previews}
                  </Badge>
                )}
              </span>
              {/* Phones hide the service and schedule columns: say them here. */}
              <span className="truncate font-desc text-xs text-description sm:hidden">
                {j.service_name} · {describe(t, j.schedule)}
              </span>
              {j.paused_reason && j.paused_reason !== 'disabled' && (
                <span className="font-desc text-xs text-warning-fg sm:hidden">{t.cron.paused[j.paused_reason]}</span>
              )}
            </div>
          )
        },
      }),
      col.accessor('service_name', {
        header: t.cron.columns.service,
        cell: (c) => <span className="whitespace-nowrap text-sm text-subtitle">{c.getValue()}</span>,
      }),
      col.accessor('schedule', { header: t.cron.columns.schedule, cell: (c) => <ScheduleView job={c.row.original} /> }),
      col.display({ id: 'target', header: t.cron.columns.target, cell: (c) => <TargetView job={c.row.original} compact /> }),
      col.display({ id: 'last', header: t.cron.columns.lastRun, cell: (c) => <LastRun job={c.row.original} /> }),
      col.display({
        id: 'actions',
        header: () => <span className="sr-only">{t.cron.actions}</span>,
        cell: (c) => {
          const j = c.row.original
          return (
            <div className="flex justify-end gap-0.5" onClick={(e) => e.stopPropagation()}>
              {write && (
                <Button
                  size="icon-sm"
                  variant="ghost"
                  aria-label={`${t.cron.runNow} ${j.name}`}
                  title={t.cron.runNow}
                  loading={run.isPending && run.variables?.id === j.id}
                  disabled={!!j.paused_reason && j.paused_reason !== 'disabled'}
                  onClick={() => run.mutate(j)}
                >
                  <Play />
                </Button>
              )}
              <Menu>
                <MenuTrigger asChild>
                  <Button size="icon-sm" variant="ghost" aria-label={`${t.cron.actions} ${j.name}`}>
                    <MoreHorizontal />
                  </Button>
                </MenuTrigger>
                <MenuContent align="end">
                  <MenuItem onSelect={() => setHistory({ job: j })}>
                    <History />
                    {t.cron.history}
                  </MenuItem>
                  {write && !fileJob(j) && (
                    <>
                      <MenuItem onSelect={() => setEditing(j)}>
                        <Pencil />
                        {t.cron.edit}
                      </MenuItem>
                      <MenuSeparator />
                      <MenuItem className="text-danger-fg [&_svg]:!text-danger-fg" onSelect={() => setDeleting(j)}>
                        <Trash2 />
                        {t.cron.delete}
                      </MenuItem>
                    </>
                  )}
                </MenuContent>
              </Menu>
            </div>
          )
        },
      }),
    ],
    [t, write, env.kind, run],
  )
  return (
    <>
      <DataTable
        columns={columns}
        data={jobs}
        getRowId={(j) => j.id}
        onRowClick={(j) => setHistory({ job: j })}
        meta={{
          name: { className: 'w-full max-w-0 sm:max-w-none sm:w-auto' },
          service_name: { hideOnMobile: true },
          schedule: { hideOnMobile: true, className: 'max-w-[16rem]' },
          target: { hideOnMobile: true, className: 'max-w-[16rem]' },
          last: { className: 'w-0' },
          actions: { className: 'w-0' },
        }}
      />
      {editing && <JobDialog org={org} project={project} job={editing} onClose={() => setEditing(undefined)} />}
      {history && (
        <RunsDialog
          org={org}
          project={project}
          env={env}
          job={jobs.find((j) => j.id === history.job.id) ?? history.job}
          initialRun={history.run}
          canWrite={write}
          onClose={() => setHistory(undefined)}
        />
      )}
      <ConfirmDialog
        open={!!deleting}
        onOpenChange={(v) => !v && setDeleting(undefined)}
        title={deleting ? t.cron.deleteTitle(deleting.name) : ''}
        body={t.cron.deleteBody}
        confirmLabel={t.common.delete}
        danger
        loading={del.isPending}
        onConfirm={() => deleting && del.mutate(deleting)}
      />
    </>
  )
}

function useRunNow(org: string, project: string, env: Environment, onStarted?: (job: CronJob, run: CronRun) => void) {
  const t = useT()
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (job: CronJob) => api.runCronJob(org, project, job.id, env.id),
    onSuccess: (r, job) => {
      toast(t.cron.runStarted(job.name))
      void qc.invalidateQueries({ queryKey: qk.cron(org, project) })
      onStarted?.(job, r)
    },
    onError: (e) => toastError(t, e),
  })
}

// ---------- create / edit ----------

type FieldKey = 'service' | 'name' | 'schedule' | 'kind' | 'command' | 'method' | 'path' | 'timeout' | 'form'

function fieldOf(apiField?: string): FieldKey {
  if (!apiField) return 'form'
  if (apiField === 'service_id') return 'service'
  if (apiField === 'name') return 'name'
  if (apiField === 'schedule' || apiField === 'expr') return 'schedule'
  if (apiField === 'target.kind' || apiField === 'target') return 'kind'
  if (apiField.startsWith('target.command')) return 'command'
  if (apiField === 'target.method') return 'method'
  if (apiField === 'target.path') return 'path'
  if (apiField.startsWith('timeout')) return 'timeout'
  return 'form'
}

const NAME_RE = /^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$/

function hasVolumesStateful(s?: Pick<ServiceWithStatus, 'stateful' | 'volumes'>) {
  return !!s?.stateful && (s.volumes?.length ?? 0) > 0
}

function JobDialog({ org, project, job, environment, onClose }: { org: string; project: string; environment?: string; job?: CronJob; onClose: () => void }) {
  const t = useT()
  const lang = useLang()
  const qc = useQueryClient()
  const services = useQuery(q.services(org, project))
  const list = (services.data?.items ?? []).filter((s) => !(s as { platform?: string }).platform)
  const [serviceId, setServiceId] = React.useState(job?.service_id ?? '')
  React.useEffect(() => {
    if (!serviceId && list.length === 1) setServiceId(list[0]!.id)
  }, [serviceId, list])
  const svc = list.find((s) => s.id === serviceId)
  const [name, setName] = React.useState(job?.name ?? '')
  const [schedule, setSchedule] = React.useState(job?.schedule ?? '0 3 * * *')
  const [kind, setKind] = React.useState<CronTargetKind>(job?.target.kind ?? (hasVolumesStateful(svc) ? 'http' : 'command'))
  const [command, setCommand] = React.useState<string[]>(job?.target.kind === 'command' ? job.target.command : [''])
  const [method, setMethod] = React.useState<CronHttpMethod>(job?.target.kind === 'http' ? job.target.method : 'POST')
  const [path, setPath] = React.useState(job?.target.kind === 'http' ? job.target.path : '/')
  const [timeout, setTimeoutText] = React.useState(job ? fmtTimeout(job.timeout_seconds) : '')
  const previews = job?.previews ?? environment === 'preview'
  const [enabled, setEnabled] = React.useState(job?.enabled ?? true)
  const [errors, setErrors] = React.useState<Partial<Record<FieldKey, string>>>({})
  const limits = TIMEOUT_LIMITS[kind]

  // Debounced preview of the next runs, from the API (the authority on the syntax).
  const [debounced, setDebounced] = React.useState(schedule)
  React.useEffect(() => {
    const id = setTimeout(() => setDebounced(schedule), 300)
    return () => clearTimeout(id)
  }, [schedule])
  const localErr = validSchedule(debounced)
  const preview = useQuery({
    queryKey: [...qk.cron(org, project), 'schedule', debounced],
    queryFn: () => api.cronSchedule(org, project, debounced.trim(), 5),
    enabled: !localErr && debounced.trim() !== '',
    retry: false,
    staleTime: 30_000,
  })
  const scheduleErr =
    errors.schedule ?? (debounced.trim() && localErr ? localErr : preview.error instanceof ApiError && preview.error.status === 422 ? preview.error.message : undefined)

  const save = useMutation({
    mutationFn: (body: CronJobInput) => {
      if (!job) return api.createCronJob(org, project, { ...body, environment_id: environment })
      const { service_id: _s, ...rest } = body
      return api.updateCronJob(org, project, job.id, rest)
    },
    onSuccess: () => {
      toast(job ? t.cron.saved : t.cron.created)
      void qc.invalidateQueries({ queryKey: qk.cron(org, project) })
      onClose()
    },
    onError: (e) => {
      if (e instanceof ApiError && (e.code === 'invalid' || e.status === 422)) {
        const f = fieldOf(e.field)
        setErrors({ [f]: f === 'form' ? errorText(t, e) : e.message })
      } else setErrors({ form: errorText(t, e) })
    },
  })

  const submit = () => {
    const errs: Partial<Record<FieldKey, string>> = {}
    if (!serviceId) errs.service = t.cron.dialog.serviceRequired
    const n = name.trim()
    if (!n) errs.name = t.cron.dialog.nameRequired
    else if (!NAME_RE.test(n)) errs.name = t.cron.dialog.nameInvalid
    const se = validSchedule(schedule)
    if (se) errs.schedule = se
    let secs: number | undefined
    if (timeout.trim()) {
      secs = parseTimeout(timeout)
      if (secs === undefined || secs < 1 || secs > limits.max) errs.timeout = t.cron.dialog.timeoutInvalid(fmtTimeout(limits.max))
    }
    const argv = command.filter((a, i) => i === 0 || a !== '')
    if (kind === 'command' && !argv[0]?.trim()) errs.command = t.cron.dialog.commandRequired
    if (kind === 'http' && (!path.startsWith('/') || /\s/.test(path))) errs.path = t.cron.dialog.pathInvalid
    setErrors(errs)
    if (Object.keys(errs).length) return
    save.mutate({
      service_id: serviceId,
      name: n,
      schedule: schedule.trim(),
      target: kind === 'command' ? { kind, command: argv } : { kind, method, path },
      timeout_seconds: secs ?? (job && job.target.kind === kind ? job.timeout_seconds : limits.def),
      previews,
      enabled,
    })
  }

  const err = (f: FieldKey) => errors[f]
  const presetIds = SCHEDULE_PRESETS
  return (
    <Dialog open onOpenChange={(v) => !v && onClose()}>
      <DialogContent
        title={job ? t.cron.dialog.editTitle(job.name) : t.cron.dialog.createTitle}
        className="sm:max-w-[640px]"
        footer={
          <>
            <Button onClick={onClose}>{t.common.cancel}</Button>
            <Button variant="primary" loading={save.isPending} onClick={submit} disabled={!list.length && !job}>
              {job ? t.common.save : t.common.create}
            </Button>
          </>
        }
      >
        {services.isError ? (
          <ErrorState error={services.error} onRetry={() => services.refetch()} />
        ) : !services.data ? (
          <div className="flex flex-col gap-3">
            <Skeleton className="h-4 w-24" />
            <Skeleton className="h-10 w-full rounded-full" />
            <Skeleton className="h-24 w-full rounded-lg" />
          </div>
        ) : !list.length ? (
          <Callout tone="warn">{t.cron.dialog.noServices}</Callout>
        ) : (
          <form
            className="flex flex-col gap-4"
            onSubmit={(e) => {
              e.preventDefault()
              submit()
            }}
            data-testid="cron-job-form"
          >
            <div className="grid gap-4 sm:grid-cols-2">
              <Field label={t.cron.dialog.service} htmlFor="cron-service" error={err('service')}>
                <NativeSelect
                  id="cron-service"
                  value={serviceId}
                  disabled={!!job}
                  onChange={(e) => {
                    setServiceId(e.target.value)
                    const s = list.find((x) => x.id === e.target.value)
                    if (hasVolumesStateful(s) && kind === 'command' && !job) setKind('http')
                  }}
                  aria-invalid={!!err('service') || undefined}
                >
                  <option value="" disabled>
                    {t.cron.dialog.servicePick}
                  </option>
                  {list.map((s) => (
                    <option key={s.id} value={s.id}>
                      {s.name}
                    </option>
                  ))}
                </NativeSelect>
              </Field>
              <Field label={t.cron.dialog.name} htmlFor="cron-name" hint={t.cron.dialog.nameHint} error={err('name')}>
                <Input
                  id="cron-name"
                  value={name}
                  onChange={(e) => setName(e.target.value)}
                  className="font-mono text-sm"
                  autoComplete="off"
                  spellCheck={false}
                  placeholder="cleanup"
                  aria-invalid={!!err('name') || undefined}
                />
              </Field>
            </div>

            <div className="flex flex-col gap-1.5">
              <label htmlFor="cron-schedule" className="text-base font-medium text-title">
                {t.cron.dialog.schedule}
              </label>
              <div className="flex flex-wrap gap-1.5" role="group" aria-label={t.cron.dialog.presetsLabel}>
                {presetIds.map((p) => (
                  <button
                    key={p.id}
                    type="button"
                    onClick={() => {
                      setSchedule(p.expr)
                      setErrors((x) => ({ ...x, schedule: undefined }))
                    }}
                    aria-pressed={schedule.trim() === p.expr}
                    className={cn(
                      'h-7 rounded-full border px-2.5 text-sm transition-colors',
                      schedule.trim() === p.expr ? 'border-focus bg-fill-weak text-title' : 'border-border-light text-description hover:text-title',
                    )}
                  >
                    {t.cron.dialog.presets[p.id]}
                  </button>
                ))}
              </div>
              <Input
                id="cron-schedule"
                value={schedule}
                onChange={(e) => {
                  setSchedule(e.target.value)
                  setErrors((x) => ({ ...x, schedule: undefined }))
                }}
                className="font-mono text-sm"
                autoComplete="off"
                spellCheck={false}
                aria-invalid={!!scheduleErr || undefined}
                aria-describedby="cron-schedule-help"
              />
              <div id="cron-schedule-help" className="font-desc text-xs">
                {scheduleErr ? (
                  <p className="text-danger-fg" role="alert">
                    {scheduleErr}
                  </p>
                ) : (
                  <p className="text-description">
                    <span className="font-medium text-subtitle">{describe(t, schedule)}</span> · {t.cron.dialog.scheduleHint}
                  </p>
                )}
              </div>
              {!scheduleErr && (
                <div className="rounded-lg bg-fill-weak px-3.5 py-2.5" data-testid="cron-next-runs">
                  <div className="mb-1 font-desc text-xs font-medium text-subtitle">{t.cron.dialog.nextRuns}</div>
                  {preview.isFetching && !preview.data ? (
                    <span className="flex items-center gap-2 font-desc text-xs text-description">
                      <Spinner /> {t.cron.dialog.checking}
                    </span>
                  ) : (
                    <ol className="flex flex-col gap-0.5">
                      {(preview.data?.next ?? []).map((n) => (
                        <li key={n} className="flex flex-wrap items-baseline justify-between gap-x-3 font-mono text-xs text-title">
                          <span>{n.slice(0, 16).replace('T', ' ')}</span>
                          <span className="font-desc text-description">{t.cron.dialog.nextRunsLocal(fmtDateTime(lang, n))}</span>
                        </li>
                      ))}
                    </ol>
                  )}
                </div>
              )}
            </div>

            <div className="flex flex-col gap-2">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <span className="text-base font-medium text-title">{t.cron.dialog.target}</span>
                <Segmented<CronTargetKind>
                  size="sm"
                  value={kind}
                  onChange={(k) => {
                    setKind(k)
                    setErrors((x) => ({ ...x, kind: undefined }))
                  }}
                  options={[
                    { value: 'command', label: t.cron.dialog.kindCommand },
                    { value: 'http', label: t.cron.dialog.kindHttp },
                  ]}
                />
              </div>
              {kind === 'command' && hasVolumesStateful(svc) && <Callout tone="warn">{t.cron.dialog.statefulHint}</Callout>}
              {err('kind') && (
                <Callout tone="danger" className="text-sm">
                  {err('kind')}
                </Callout>
              )}
              {kind === 'command' ? (
                <>
                  <p className="font-desc text-sm text-description">{t.cron.dialog.commandHint}</p>
                  <CommandEditor id="cron-command" value={command} onChange={setCommand} />
                  {err('command') && (
                    <p className="font-desc text-xs text-danger-fg" role="alert">
                      {err('command')}
                    </p>
                  )}
                </>
              ) : (
                <>
                  <div className="flex gap-2">
                    <Segmented<CronHttpMethod>
                      size="sm"
                      value={method}
                      onChange={setMethod}
                      options={[
                        { value: 'POST', label: 'POST' },
                        { value: 'GET', label: 'GET' },
                      ]}
                      className="h-10"
                    />
                    <Input
                      id="cron-path"
                      aria-label={t.cron.dialog.path}
                      value={path}
                      onChange={(e) => setPath(e.target.value)}
                      className="font-mono text-sm"
                      spellCheck={false}
                      autoComplete="off"
                      placeholder="/api/cron/digest"
                      aria-invalid={!!err('path') || undefined}
                    />
                  </div>
                  {err('path') || err('method') ? (
                    <p className="font-desc text-xs text-danger-fg" role="alert">
                      {err('path') ?? err('method')}
                    </p>
                  ) : (
                    <p className="font-desc text-xs text-description">{t.cron.dialog.pathHint}</p>
                  )}
                </>
              )}
            </div>

            <Field label={t.cron.dialog.timeout} htmlFor="cron-timeout" hint={t.cron.dialog.timeoutHint(fmtTimeout(limits.max))} error={err('timeout')}>
              <Input
                id="cron-timeout"
                value={timeout}
                onChange={(e) => setTimeoutText(e.target.value)}
                placeholder={fmtTimeout(limits.def)}
                className="w-40 font-mono text-sm"
                autoComplete="off"
                aria-invalid={!!err('timeout') || undefined}
              />
            </Field>

            <div className="flex flex-col divide-y divide-border-light rounded-lg bg-fill-weak">
              <SwitchLine id="cron-enabled" label={t.cron.dialog.enabled} hint={t.cron.dialog.enabledHint} checked={enabled} onChange={setEnabled} />
            </div>
            {err('form') && <Callout tone="danger">{err('form')}</Callout>}
            <button type="submit" hidden />
          </form>
        )}
      </DialogContent>
    </Dialog>
  )
}

function SwitchLine({ id, label, hint, checked, onChange }: { id: string; label: string; hint: string; checked: boolean; onChange: (v: boolean) => void }) {
  return (
    <div className="flex items-start gap-3 px-3.5 py-3">
      <div className="min-w-0 flex-1">
        <label htmlFor={id} className="text-base font-medium text-title">
          {label}
        </label>
        <p className="font-desc text-sm text-description">{hint}</p>
      </div>
      <Switch id={id} aria-label={label} checked={checked} onCheckedChange={onChange} className="mt-1 shrink-0" />
    </div>
  )
}

// ---------- runs ----------

function RunsContainer({ inline, onClose, title, description, footer, children, className }: {
  inline: boolean; onClose: () => void; title: React.ReactNode; description: React.ReactNode; footer: React.ReactNode; children: React.ReactNode; className: string
}) {
  if (inline) return <Card><CardHeader className={SEC_HEAD} title={title} description={description} /><CardBody className={`${SEC_BODY} min-w-0`}>{children}</CardBody><CardFooter className={`${SEC_FOOT} justify-end`}>{footer}</CardFooter></Card>
  return <Dialog open onOpenChange={(open) => !open && onClose()}><DialogContent title={title} description={description} footer={footer} className={className}>{children}</DialogContent></Dialog>
}

function RunsDialog({
  org,
  project,
  env,
  job,
  initialRun,
  inline = false,
  canWrite,
  onClose,
}: {
  org: string
  project: string
  env: Environment
  job: CronJob
  initialRun?: string
  inline?: boolean
  canWrite: boolean
  onClose: () => void
}) {
  const t = useT()
  const lang = useLang()
  const qc = useQueryClient()
  const userName = useUserName(org)
  const runs = useQuery({
    queryKey: qk.cronRuns(org, project, job.id, env.id),
    queryFn: () => api.cronRuns(org, project, job.id, env.id, 50),
    refetchInterval: (query) => (query.state.data?.items.some((r) => runActive(r.status)) ? 2_000 : 15_000),
  })
  const items = runs.data?.items ?? []
  const [selected, setSelected] = React.useState<string | undefined>(initialRun)
  const current = items.find((r) => r.id === selected) ?? items[0]
  const runNow = useRunNow(org, project, env, (_j, r) => setSelected(r.id))
  const cancel = useMutation({
    mutationFn: (r: CronRun) => api.cancelCronRun(org, project, r.id),
    onSuccess: () => {
      toast(t.cron.runCancelled)
      void qc.invalidateQueries({ queryKey: qk.cron(org, project) })
    },
    onError: (e) => toastError(t, e),
  })
  const file = fileJob(job)
  return (
    <RunsContainer inline={inline} onClose={onClose}
        title={t.cron.runs.title(job.name)}
        description={
          <span className="flex flex-wrap items-center gap-x-2 gap-y-1">
            <span>{job.service_name}</span>
            <span aria-hidden>·</span>
            <span>{describe(t, job.schedule)}</span>
            <SourceBadge job={job} />
          </span>
        }
        className="sm:top-[6vh] sm:max-h-[88vh] sm:max-w-[920px]"
        footer={
          <>
            {current && runActive(current.status) && canWrite && (
              <Button variant="danger" loading={cancel.isPending} onClick={() => cancel.mutate(current)}>
                <Square />
                {t.cron.cancelRun}
              </Button>
            )}
            {canWrite && (
              <Button variant="primary" loading={runNow.isPending} onClick={() => runNow.mutate(job)}>
                <Play />
                {t.cron.runNow}
              </Button>
            )}
          </>
        }
      >
        <div className="flex flex-col gap-3" data-testid="cron-runs">
          <div className="flex min-w-0 flex-wrap items-center gap-2">
            <TargetView job={job} />
          </div>
          {file && <Callout>{t.cron.fileReadOnly(job.source)}</Callout>}
          {job.paused_reason && job.paused_reason !== 'disabled' && (
            <Callout tone="warn" title={t.cron.pausedTitle}>
              {t.cron.paused[job.paused_reason]}
            </Callout>
          )}
          {runs.isError ? (
            <ErrorState error={runs.error} onRetry={() => runs.refetch()} />
          ) : runs.isPending ? (
            <Skeleton className="h-40 w-full rounded-lg" />
          ) : items.length === 0 ? (
            <p className="rounded-lg border border-dashed border-border px-4 py-8 text-center font-desc text-base text-description">{t.cron.runs.empty}</p>
          ) : (
            <div className="grid min-w-0 grid-cols-[repeat(auto-fit,minmax(min(100%,24rem),1fr))] gap-4">
              <ul className="flex max-h-[11rem] min-w-0 flex-col gap-1 overflow-y-auto scrollbar-thin md:max-h-[26rem]" aria-label={t.cron.history}>
                {items.map((r) => {
                  const d = runDuration(r)
                  const active = r.id === current?.id
                  return (
                    <li key={r.id}>
                      <button
                        type="button"
                        onClick={() => setSelected(r.id)}
                        aria-current={active || undefined}
                        data-testid="cron-run-item"
                        className={cn(
                          'flex w-full min-w-0 flex-col gap-1 rounded-md border px-2.5 py-2 text-left transition-colors',
                          active ? 'border-focus bg-fill-weak' : 'border-border-light hover:bg-fill-weak',
                        )}
                      >
                        <span className="flex w-full items-center justify-between gap-2">
                          <RunBadge run={r} />
                          <span className="font-desc text-xs text-description">{t.cron.trigger[r.trigger]}</span>
                        </span>
                        <span className="flex w-full items-center justify-between gap-2 font-desc text-xs tabular-nums text-description">
                          <span className="truncate">{fmtDateTime(lang, r.started_at || r.scheduled_at)}</span>
                          <span className="shrink-0">{d !== undefined ? durText(t, d) : ''}</span>
                        </span>
                      </button>
                    </li>
                  )
                })}
              </ul>
              {current && <RunDetail org={org} project={project} run={current} lang={lang} userName={userName} />}
            </div>
          )}
          <p className="font-desc text-xs text-helper">{t.cron.runs.kept}</p>
        </div>
    </RunsContainer>
  )
}

function RunDetail({ org, project, run, lang, userName }: { org: string; project: string; run: CronRun; lang: Lang; userName: (id?: string) => string }) {
  const t = useT()
  const active = runActive(run.status)
  const log = useQuery({
    // The status is part of the key: the log is fetched once more when the run ends.
    queryKey: [...qk.cronRun(org, project, run.id), 'log', run.status],
    queryFn: () => api.cronRunLog(org, project, run.id),
    enabled: run.status !== 'skipped' && !run.logs_pruned,
    refetchInterval: active ? 2_000 : false,
    placeholderData: (prev) => prev,
    retry: false,
  })
  const d = runDuration(run)
  const result = runResult(t, run)
  return (
    <div className="flex min-w-0 flex-col gap-2" data-testid="cron-run-detail">
      <dl className="grid min-w-0 grid-cols-[repeat(auto-fit,minmax(min(100%,12rem),1fr))] gap-x-4 gap-y-3 rounded-lg bg-fill-weak px-4 py-3">
        <Fact label={t.cron.runs.scheduled}>{fmtDateTime(lang, run.scheduled_at)}</Fact>
        <Fact label={t.cron.runs.started}>{fmtDateTime(lang, run.started_at)}</Fact>
        <Fact label={t.cron.runs.duration}>{d !== undefined ? durText(t, d) : '—'}</Fact>
        <Fact label={t.cron.runs.result}>
          <span className="flex flex-wrap items-center gap-1.5">
            <RunBadge run={run} />
            {result && <span className="font-mono text-xs">{result}</span>}
          </span>
        </Fact>
      </dl>
      {(run.node_id || run.triggered_by) && (
        <p className="font-desc text-xs text-description">
          {[t.cron.trigger[run.trigger], run.triggered_by && t.cron.runs.by(userName(run.triggered_by)), run.node_id && t.cron.runs.node(run.node_id)].filter(Boolean).join(' · ')}
        </p>
      )}
      {run.error && (
        <Callout tone={run.status === 'cancelled' || run.status === 'result_unknown' || run.status === 'recovering' ? 'warn' : 'danger'} className="text-sm">
          <span className="whitespace-pre-wrap font-mono text-xs [overflow-wrap:anywhere]">{run.error}</span>
        </Callout>
      )}
      {run.status === 'recovering' && <Callout>{t.cron.runs.recoveringNote}</Callout>}
      {run.status === 'result_unknown' && <Callout tone="warn">{t.cron.runs.unknownNote}</Callout>}
      {run.status === 'skipped' ? (
        <Callout>{t.cron.runs.skippedNote}</Callout>
      ) : run.logs_pruned ? (
        <Callout>{t.cron.runs.logPruned}</Callout>
      ) : log.isError ? (
        <ErrorState error={log.error} onRetry={() => log.refetch()} />
      ) : (
        <TerminalLog
          text={log.data ?? ''}
          follow={active}
          className="h-72 md:h-80"
          emptyText={log.isPending || active ? t.cron.runs.logWaiting : t.cron.runs.logEmpty}
        />
      )}
    </div>
  )
}

function Fact({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <div className="flex min-w-0 flex-col gap-0.5">
      <dt className="font-desc text-xs text-description">{label}</dt>
      <dd className="min-w-0 truncate font-desc text-sm text-title">{children}</dd>
    </div>
  )
}

// ---------- berth.json / vercel.json ----------

type Snippet = 'berth' | 'vercel' | 'signature'

function FilesCard() {
  const t = useT()
  const [which, setWhich] = React.useState<Snippet>('berth')
  const code = which === 'berth' ? BERTH_JSON_EXAMPLE : which === 'vercel' ? VERCEL_JSON_EXAMPLE : SIGNATURE_EXAMPLE
  return (
    <Card data-testid="cron-files">
      <CardHeader
        className={SEC_HEAD}
        icon={<FileCode2 />}
        title={t.cron.filesTitle}
        description={t.cron.filesBody}
        actions={
          <Button size="sm" variant="outline" asChild>
            <a href={CRON_DOCS_URL} target="_blank" rel="noreferrer">
              <BookOpen />
              {t.cron.docs}
            </a>
          </Button>
        }
      />
      <CardBody className={`${SEC_BODY} flex flex-col gap-3`}>
        <CodeBlock
          code={code}
          language={which === 'signature' ? 'javascript' : 'json'}
          testId="cron-snippet"
          note={which === 'signature' && <p className="px-3.5 pb-1.5 font-desc text-sm text-description">{t.cron.signatureBody}</p>}
          tabs={
              <Segmented<Snippet>
                size="sm"
                value={which}
                onChange={setWhich}
                options={[
                  { value: 'berth', label: 'berth.json' },
                  { value: 'vercel', label: 'vercel.json' },
                  { value: 'signature', label: t.cron.signatureTitle },
                ]}
                className="border-transparent bg-transparent"
              />
          }
        />
        <ul className="flex flex-col gap-1 font-desc text-sm text-description">
          <li>{t.cron.predeployNote}</li>
          <li>{t.cron.vercelNote}</li>
        </ul>
      </CardBody>
    </Card>
  )
}

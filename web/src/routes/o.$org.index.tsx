import * as React from 'react'
import { Link, createFileRoute, useNavigate } from '@tanstack/react-router'
import { useMutation, useQueries, useQueryClient, useSuspenseQuery } from '@tanstack/react-query'
import { ChevronDown, Clock, FileUp, FolderKanban, FolderPlus, GitPullRequest, Search, Server, ShieldCheck, UserPlus } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk, serviceStatusFor } from '@/lib/queries'
import type { Project, ServiceWithStatus } from '@/lib/types'
import { envStatusKey } from '@/lib/release'
import { servingAfterFailedDeploy } from '@/lib/release-state'
import { useLang, useT, errorText, relTime } from '@/i18n'
import { formatDemoRemaining, useDemoNow, useDemoText } from '@/i18n/demo'
import { useTransferText } from '@/i18n/transfer'
import { can, useMe, useOrgRole } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { Dot, PageHeader, statusTone } from '@/components/common'
import { SourceIcon, SourceLine } from '@/components/source'
import { visibleEnvs } from '@/components/preview'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Field, IconInput, Input } from '@/components/ui/input'
import { Menu, MenuContent, MenuItem, MenuSeparator, MenuTrigger } from '@/components/ui/menu'
import { EmptyState, Skeleton } from '@/components/ui/feedback'

export const Route = createFileRoute('/o/$org/')({
  loader: ({ context, params }) => context.queryClient.ensureQueryData(q.projects(params.org)),
  ...pageDefaults,
  component: ProjectsPage,
})

function ProjectsPage() {
  const t = useT()
  const x = useTransferText()
  const { org } = Route.useParams()
  const role = useOrgRole(org)
  const me = useMe()
  const navigate = useNavigate()
  const { data } = useSuspenseQuery(q.projects(org))
  const [open, setOpen] = React.useState(false)
  const [filter, setFilter] = React.useState('')
  const needle = filter.trim().toLowerCase()
  const shown = needle ? data.items.filter((p) => p.name.toLowerCase().includes(needle)) : data.items
  const canWrite = can(role, 'member')
  const newBtn = canWrite && (
    <>
      <Button variant="primary" onClick={() => setOpen(true)}>
        <FolderPlus />
        {t.projects.new}
      </Button>
      <Button onClick={() => navigate({ to: '/o/$org/import', params: { org } })}>
        <FileUp />
        {x.importNav}
      </Button>
    </>
  )
  const addNew = canWrite && (
    <Menu>
      <MenuTrigger asChild>
        <Button variant="primary" className="pr-3">
          {t.nav.addNew}
          <ChevronDown />
        </Button>
      </MenuTrigger>
      <MenuContent align="end" className="w-56">
        <MenuItem onSelect={() => setOpen(true)}>
          <FolderPlus />
          {t.projects.new}
        </MenuItem>
        <MenuItem onSelect={() => navigate({ to: '/o/$org/import', params: { org } })}>
          <FileUp />
          {x.importNav}
        </MenuItem>
        {(role === 'owner' || me.platform_admin) && <MenuSeparator />}
        {role === 'owner' && (
          <MenuItem onSelect={() => navigate({ to: '/o/$org/members', params: { org } })}>
            <UserPlus />
            {t.members.add}
          </MenuItem>
        )}
        {me.platform_admin && (
          <MenuItem onSelect={() => navigate({ to: '/o/$org/nodes', params: { org } })}>
            <Server />
            {t.nodes.add}
          </MenuItem>
        )}
      </MenuContent>
    </Menu>
  )
  return (
    <>
      <PageHeader title={t.projects.title} description={t.projects.subtitle} actions={data.items.length > 0 && addNew} />
      {data.items.length === 0 ? (
        <EmptyState
          className="rounded-lg border border-dashed border-border bg-surface-medium"
          icon={FolderKanban}
          title={t.projects.emptyTitle}
          body={t.projects.emptyBody}
          action={newBtn}
        />
      ) : (
        <div className="flex flex-col gap-4">
          {data.items.length > 3 && (
            <IconInput
              icon={<Search />}
              inputSize="lg"
              placeholder={t.projects.search}
              aria-label={t.projects.search}
              value={filter}
              onChange={(e) => setFilter(e.target.value)}
              wrapperClassName="w-full sm:max-w-sm"
              className="bg-surface"
            />
          )}
          {shown.length === 0 ? (
            <EmptyState className="rounded-lg border border-dashed border-border" icon={Search} title={t.projects.noMatch} />
          ) : (
            // Columns follow the content width (sidebar excluded), capped at four; a lone card keeps its column width.
            <div className="@container">
              <div className="grid grid-cols-1 items-start gap-3 @md:grid-cols-2 @3xl:grid-cols-3 @5xl:grid-cols-4">
                {shown.map((p) => (
                  <ProjectCard key={p.id} org={org} project={p} />
                ))}
              </div>
            </div>
          )}
        </div>
      )}
      <CreateProjectDialog org={org} open={open} onOpenChange={setOpen} />
    </>
  )
}

// Worst first: what the card's dot shows for the project as a whole.
type Tone = ReturnType<typeof statusTone>
const rank: Record<Tone, number> = { danger: 4, warn: 3, progress: 2, ok: 1, neutral: 0 }

function mainService(items: ServiceWithStatus[]): ServiceWithStatus | undefined {
  return items.find((s) => s.source.type !== 'database' && s.public) ?? items.find((s) => s.source.type !== 'database') ?? items[0]
}

function ProjectCard({ org, project }: { org: string; project: Project }) {
  const t = useT()
  const d = useDemoText()
  const lang = useLang()
  const me = useMe()
  const inDemoOrg = !!me.demo_mode && me.demo_org_id === org
  const demoNow = useDemoNow(inDemoOrg && !project.demo_protected)
  const demoLeft = inDemoOrg && !project.demo_protected ? formatDemoRemaining(lang, project.created_at, me.demo_ttl_seconds ?? 14400, demoNow) : null
  // Environments rarely change; with a card per project, poll them less often than services.
  const [services, envs] = useQueries({ queries: [q.services(org, project.id), { ...q.environments(org, project.id), refetchInterval: 60_000 }] })
  const prod = envs.data?.items.find((e) => e.kind === 'production')
  const previews = visibleEnvs(envs.data?.items ?? []).filter((e) => e.kind === 'preview').length
  const items = services.data?.items ?? []
  const st = items.map((s) => (prod ? serviceStatusFor(s, prod.id) : undefined))
  const statuses = st.map((x, i): { tone: Tone; label: string } => {
    if (x?.runtime_status) return { tone: x.runtime_status === 'unhealthy' ? 'danger' : 'warn', label: t.runtimeStatus[x.runtime_status] }
    if (servingAfterFailedDeploy(x, items[i]?.kind === 'static')) return { tone: 'warn', label: t.releaseFailure.serving }
    return { tone: statusTone(envStatusKey(x)), label: t.status[envStatusKey(x)] }
  })
  const worst = statuses.reduce((w, s) => (rank[s.tone] > rank[w.tone] ? s : w), { tone: 'neutral', label: t.status.none })
  const last = st.map((x) => x?.updated_at).filter((x): x is string => !!x && !!statuses.length).sort().at(-1)
  const main = mainService(items)
  const domain = st.find((x) => x?.live_deployment_id && x.url)?.url
  const loading = services.isPending || envs.isPending
  const failed = services.isError || envs.isError
  const unavailable = failed && (!services.data || !envs.data)
  return (
    <article className="resource-card" data-testid="project-card" aria-busy={loading || undefined}>
      <div className="flex items-start gap-3 px-4 pt-4">
        {main ? <SourceIcon service={main} /> : <FolderKanban aria-hidden className="mt-1 size-4 shrink-0 text-description" />}
        <div className="min-w-0 flex-1">
          <h2 className="text-lg font-medium text-title">
            <Link to="/o/$org/projects/$project" params={{ org, project: project.id }} className="resource-card-link block truncate" title={project.name}>
              {project.name}
            </Link>
          </h2>
          {loading ? <Skeleton className="mt-1 h-4 w-32" /> : unavailable ? (
            <p className="font-desc text-sm text-description">{t.projects.statusUnavailable}</p>
          ) : (
            <p className="truncate font-desc text-sm text-description" title={domain}>
              {domain ? domain.replace(/^https?:\/\//, '') : t.projects.services(items.length)}
            </p>
          )}
        </div>
      </div>
      <div className="flex min-h-16 min-w-0 flex-col justify-center gap-2 px-4 py-3">
        {loading ? <Skeleton className="h-5 w-40 max-w-full" /> : unavailable ? (
          <p className="font-desc text-sm text-description">{t.projects.statusRetry}</p>
        ) : main ? <SourceLine kind={main.kind} source={main.source} /> : <p className="font-desc text-sm text-description">{t.project.emptyTitle}</p>}
      </div>
      <div className="mt-auto flex min-w-0 flex-wrap items-center gap-x-3 gap-y-2 border-t border-border-light px-4 py-3 font-desc text-xs text-description">
        {loading ? <Skeleton className="h-4 w-32" /> : unavailable ? (
          <span className="min-w-0 truncate text-warning-fg" title={t.projects.statusRetry}>{t.projects.loadFailed}</span>
        ) : (
          <>
            {items.length > 0 && <span className="inline-flex items-center gap-2 text-body"><Dot tone={worst.tone} pulse={worst.tone === 'progress'} />{worst.label}</span>}
            {failed ? (
              // Stale data stays visible; the failure takes the timestamp's single line so the card never grows.
              <span className="min-w-0 truncate text-warning-fg" title={t.projects.statusStale}>{t.projects.refreshFailed}</span>
            ) : (
              <span className="min-w-0 truncate" title={last ?? project.created_at}>
                {items.length === 0 ? t.projects.createdAt(relTime(lang, project.created_at)) : last ? relTime(lang, last) : t.projects.noDeploys}
              </span>
            )}
          </>
        )}
        {failed && (
          <Button variant="link" size="xs" className="relative z-10 text-xs" aria-description={unavailable ? t.projects.statusRetry : t.projects.statusStale} loading={services.isFetching || envs.isFetching} onClick={() => { void services.refetch(); void envs.refetch() }}>
            {t.common.retry}
          </Button>
        )}
        {((!loading && !unavailable && project.previews_enabled) || inDemoOrg) && (
          <div className="ml-auto flex items-center gap-2">
            {!loading && !unavailable && project.previews_enabled && (
              <span className="inline-flex items-center gap-1" title={t.projects.previews(previews)}>
                <GitPullRequest aria-hidden className="size-3.5" /><span aria-hidden className="tabular-nums">{previews}</span><span className="sr-only">{t.projects.previews(previews)}</span>
              </span>
            )}
            {inDemoOrg && project.demo_protected && (
              <Badge className="inline-flex items-center gap-1">
                <ShieldCheck aria-hidden className="size-3" />
                {d.showcaseBadge}
              </Badge>
            )}
            {inDemoOrg && !project.demo_protected && (
              <span className="inline-flex items-center gap-1 text-description tabular-nums">
                <Clock aria-hidden className="size-3" />
                {demoLeft ? d.clearsIn(demoLeft) : d.clearingSoon}
              </span>
            )}
          </div>
        )}
      </div>
    </article>
  )
}

function CreateProjectDialog({ org, open, onOpenChange }: { org: string; open: boolean; onOpenChange: (v: boolean) => void }) {
  const t = useT()
  const qc = useQueryClient()
  const navigate = useNavigate()
  const [name, setName] = React.useState('')
  // A project starts empty; a cloud function is a service, added from the project's 新建服务.
  const m = useMutation({
    mutationFn: () => api.createProject(org, name.trim()),
    onSuccess: (res) => {
      void qc.invalidateQueries({ queryKey: qk.projects(org) })
      qc.setQueryData(qk.project(org, res.project.id), res.project)
      onOpenChange(false)
      setName('')
      navigate({ to: '/o/$org/projects/$project', params: { org, project: res.project.id } })
    },
  })
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        title={t.projects.createTitle}
        description={t.projects.createHint}
        footer={
          <>
            <Button onClick={() => onOpenChange(false)}>{t.common.cancel}</Button>
            <Button variant="primary" type="submit" form="new-project" loading={m.isPending} disabled={!name.trim()}>
              {t.common.create}
            </Button>
          </>
        }
      >
        <form
          id="new-project"
          className="flex flex-col gap-5"
          onSubmit={(e) => {
            e.preventDefault()
            if (name.trim()) m.mutate()
          }}
        >
          <Field label={t.projects.name} htmlFor="project-name" error={m.error ? errorText(t, m.error) : undefined}>
            <Input
              id="project-name"
              disabled={m.isPending}
              autoFocus
              placeholder={t.projects.namePlaceholder}
              value={name}
              onChange={(e) => setName(e.target.value)}
            />
          </Field>
        </form>
      </DialogContent>
    </Dialog>
  )
}

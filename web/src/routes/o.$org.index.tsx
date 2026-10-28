import { WorkerSourcePicker } from '@/components/worker/source'
import { workerApi, workerKeys, type WorkerGitSource } from '@/lib/worker'
import { useWorkerText } from '@/components/worker/text'
import * as React from 'react'
import { Link, createFileRoute, useNavigate } from '@tanstack/react-router'
import { useMutation, useQueries, useQueryClient, useSuspenseQuery } from '@tanstack/react-query'
import { ChevronDown, FolderKanban, FolderPlus, GitPullRequest, Search, Server, UserPlus } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk, serviceStatusFor } from '@/lib/queries'
import type { DeployStatus, Project, ServiceWithStatus } from '@/lib/types'
import { useLang, useT, errorText, relTime } from '@/i18n'
import { can, useMe, useOrgRole } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { Dot, PageHeader, statusTone } from '@/components/common'
import { SourceIcon, sourceLabel } from '@/components/source'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Field, IconInput, Input, NativeSelect } from '@/components/ui/input'
import { Menu, MenuContent, MenuItem, MenuSeparator, MenuTrigger } from '@/components/ui/menu'
import { EmptyState, Skeleton, toast } from '@/components/ui/feedback'
import { Tile } from '@/components/ui/card'

export const Route = createFileRoute('/o/$org/')({
  loader: ({ context, params }) => context.queryClient.ensureQueryData(q.projects(params.org)),
  ...pageDefaults,
  component: ProjectsPage,
})

function ProjectsPage() {
  const t = useT()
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
    <Button variant="primary" onClick={() => setOpen(true)}>
      <FolderPlus />
      {t.projects.new}
    </Button>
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
              <div className="grid grid-cols-1 gap-5 @md:grid-cols-2 @3xl:grid-cols-3 @5xl:grid-cols-4">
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
const rank: Record<ReturnType<typeof statusTone>, number> = { danger: 4, warn: 3, progress: 2, ok: 1, neutral: 0 }

function mainService(items: ServiceWithStatus[]): ServiceWithStatus | undefined {
  return items.find((s) => s.source.type !== 'database' && s.public) ?? items.find((s) => s.source.type !== 'database') ?? items[0]
}

function ProjectCard({ org, project }: { org: string; project: Project }) {
  const t = useT()
  const lang = useLang()
  const [services, envs] = useQueries({ queries: [q.services(org, project.id), q.environments(org, project.id)] })
  const prod = envs.data?.items.find((e) => e.kind === 'production')
  const previews = envs.data?.items.filter((e) => e.kind === 'preview' && e.status !== 'deleted').length ?? 0
  const items = services.data?.items ?? []
  const st = items.map((s) => (prod ? serviceStatusFor(s, prod.id) : undefined))
  const statuses: (DeployStatus | 'none')[] = st.map((x) => x?.status ?? 'none')
  const worst = statuses.reduce<DeployStatus | 'none'>((w, s) => (rank[statusTone(s)] > rank[statusTone(w)] ? s : w), 'none')
  const last = st.map((x) => x?.updated_at).filter((x): x is string => !!x && !!statuses.length).sort().at(-1)
  const main = mainService(items)
  const domain = st.find((x) => x?.url)?.url
  const loading = services.isPending || envs.isPending
  return (
    <Link
      to="/o/$org/projects/$project"
      params={{ org, project: project.id }}
      className="group relative flex min-h-[172px] flex-col min-w-0 rounded-xl bg-surface-medium p-5 shadow-xs transition-shadow duration-150 hover:shadow-card"
    >
      <div className="flex items-start gap-3">
        {main ? (
          <SourceIcon service={main} className="size-10 rounded-[12px] bg-surface" />
        ) : (
          <Tile sm className="size-10 rounded-[12px] text-base font-medium text-title">
            {project.name.slice(0, 1).toUpperCase()}
          </Tile>
        )}
        <div className="min-w-0 flex-1">
          <h3 className="truncate text-md font-medium text-title">{project.name}</h3>
          {loading ? (
            <Skeleton className="mt-1.5 h-3 w-32" />
          ) : domain ? (
            <p className="truncate font-mono text-xs text-description">{domain.replace(/^https?:\/\//, '')}</p>
          ) : (
            <p className="truncate font-desc text-xs text-description">{t.projects.services(items.length)}</p>
          )}
        </div>
      </div>
      {loading ? (
        <Skeleton className="mt-5 h-5 w-40" />
      ) : main ? (
        <div className="mt-5 inline-flex min-w-0 max-w-full items-center gap-1.5 self-start rounded-full border border-border-light bg-fill-weak px-2.5 py-1 font-mono text-xs text-subtitle">
          <span className="truncate">{sourceLabel(main.source)}</span>
          {main.source.type === 'git' && main.source.branch && <span className="shrink-0 text-description">· {main.source.branch}</span>}
        </div>
      ) : (
        <p className="mt-5 font-desc text-sm text-description">{t.project.emptyTitle}</p>
      )}
      <div className="mt-auto flex min-w-0 items-center gap-2 pt-5 font-desc text-sm text-description">
        {items.length > 0 && <Dot tone={statusTone(worst)} pulse={statusTone(worst) === 'progress'} className="size-2" />}
        <span className="min-w-0 truncate">
          {items.length === 0 ? t.projects.createdAt(relTime(lang, project.created_at)) : last ? t.projects.deployedAt(relTime(lang, last)) : t.projects.noDeploys}
        </span>
        <span className="ml-auto flex shrink-0 items-center gap-3">
          {project.previews_enabled && (
            <span className="inline-flex items-center gap-1">
              <GitPullRequest className="size-3.5" />
              <span className="tabular-nums">{previews}</span>
              <span className="sr-only">{t.projects.previews(previews)}</span>
            </span>
          )}
        </span>
      </div>
    </Link>
  )
}

function CreateProjectDialog({ org, open, onOpenChange }: { org: string; open: boolean; onOpenChange: (v: boolean) => void }) {
  const t = useT()
  const qc = useQueryClient()
  const navigate = useNavigate()
  const [name, setName] = React.useState('')
  const w = useWorkerText()
  const [template, setTemplate] = React.useState<'empty' | 'worker'>('empty')
  const [source, setSource] = React.useState<WorkerGitSource>()
  const [database, setDatabase] = React.useState<'sqlite' | 'libsql'>('sqlite')
  const m = useMutation({
    mutationFn: async () => {
      const res = await api.createProject(org, name.trim())
      if (template === 'worker') {
        try {
          const doc = await workerApi.create(org, res.project.id, database, source)
          qc.setQueryData(workerKeys.document(org, res.project.id), doc)
        } catch { toast(w.enableError) }
      }
      return res
    },
    onSuccess: (res) => {
      void qc.invalidateQueries({ queryKey: qk.projects(org) })
      qc.setQueryData(qk.project(org, res.project.id), res.project)
      onOpenChange(false)
      setName('')
      navigate({ to: template === 'worker' ? '/o/$org/projects/$project/functions' : '/o/$org/projects/$project', params: { org, project: res.project.id } })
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
            <Button variant="primary" type="submit" form="new-project" loading={m.isPending} disabled={!name.trim() || template === 'worker' && !!source && !source.repo_url.trim()}>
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
            if (name.trim() && !(template === 'worker' && source && !source.repo_url.trim())) m.mutate()
          }}
        >
          <div className="grid grid-cols-2 gap-2" role="radiogroup" aria-label={w.template}>
            {(['empty', 'worker'] as const).map((kind) => <label key={kind} className="flex cursor-pointer items-start gap-2 rounded-md border border-border-light p-3 has-checked:border-primary has-checked:bg-fill-weak">
              <input type="radio" name="project-template" value={kind} disabled={m.isPending} checked={template === kind} onChange={() => setTemplate(kind)} className="mt-1 accent-primary" />
              <span><span className="block text-sm font-medium text-title">{kind === 'worker' ? w.template : w.standard}</span><span className="mt-1 block text-xs leading-relaxed text-helper">{kind === 'worker' ? w.templateHint : w.standardHint}</span></span>
            </label>)}
          </div>
          {template === 'worker' && <WorkerSourcePicker org={org} source={source} onChange={setSource} disabled={m.isPending} returnTo={`/o/${org}`} />}
          {template === 'worker' && <Field label={w.database} htmlFor="worker-new-database" hint={database === 'libsql' ? w.dbHint : w.databaseFixed}><NativeSelect id="worker-new-database" value={database} disabled={m.isPending} onChange={(e) => setDatabase(e.target.value as 'sqlite' | 'libsql')}><option value="sqlite">SQLite</option><option value="libsql">libSQL</option></NativeSelect></Field>}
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

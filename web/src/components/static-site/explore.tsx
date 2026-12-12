import * as React from 'react'
import { Link, useNavigate } from '@tanstack/react-router'
import { useMutation, useQueryClient, useSuspenseQuery } from '@tanstack/react-query'
import {
  ArrowUpRight,
  CodeXml,
  FileChartColumn,
  FileText,
  GitFork,
  Globe,
  Images,
  LayoutGrid,
  Presentation,
  Workflow,
} from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { ArtifactItem, ServiceWithStatus } from '@/lib/types'
import { artifactMatches, embedCode, kinds, production } from '@/lib/artifacts'
import { RE } from '@/lib/form'
import { cn, fmtBytes, safeHttpUrl } from '@/lib/utils'
import { errorText, fmtDateTime, useLang, useT } from '@/i18n'
import { useArtifacts } from '@/i18n/artifacts'
import { canEditArchitecture, useEffectiveProjectRole } from '@/components/shell'
import { ArtifactTrafficSummary } from './traffic'
import { CopyButton, PageHeader } from '@/components/common'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Panel } from '@/components/ui/card'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Callout, EmptyState } from '@/components/ui/feedback'
import { Field, Input, NativeSelect } from '@/components/ui/input'

const icons = {
  site: Globe,
  doc: FileText,
  slides: Presentation,
  data: FileChartColumn,
  diagram: Workflow,
  gallery: Images,
}
export function Explore({ org, project }: { org: string; project?: string }) {
  const a = useArtifacts()
  const t = useT()
  const { data } = useSuspenseQuery(q.artifacts(org, project))
  const projects = useSuspenseQuery(q.projects(org)).data.items
  const names = new Map(projects.map((p) => [p.id, p.name]))
  const sites = data.items.filter(
    (s) => s.org_id === org && (!project || s.project_id === project) && s.kind === 'static',
  )
  const [filterProject, setFilterProject] = React.useState('')
  const tags = [...new Set(sites.flatMap((s) => s.static?.tags ?? []))].sort()
  const [kind, setKind] = React.useState('')
  const [query, setQuery] = React.useState('')
  const [tag, setTag] = React.useState('')
  const [expiry, setExpiry] = React.useState('')
  const now = Date.now()
  const results = sites.filter(
    (s) =>
      (!filterProject || s.project_id === filterProject) && artifactMatches(s, { kind, tag, query, expiry }, now),
  )
  return (
    <div className="@container/explore flex min-w-0 flex-col gap-5">
      <PageHeader title={a.explore} description={project ? a.subtitle : a.orgSubtitle} />
      <div
        className={cn(
          'grid min-w-0 grid-cols-2 gap-2',
          project
            ? '@min-[54rem]/explore:grid-cols-[minmax(0,2fr)_repeat(3,minmax(0,1fr))]'
            : '@min-[60rem]/explore:grid-cols-[minmax(0,2fr)_repeat(4,minmax(0,1fr))]',
        )}
      >
        <Input
          type="search"
          className={
            project ? 'col-span-2 @min-[32rem]/explore:col-span-1' : 'col-span-2 @min-[60rem]/explore:col-span-1'
          }
          aria-label={a.search}
          placeholder={a.search}
          value={query}
          onChange={(e) => setQuery(e.target.value)}
        />
        {!project && (
          <NativeSelect
            aria-label={a.projects}
            value={filterProject}
            onChange={(e) => setFilterProject(e.target.value)}
          >
            <option value="">{a.allProjects}</option>
            {projects.map((p) => (
              <option key={p.id} value={p.id}>
                {p.name}
              </option>
            ))}
          </NativeSelect>
        )}
        <NativeSelect aria-label={a.kind} value={kind} onChange={(e) => setKind(e.target.value)}>
          <option value="">{a.allKinds}</option>
          {kinds.map((k) => (
            <option key={k} value={k}>
              {a[k]}
            </option>
          ))}
        </NativeSelect>
        <NativeSelect aria-label={a.tags} value={tag} onChange={(e) => setTag(e.target.value)}>
          <option value="">{a.allTags}</option>
          {tags.map((tag) => (
            <option key={tag} value={tag}>
              {tag}
            </option>
          ))}
        </NativeSelect>
        <NativeSelect
          className={project ? 'col-span-2 @min-[32rem]/explore:col-span-1' : undefined}
          aria-label={a.expires}
          value={expiry}
          onChange={(e) => setExpiry(e.target.value)}
        >
          <option value="">{a.allDates}</option>
          {(['active', 'scheduled', 'permanent', 'expired'] as const).map((k) => (
            <option key={k} value={k}>
              {a[k]}
            </option>
          ))}
        </NativeSelect>
      </div>
      {!results.length ? (
        <EmptyState
          icon={LayoutGrid}
          title={sites.length ? a.empty : a.noSites}
          action={
            sites.length ? (
              <Button
                onClick={() => {
                  setKind('')
                  setTag('')
                  setExpiry('')
                  setQuery('')
                  setFilterProject('')
                }}
              >
                {a.clear}
              </Button>
            ) : (
              <Button asChild>
                {project ? (
                  <Link to="/o/$org/projects/$project" params={{ org, project }}>
                    {t.nav.services}
                  </Link>
                ) : (
                  <Link to="/o/$org" params={{ org }}>
                    {t.nav.projects}
                  </Link>
                )}
              </Button>
            )
          }
        />
      ) : (
        <div className="grid min-w-0 gap-4 @min-[42rem]/explore:grid-cols-2 @min-[64rem]/explore:grid-cols-3">
          {results.map((site) => (
            <ArtifactCard
              key={site.id}
              site={site}
              now={now}
              available={data.evumi_available}
              projectName={!project ? (names.get(site.project_id) ?? site.project_id) : undefined}
            />
          ))}
        </div>
      )}
    </div>
  )
}

function ArtifactCard({
  site,
  available,
  projectName,
  now,
}: {
  site: ArtifactItem
  available: boolean
  projectName?: string
  now: number
}) {
  const org = site.org_id
  const canFork = canEditArchitecture(useEffectiveProjectRole(org, site.project_id))
  const lang = useLang()
  const a = useArtifacts()
  const t = useT().staticSite
  const cfg = site.static
  const status = production(site)
  const expiry = cfg?.expires_at
  const expired = !!expiry && Date.parse(expiry) <= now
  const url = status?.live_deployment_id && site.public && !expired ? safeHttpUrl(status.url) : undefined
  const kind = cfg?.artifact_kind || 'site'
  const Icon = icons[kind] ?? Globe
  return (
    <Panel className="flex min-w-0 flex-col gap-3 bg-surface p-5" data-testid="artifact-card">
      <div className="flex min-w-0 items-center gap-2">
        <Icon className="size-5 shrink-0 text-description" />
        <h2 className="min-w-0 flex-1 text-lg font-medium text-title [overflow-wrap:anywhere]">
          <Link
            to="/o/$org/services/$service"
            params={{ org, service: site.id }}
            className="inline-flex min-w-10 max-w-full items-center hover:underline max-sm:min-h-10"
          >
            {cfg?.title || site.name}
          </Link>
        </h2>
        <Badge>{a[kind]}</Badge>
      </div>
      {projectName && (
        <Link
          to="/o/$org/projects/$project/artifacts"
          params={{ org, project: site.project_id }}
          className="truncate text-sm text-subtitle underline decoration-border underline-offset-4 hover:text-title max-sm:leading-10"
        >
          {projectName}
        </Link>
      )}
      {cfg?.description && (
        <p className="line-clamp-3 font-desc text-sm text-body [overflow-wrap:anywhere]">{cfg.description}</p>
      )}
      {!!cfg?.tags?.length && (
        <div className="flex flex-wrap gap-1">
          {cfg.tags.map((tag) => (
            <Badge key={tag} className="max-w-full">
              <span className="truncate" title={tag}>
                {tag}
              </span>
            </Badge>
          ))}
        </div>
      )}
      <div className="mt-auto grid min-w-0 gap-1 text-sm tabular-nums text-description">
        {status?.static_file_count != null && (
          <span>
            {t.deployment.files(status.static_file_count)} · {fmtBytes(status.static_bundle_size ?? 0)}
          </span>
        )}
        <span>
          {a.updated} · {fmtDateTime(lang, status?.updated_at ?? site.created_at)}
        </span>
        {expiry && (
          <span>
            {expired ? a.expired : a.expires} · {fmtDateTime(lang, expiry)}
          </span>
        )}
        {url ? (
          <a
            className="mt-1 truncate text-body underline decoration-border underline-offset-4 hover:text-title max-sm:leading-10"
            href={url}
            title={url}
            target="_blank"
            rel="noreferrer"
          >
            {url}
          </a>
        ) : (
          <span>
            {expired ? a.expired : status?.live_deployment_id ? t.workbench.private : t.workbench.waiting}
          </span>
        )}
      </div>
      <ArtifactTrafficSummary site={site} available={available} />
      <div className="flex flex-wrap items-center gap-2 border-t border-border-light pt-3 max-sm:gap-1">
        <Button asChild size="sm" variant="primary" className="max-sm:h-10 max-sm:px-2">
          <Link to="/o/$org/services/$service/files" params={{ org, service: site.id }}>
            <CodeXml />
            {a.studio}
          </Link>
        </Button>
        {url && (
          <Button
            asChild
            size="sm"
            variant="outline"
            className="max-sm:size-10 max-sm:px-0 max-sm:has-[>svg:first-child]:pl-0"
          >
            <a href={url} target="_blank" rel="noreferrer" title={a.open}>
              <ArrowUpRight />
              <span className="max-sm:sr-only">{a.open}</span>
            </a>
          </Button>
        )}
        {canFork && status?.live_deployment_id && <Fork site={site} deployment={status.live_deployment_id} />}
        {url && (
          <span title={a.embed}>
            <CopyButton value={embedCode(url)} ariaLabel={a.embed} className="max-sm:size-10" />
          </span>
        )}
      </div>
    </Panel>
  )
}

function Fork({ site, deployment }: { site: ServiceWithStatus; deployment: string }) {
  const a = useArtifacts()
  const t = useT()
  const qc = useQueryClient()
  const navigate = useNavigate()
  const { org_id: org, project_id: project } = site
  const [open, setOpen] = React.useState(false)
  const [name, setName] = React.useState('')
  const publish = useMutation({
    mutationFn: () =>
      api.forkStatic(org, site.id, {
        name,
        project_id: project,
        deployment_id: deployment,
      }),
    onSuccess: (d) => {
      void qc.invalidateQueries({ queryKey: qk.services(org, project) })
      void qc.invalidateQueries({ queryKey: qk.quota(org) })
      void qc.invalidateQueries({ queryKey: qk.artifacts(org) })
      setOpen(false)
      void navigate({
        to: '/o/$org/services/$service/deployments/$deployment',
        params: {
          org,
          service: d.service_id,
          deployment: d.deployment_id || d.id,
        },
      })
    },
  })
  const valid = RE.serviceName.test(name)
  return (
    <>
      <Button
        variant="outline"
        size="sm"
        className="max-sm:h-10 max-sm:px-2"
        onClick={() => {
          publish.reset()
          setName(site.slug.slice(0, 35) + '-copy')
          setOpen(true)
        }}
      >
        <GitFork />
        {a.fork}
      </Button>
      <Dialog open={open} onOpenChange={setOpen}>
        <DialogContent title={a.fork} description={a.forkHint} dismissible={!publish.isPending}>
          <form
            className="flex flex-col gap-4"
            onSubmit={(e) => {
              e.preventDefault()
              if (valid && !publish.isPending) publish.mutate()
            }}
          >
            <Field
              label={a.name}
              htmlFor="fork-name"
              error={name && !valid ? t.wizard.serviceNameInvalid : undefined}
            >
              <Input
                id="fork-name"
                maxLength={40}
                value={name}
                onChange={(e) => setName(e.target.value)}
                required
              />
            </Field>
            {publish.error && <Callout tone="danger">{errorText(t, publish.error)}</Callout>}
            <Button
              type="submit"
              variant="primary"
              className="self-end"
              disabled={!valid}
              loading={publish.isPending}
            >
              {a.fork}
            </Button>
          </form>
        </DialogContent>
      </Dialog>
    </>
  )
}

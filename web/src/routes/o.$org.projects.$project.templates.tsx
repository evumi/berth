import { useWorkerText } from '@/components/worker/text'
import * as React from 'react'
import { Link, createFileRoute, useNavigate } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  Activity,
  ArrowRight,
  ChartLine,
  ChartPie,
  Database,
  ExternalLink,
  FileCode2,
  GitBranch,
  Ghost,
  HardDrive,
  KeyRound,
  LayoutTemplate,
  NotebookPen,
  Search,
  Sparkles,
  Workflow,
  type LucideIcon,
} from 'lucide-react'
import { secretInputProps } from '@/lib/form'
import { api, ApiError } from '@/lib/api'
import { qk } from '@/lib/queries'
import { workerKeys } from '@/lib/worker'
import type { ImportResult, Template } from '@/lib/types'
import { cn } from '@/lib/utils'
import { errorText, useLang, useT } from '@/i18n'
import { can, useOrgRole } from '@/components/shell'
import { ErrorState, Mono, PageHeader } from '@/components/common'
import { PlannedList, WarningList } from '@/components/import-plan'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Field, IconInput, Input } from '@/components/ui/input'
import { Callout, EmptyState, Skeleton, toast } from '@/components/ui/feedback'

export const Route = createFileRoute('/o/$org/projects/$project/templates')({
  component: TemplatesPage,
})

const ICONS: Record<string, LucideIcon> = {
  ghost: Ghost,
  gitea: GitBranch,
  vaultwarden: KeyRound,
  metabase: ChartPie,
  n8n: Workflow,
  'uptime-kuma': Activity,
  umami: ChartLine,
  memos: NotebookPen,
  vaults3: HardDrive,
}

function TemplateIcon({ tpl, className }: { tpl: Pick<Template, 'id' | 'icon' | 'name'>; className?: string }) {
  const Icon = ICONS[tpl.icon] ?? ICONS[tpl.id]
  return (
    <span
      className={cn(
        'grid size-10 shrink-0 place-items-center rounded-md border border-border-light bg-surface text-title shadow-xs',
        className,
      )}
      aria-hidden
    >
      {Icon ? <Icon className="size-5" strokeWidth={1.8} /> : <span className="text-base font-medium">{tpl.name.slice(0, 1)}</span>}
    </span>
  )
}

function TemplatesPage() {
  const w = useWorkerText()
  const t = useT()
  const lang = useLang()
  const { org, project } = Route.useParams()
  const canWrite = can(useOrgRole(org), 'member')
  const list = useQuery({ queryKey: qk.templates, queryFn: async () => (await api.templates()).items, staleTime: Infinity })
  const [chosen, setChosen] = React.useState<Template | null>(null)
  const [filter, setFilter] = React.useState('')
  const needle = filter.trim().toLowerCase()
  const items = (list.data ?? []).filter(
    (x) => !needle || x.name.toLowerCase().includes(needle) || x.description[lang].toLowerCase().includes(needle),
  )

  return (
    <>
      <PageHeader
        title={t.templates.title}
        description={t.templates.subtitle}
        actions={
          <>
            <IconInput
              icon={<Search />}
              placeholder={t.templates.search}
              aria-label={t.templates.search}
              value={filter}
              onChange={(e) => setFilter(e.target.value)}
              wrapperClassName="w-full sm:w-60"
            />
            <Button asChild>
              <Link to="/o/$org/projects/$project/compose" params={{ org, project }}>
                <FileCode2 />
                {t.compose.title}
              </Link>
            </Button>
          </>
        }
      />
      {(!needle || 'worker typescript functions 云函数'.includes(needle)) && <Link to="/o/$org/projects/$project/functions" params={{ org, project }} className="flex items-center gap-4 rounded-lg bg-surface-medium p-4 shadow-xs hover:bg-fill-weak"><FileCode2 className="size-5 shrink-0 text-description" /><span className="min-w-0 flex-1"><span className="block font-medium text-title">{w.template}</span><span className="block text-sm text-description">{w.templateHint}</span></span><ArrowRight className="size-4 text-helper" /></Link>}
      {list.isPending ? (
        <div className="grid gap-3 sm:grid-cols-2 xl:grid-cols-3">
          {[0, 1, 2, 3, 4, 5].map((i) => (
            <div key={i} className="rounded-lg bg-surface-medium p-4">
              <Skeleton className="size-10 rounded-md" />
              <Skeleton className="mt-3 h-4 w-28" />
              <Skeleton className="mt-2 h-3 w-full" />
            </div>
          ))}
        </div>
      ) : list.isError ? (
        <ErrorState error={list.error} onRetry={() => list.refetch()} />
      ) : items.length === 0 ? (
        <EmptyState
          className="rounded-lg border border-dashed border-border bg-surface-medium"
          icon={needle ? Search : LayoutTemplate}
          title={needle ? t.templates.noMatch : t.templates.empty}
        />
      ) : (
        <div className="grid gap-3 sm:grid-cols-2 xl:grid-cols-3">
          {items.map((tpl) => (
            <button
              key={tpl.id}
              type="button"
              disabled={!canWrite}
              onClick={() => setChosen(tpl)}
              className="group flex flex-col rounded-lg bg-surface-medium p-4 text-left shadow-xs transition-colors duration-100 hover:bg-fill-weak disabled:cursor-default disabled:hover:bg-surface-medium"
            >
              <div className="flex items-start justify-between gap-3">
                <TemplateIcon tpl={tpl} />
                {tpl.kind === 'git' && <Badge tone="outline"><GitBranch />{w.git}</Badge>}
                {tpl.database && (
                  <Badge tone="outline">
                    <Database />
                    {t.db.kinds[tpl.database.kind]}
                  </Badge>
                )}
              </div>
              <div className="mt-3 text-md font-medium text-title">{tpl.name}</div>
              <p className="mt-1 line-clamp-2 font-desc text-base text-description">{tpl.description[lang] || tpl.description.en}</p>
              <div className="mt-auto flex items-center justify-between gap-2 pt-4 font-desc text-sm text-description">
                <span>{t.templates.serviceCount(tpl.kind === 'git' ? 1 : tpl.services.length + (tpl.database ? 1 : 0))}</span>
                <span className="inline-flex items-center gap-1 font-sans font-medium text-title opacity-0 transition-opacity group-hover:opacity-100 group-focus-visible:opacity-100">
                  {t.templates.use}
                  <ArrowRight className="size-3.5" />
                </span>
              </div>
            </button>
          ))}
        </div>
      )}
      {chosen && <InstallDialog key={chosen.id} org={org} project={project} tpl={chosen} onClose={() => setChosen(null)} />}
    </>
  )
}

function InstallDialog({ org, project, tpl, onClose }: { org: string; project: string; tpl: Template; onClose: () => void }) {
  const w = useWorkerText()
  const [result, setResult] = React.useState<ImportResult | null>(null)
  const t = useT()
  const lang = useLang()
  const qc = useQueryClient()
  const navigate = useNavigate()
  const [values, setValues] = React.useState<Record<string, string>>(() =>
    Object.fromEntries(tpl.variables.map((v) => [v.key, v.default ?? ''])),
  )
  const [plan, setPlan] = React.useState<ImportResult | null>(null)
  // Only send what the person typed; generated secrets are created server side.
  const body = () => Object.fromEntries(Object.entries(values).filter(([, v]) => v.trim() !== ''))
  const missing = tpl.variables.some((v) => v.required && !v.generate && !values[v.key]?.trim())

  const preview = useMutation({ mutationFn: () => api.installTemplate(org, project, tpl.id, body(), true), onSuccess: setPlan })
  const install = useMutation({
    mutationFn: () => api.installTemplate(org, project, tpl.id, body(), false),
    onSuccess: (r) => {
      void qc.invalidateQueries({ queryKey: qk.services(org, project) })
      toast(t.templates.installed(tpl.name, r.services.length + (r.database ? 1 : 0)))
      void qc.invalidateQueries({ queryKey: qk.environments(org, project) })
      if (tpl.kind === 'git') void qc.invalidateQueries({ queryKey: workerKeys.document(org, project) })
      if (r.deployment) { setResult(r); return }
      onClose()
      navigate({ to: '/o/$org/projects/$project', params: { org, project } })
    },
  })
  const err = preview.error ?? install.error
  const fieldErr = (k: string) =>
    err instanceof ApiError && err.field && (err.field === k || err.field === `variables.${k}`) ? errorText(t, err) : undefined

  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}>
      <DialogContent
        title={
          <span className="flex items-center gap-3">
            <TemplateIcon tpl={tpl} className="size-8" />
            <span>{plan ? t.templates.planTitle(tpl.name) : t.templates.installTitle(tpl.name)}</span>
          </span>
        }
        className="sm:max-w-2xl"
        footer={
          result ? <Button onClick={onClose}>{t.common.close}</Button> : plan ? (
            <>
              <Button onClick={() => setPlan(null)}>{t.common.back}</Button>
              <Button variant="primary" loading={install.isPending} onClick={() => install.mutate()}>
                <Sparkles />
                {t.templates.create}
              </Button>
            </>
          ) : (
            <>
              <Button onClick={onClose}>{t.common.cancel}</Button>
              <Button variant="primary" loading={preview.isPending} disabled={missing} onClick={() => preview.mutate()}>
                {t.templates.preview}
                <ArrowRight />
              </Button>
            </>
          )
        }
      >
        {result?.deployment ? <div className="flex flex-col gap-4">
          <Callout>{t.templates.installed(tpl.name, result.services.length)}</Callout>
          <Button asChild variant="primary"><Link to="/o/$org/services/$service/deployments/$deployment" params={{ org, service: result.deployment.service_id, deployment: result.deployment.id }}>{w.openDeployment}</Link></Button>
          <Button asChild><Link to="/o/$org/projects/$project/functions" params={{ org, project }}>{w.openWorkspace}</Link></Button>
        </div> : plan ? (
          <div className="flex flex-col gap-5">
            <PlannedList planned={plan.planned ?? []} database={plan.database} />
            <WarningList warnings={plan.warnings} />
            <Callout>{t.templates.afterCreate}</Callout>
            {install.error != null && <Callout tone="danger">{errorText(t, install.error)}</Callout>}
          </div>
        ) : (
          <div className="flex flex-col gap-5">
            <div className="flex flex-col gap-1">
              <p className="font-desc text-base text-body">{tpl.description[lang] || tpl.description.en}</p>
              {tpl.kind === 'git' && <p className="break-all font-mono text-xs text-description">{tpl.repo} · {tpl.branch || 'main'}{tpl.subdir ? ` / ${tpl.subdir}` : ''}</p>}
              {tpl.website && (
                <a href={tpl.website} target="_blank" rel="noreferrer" className="inline-flex items-center gap-1 self-start rounded-xs font-mono text-xs text-description hover:text-title">
                  <ExternalLink className="size-3" />
                  {tpl.website.replace(/^https?:\/\//, '')}
                </a>
              )}
            </div>
            {tpl.variables.length === 0 ? (
              <p className="font-desc text-base text-description">{t.templates.noVariables}</p>
            ) : (
              <div className="flex flex-col gap-4">
                <h3 className="text-md font-medium text-title">{t.templates.variables}</h3>
                {tpl.variables.map((v) => (
                  <Field
                    key={v.key}
                    label={
                      <span className="flex items-center gap-2">
                        <Mono>{v.key}</Mono>
                        {v.generate ? (
                          <Badge tone="ok">{t.templates.generated(t.templates.generateKinds[v.generate] ?? v.generate)}</Badge>
                        ) : v.required ? (
                          <Badge tone="warn">{t.templates.required}</Badge>
                        ) : null}
                      </span>
                    }
                    htmlFor={`tv-${v.key}`}
                    hint={v.description[lang] || v.description.en}
                    error={fieldErr(v.key)}
                  >
                    <Input
                      id={`tv-${v.key}`}
                      type={v.generate ? 'password' : 'text'}
                      {...secretInputProps}
                      value={values[v.key] ?? ''}
                      placeholder={v.generate ? t.templates.generatedPlaceholder : undefined}
                      onChange={(e) => setValues((x) => ({ ...x, [v.key]: e.target.value }))}
                      className="font-mono"
                    />
                  </Field>
                ))}
              </div>
            )}
            {preview.error != null && !fieldErr(preview.error instanceof ApiError ? (preview.error.field ?? '').replace(/^variables\./, '') : '') && (
              <Callout tone="danger">
                {preview.error instanceof ApiError && preview.error.code === 'unavailable' ? t.templates.unavailable : errorText(t, preview.error)}
              </Callout>
            )}
          </div>
        )}
      </DialogContent>
    </Dialog>
  )
}


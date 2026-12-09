import * as React from 'react'
import { Link, useNavigate } from '@tanstack/react-router'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { Activity, ArrowRight, Bird, ChartColumn, ChartLine, ChartPie, ExternalLink, Ghost, GitBranch, HardDrive, Image as ImageIcon, KeyRound, NotebookPen, Package, Sparkles, Waypoints, Workflow, type LucideIcon } from 'lucide-react'
import { useQuery } from '@tanstack/react-query'
import { secretInputProps } from '@/lib/form'
import { api, ApiError } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { workerKeys } from '@/lib/worker'
import type { ImportResult, PlannedService, Template, TemplateDatabase, TemplateDatabaseChoice, TemplateVariable } from '@/lib/types'
import { cn } from '@/lib/utils'
import { errorText, pickLangWithFallback, useLang, useT } from '@/i18n'
import { PlannedList, WarningList } from '@/components/import-plan'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Field, Input } from '@/components/ui/input'
import { NativeSelect } from '@/components/ui/select'
import { Callout, toast } from '@/components/ui/feedback'
import { Mono } from '@/components/common'
import { useWorkerText } from '@/components/worker/text'
import { can, useOrgRole } from '@/components/shell'
import { templateRegistryChoices } from '@/components/template-registry'
import { CATEGORY_ICONS, knownCategory } from '@/lib/template-categories'

/** Hint text for one template variable, appending its derived source when generate is bcrypt. */
export function templateVariableHint(
  desc: string,
  v: Pick<TemplateVariable, 'generate' | 'from'>,
  derivedFrom: (from: string) => string,
): string {
  const derived = v.generate === 'bcrypt' && v.from ? derivedFrom(v.from) : ''
  if (desc && derived) return `${desc} · ${derived}`
  return desc || derived
}

/** The mode a database's choice starts in before the caller picks one: "existing" is forced
 * (there is no picker to change it, so defaulting to "new" would hide the service picker and
 * leave the install button enabled with nothing actually selected); "either" defaults to "new"
 * like before. */
export function defaultDBChoiceMode(bind: TemplateDatabase['bind']): TemplateDatabaseChoice['mode'] {
  return bind === 'existing' ? 'existing' : 'new'
}

/** Whether any of the template's bindable databases still needs a choice: "existing" (forced or
 * picked under "either") with no service selected yet. Disables install/preview until resolved. */
export function isDBChoiceMissing(bindable: TemplateDatabase[], dbChoices: Record<string, TemplateDatabaseChoice>): boolean {
  return bindable.some((d) => (dbChoices[d.env_prefix]?.mode ?? defaultDBChoiceMode(d.bind)) === 'existing' && !dbChoices[d.env_prefix]?.service_id)
}

/** Picks "new" or an existing database for each of the template's databases whose bind is not
 * fixed to "new" (bind: "existing" | "either"). Project databases of the right kind are listed
 * from the project's own services (rule 2: never a host, port or credential). */
function DatabaseBindFields({ org, project, tpl, choices, onChange }: {
  org: string
  project: string
  tpl: Template
  choices: Record<string, TemplateDatabaseChoice>
  onChange: (prefix: string, choice: TemplateDatabaseChoice) => void
}) {
  const t = useT()
  const bindable = (tpl.databases ?? []).filter((d) => d.bind !== 'new')
  const services = useQuery(q.services(org, project))
  if (bindable.length === 0) return null
  return (
    <div className="flex flex-col gap-4">
      <h3 className="text-md font-medium text-title">{t.templates.databases}</h3>
      {bindable.map((d) => {
        const existing = (services.data?.items ?? []).filter((s) => s.source.type === 'database' && s.source.database_kind === d.kind && (!d.pool_mode || (s.source.database_pool_mode ?? 'transaction') === d.pool_mode))
        const choice = choices[d.env_prefix] ?? { mode: defaultDBChoiceMode(d.bind) }
        return (
          <div key={d.env_prefix} className="flex flex-col gap-2 rounded-lg bg-fill-weak p-3.5">
            <div className="flex items-center justify-between gap-2">
              <span className="font-mono text-sm text-title">{d.name}</span>
              <Badge>{d.kind}</Badge>
            </div>
            {d.bind === 'either' && (
              <NativeSelect
                inputSize="md"
                value={choice.mode}
                onChange={(e) => onChange(d.env_prefix, { mode: e.target.value as 'new' | 'existing', service_id: choice.service_id })}
              >
                <option value="new">{t.templates.dbNew}</option>
                <option value="existing">{t.templates.dbExisting}</option>
              </NativeSelect>
            )}
            {d.pool_mode === 'session' && <p className="text-sm text-description">{t.db.sessionBindingHint}</p>}
            {choice.mode === 'existing' && (
              <NativeSelect
                inputSize="md"
                value={choice.service_id ?? ''}
                onChange={(e) => onChange(d.env_prefix, { mode: 'existing', service_id: e.target.value })}
              >
                <option value="" disabled hidden>{t.templates.dbPick}</option>
                {existing.length === 0 && <option value="" disabled>{t.templates.dbNone(d.kind)}</option>}
                {existing.map((s) => <option key={s.id} value={s.id}>{s.name}</option>)}
              </NativeSelect>
            )}
          </div>
        )
      })}
    </div>
  )
}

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
  blog: NotebookPen,
  imagegen: ImageIcon,
  evumi: ChartColumn,
  magpie: Bird,
  sub2api: Waypoints,
  grafana: Activity,
  'otel-lgtm': Activity,
  victoriatraces: ChartLine,
  jaeger: Waypoints,
}

/** Remote catalogs can name icons this build does not know; those get their category's icon, else a generic one. */
export function templateIcon(tpl: Pick<Template, 'id' | 'icon' | 'category'>): LucideIcon {
  const category = knownCategory(tpl.category)
  return (Object.hasOwn(ICONS, tpl.icon) && ICONS[tpl.icon]) || (Object.hasOwn(ICONS, tpl.id) && ICONS[tpl.id]) || (category ? CATEGORY_ICONS[category] : Package)
}

export function TemplateIcon({ tpl, className }: { tpl: Pick<Template, 'id' | 'icon' | 'name' | 'category'>; className?: string }) {
  const Icon = templateIcon(tpl)
  return (
    <span
      className={cn(
        'grid size-10 shrink-0 place-items-center rounded-md border border-border-light bg-surface text-title shadow-xs',
        className,
      )}
      aria-hidden
    >
      <Icon className="size-5" strokeWidth={1.8} />
    </span>
  )
}

export function TemplateInstallDialog({ org, project, tpl, onClose, onDone, intro, direct }: {
  org: string
  project: string
  tpl: Template
  onClose: () => void
  /** Replaces the default completion (the result view, then the project page). */
  onDone?: (result: ImportResult) => void
  /** Shown above the template description; callers state what will happen here. */
  intro?: React.ReactNode
  /** Skip the plan step: the primary button creates the template directly. */
  direct?: boolean
}) {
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
  const [dbChoices, setDbChoices] = React.useState<Record<string, TemplateDatabaseChoice>>({})
  const [registryOverrides, setRegistryOverrides] = React.useState<Record<string, string>>({})
  const owner = can(useOrgRole(org), 'owner')
  const images = tpl.images ?? {}
  const hasImages = Object.keys(images).length > 0
  const registry = useQuery({
    queryKey: qk.registryCredentials(org),
    queryFn: () => api.registryCredentials(org),
    enabled: owner && hasImages,
  })
  const registryRows = templateRegistryChoices(images, registry.data?.items ?? [], registryOverrides)
  const registryChoices = (planned?: PlannedService[]) => {
    if (!owner || !hasImages) return undefined
    // Keep the previewed choice even if the registry list refreshes before creation.
    if (planned) {
      return Object.fromEntries(planned.filter((item) => item.service.source.type === 'image')
        .map((item) => [item.compose_name, item.service.source.registry_credential_id ?? '']))
    }
    return Object.fromEntries(registryRows.filter((row) => row.selected !== undefined)
      .map((row) => [row.service, row.selected!]))
  }
  const registryMissing = owner && hasImages && (
    registry.isPending || registry.isError || registryRows.some((row) => !row.dynamic && row.selected === undefined)
  )
  // Only send what the person typed; generated secrets are created server side.
  const body = () => Object.fromEntries(Object.entries(values).filter(([, v]) => v.trim() !== ''))
  const bindable = tpl.databases?.filter((d) => d.bind !== 'new') ?? []
  const missing = tpl.variables.some((v) => v.required && !v.generate && !values[v.key]?.trim())
    || isDBChoiceMissing(bindable, dbChoices) || registryMissing

  const preview = useMutation({ gcTime: 0, mutationFn: () => api.installTemplate(org, project, tpl.id, body(), true, dbChoices, registryChoices()), onSuccess: setPlan })
  const install = useMutation({
    gcTime: 0,
    mutationFn: () => api.installTemplate(org, project, tpl.id, body(), false, dbChoices, registryChoices(plan?.planned)),
    onSuccess: async (r) => {
      await qc.invalidateQueries({ queryKey: qk.services(org, project) })
      toast(t.templates.installed(tpl.name, r.services.length + (r.database ? 1 : 0)))
      void qc.invalidateQueries({ queryKey: qk.environments(org, project) })
      if (tpl.kind === 'git') void qc.invalidateQueries({ queryKey: workerKeys.document(org, project) })
      if (onDone) return onDone(r)
      if (r.deployment) { setResult(r); return }
      onClose()
      navigate({ to: '/o/$org/projects/$project', params: { org, project } })
    },
  })
  const err = preview.error ?? install.error
  const fieldErr = (k: string) =>
    err instanceof ApiError && err.field && (err.field === k || err.field === `variables.${k}`) ? errorText(t, err) : undefined
  const formError = direct ? install.error : preview.error
  const formErrorIsField = formError instanceof ApiError && !!formError.field && (
    tpl.variables.some((variable) => formError.field === variable.key || formError.field === `variables.${variable.key}`)
    || registryRows.some((row) => formError.field === `registry_credentials.${row.service}`)
  )

  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}>
      <DialogContent
        title={
          <span className="flex items-center gap-3">
            <TemplateIcon tpl={tpl} className="size-8" />
            <span>{direct ? t.newFunction.confirmTitle(tpl.name) : plan ? t.templates.planTitle(tpl.name) : t.templates.installTitle(tpl.name)}</span>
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
          ) : direct ? (
            <>
              <Button onClick={onClose}>{t.common.back}</Button>
              <Button variant="primary" loading={install.isPending} disabled={missing} onClick={() => install.mutate()}>
                <Sparkles />
                {t.newFunction.create}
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
            {intro}
            <div className="flex flex-col gap-1">
              <p className="font-desc text-base text-body">{pickLangWithFallback(lang, tpl.description) || tpl.description.en}</p>
              {(() => {
                const href = tpl.website && /^https?:\/\//i.test(tpl.website) ? tpl.website : undefined
                return href ? (
                  <a href={href} target="_blank" rel="noreferrer" className="inline-flex items-center gap-1 self-start rounded-xs font-mono text-xs text-description hover:text-title">
                    <ExternalLink className="size-3" />
                    {href.replace(/^https?:\/\//i, '')}
                  </a>
                ) : null
              })()}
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
                    hint={templateVariableHint(pickLangWithFallback(lang, v.description) || v.description.en, v, t.templates.derivedFrom)}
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
            {hasImages && (
              <div className="flex flex-col gap-3">
                <h3 className="text-md font-medium text-title">{t.remoteBuild.credential}</h3>
                {owner ? (
                  <>
                    <p className="text-sm text-description">{t.templates.registryHint}</p>
                    {registryRows.map((row) => (
                      <Field key={row.service} label={row.service} htmlFor={`registry-${row.service}`} hint={row.image} error={fieldErr(`registry_credentials.${row.service}`)}>
                        <NativeSelect
                          id={`registry-${row.service}`}
                          value={row.selected ?? (row.dynamic ? '__automatic__' : '__choose__')}
                          disabled={registry.isPending || registry.isError}
                          onChange={(event) => {
                            const value = event.target.value
                            setRegistryOverrides((current) => {
                              const next = { ...current }
                              if (value === '__automatic__') delete next[row.service]
                              else next[row.service] = value
                              return next
                            })
                          }}
                        >
                          {row.dynamic ? <option value="__automatic__">{t.templates.registryAuto}</option> : <option value="__choose__" disabled hidden>{t.templates.registryPick}</option>}
                          <option value="">{t.remoteBuild.none}</option>
                          {row.matching.map((credential) => (
                            <option key={credential.id} value={credential.id}>{credential.name} · {credential.server}</option>
                          ))}
                        </NativeSelect>
                      </Field>
                    ))}
                    {registry.isError && <Callout tone="danger">{errorText(t, registry.error)} <Button size="sm" onClick={() => registry.refetch()}>{t.common.retry}</Button></Callout>}
                    <Button variant="link" size="sm" className="self-start text-sm" asChild>
                      <Link to="/o/$org/settings/registry-credentials" params={{ org }}>{t.templates.registryManage}</Link>
                    </Button>
                  </>
                ) : <p className="text-sm text-description">{t.templates.registryOwner}</p>}
              </div>
            )}
            {tpl.duckdb?.r2 && !values[tpl.duckdb.r2.bucket]?.trim() && <Callout>{t.templates.multiRegion}</Callout>}
            <DatabaseBindFields
              org={org}
              project={project}
              tpl={tpl}
              choices={dbChoices}
              onChange={(prefix, choice) => setDbChoices((x) => ({ ...x, [prefix]: choice }))}
            />
            {formError != null && !formErrorIsField && (
              <Callout tone="danger">
                {formError instanceof ApiError && formError.code === 'unavailable' ? t.templates.unavailable : errorText(t, formError)}
              </Callout>
            )}
          </div>
        )}
      </DialogContent>
    </Dialog>
  )
}

import * as React from 'react'
import { Link, useNavigate } from '@tanstack/react-router'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { Activity, ArrowRight, ChartLine, ChartPie, ExternalLink, Ghost, GitBranch, HardDrive, Image as ImageIcon, KeyRound, NotebookPen, Sparkles, Workflow, type LucideIcon } from 'lucide-react'
import { secretInputProps } from '@/lib/form'
import { api, ApiError } from '@/lib/api'
import { qk } from '@/lib/queries'
import { workerKeys } from '@/lib/worker'
import type { ImportResult, Template } from '@/lib/types'
import { cn } from '@/lib/utils'
import { errorText, useLang, useT } from '@/i18n'
import { PlannedList, WarningList } from '@/components/import-plan'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Field, Input } from '@/components/ui/input'
import { Callout, toast } from '@/components/ui/feedback'
import { Mono } from '@/components/common'
import { useWorkerText } from '@/components/worker/text'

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
}

export function TemplateIcon({ tpl, className }: { tpl: Pick<Template, 'id' | 'icon' | 'name'>; className?: string }) {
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
  // Only send what the person typed; generated secrets are created server side.
  const body = () => Object.fromEntries(Object.entries(values).filter(([, v]) => v.trim() !== ''))
  const missing = tpl.variables.some((v) => v.required && !v.generate && !values[v.key]?.trim())

  const preview = useMutation({ mutationFn: () => api.installTemplate(org, project, tpl.id, body(), true), onSuccess: setPlan })
  const install = useMutation({
    mutationFn: () => api.installTemplate(org, project, tpl.id, body(), false),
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
  const formErrorIsField = formError instanceof ApiError && !!formError.field && !!fieldErr(formError.field.replace(/^variables\./, ''))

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

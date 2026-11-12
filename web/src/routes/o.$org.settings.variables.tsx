import * as React from 'react'
import { createFileRoute } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { KeyRound, Pencil, Plus, Trash2 } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { formError, formOf, inputOf, type OrgVariableForm } from '@/lib/org-variables'
import type { OrgVariable, OrgVariableTarget, Project } from '@/lib/types'
import { useT } from '@/i18n'
import { useOrgVariablesText } from '@/i18n/org-variables'
import { can, toastError, useOrgRole } from '@/components/shell'
import { ErrorState, Mono } from '@/components/common'
import { SettingsSkeleton } from '@/components/settings-skeleton'
import { ConfirmDialog } from '@/components/confirm'
import { SavedVariable } from '@/components/saved-variable'
import { RedeployAffected } from '@/components/org-variables'
import { VariableValueInput } from '@/components/variable-value-input'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Checkbox, Field, Input } from '@/components/ui/input'
import { Switch } from '@/components/ui/menu'
import { Callout, EmptyState, toast } from '@/components/ui/feedback'

export const Route = createFileRoute('/o/$org/settings/variables')({ component: OrgVariables })

function OrgVariables() {
  const { org } = Route.useParams()
  const t = useT(); const v = useOrgVariablesText()
  const canWrite = can(useOrgRole(org), 'member')
  const qc = useQueryClient()
  const list = useQuery({ queryKey: qk.orgVariables(org), queryFn: () => api.orgVariables(org) })
  const projects = useQuery(q.projects(org))
  const [editing, setEditing] = React.useState<OrgVariable | 'new' | null>(null)
  const [removing, setRemoving] = React.useState<OrgVariable | null>(null)
  const [affected, setAffected] = React.useState<{ key: string; items: OrgVariableTarget[] } | null>(null)
  const remove = useMutation({
    mutationFn: (x: OrgVariable) => api.deleteOrgVariable(org, x.id),
    onSuccess: (r, x) => { setRemoving(null); setAffected({ key: x.key, items: r.affected }); void qc.invalidateQueries({ queryKey: qk.orgVariables(org) }); toast(v.deleted) },
    onError: (e) => toastError(t, e),
  })
  if (list.isPending) return <SettingsSkeleton variant="list" />
  const projectName = (id: string) => projects.data?.items.find((p) => p.id === id)?.name ?? id
  return <section className="flex flex-col gap-5 rounded-lg bg-surface-medium p-5 shadow-xs sm:p-6">
    <div className="flex flex-wrap items-start justify-between gap-3">
      <div className="min-w-0">
        <h2 className="text-2xl font-medium text-title">{v.title}</h2>
        <p className="text-sm text-description">{v.subtitle}</p>
      </div>
      {canWrite && <Button variant="primary" onClick={() => setEditing('new')}><Plus />{v.add}</Button>}
    </div>
    <Callout>{v.precedence}</Callout>
    {!canWrite && <Callout>{v.viewer}</Callout>}
    {affected && <RedeployAffected org={org} title={affected.key} affected={affected.items} canWrite={canWrite} onDone={() => setAffected(null)} />}
    {list.isError && <ErrorState error={list.error} onRetry={() => void list.refetch()} />}
    {list.data?.items.length === 0 && <EmptyState icon={KeyRound} title={v.emptyTitle} body={v.emptyBody} className="border-0 bg-transparent py-8" />}
    <ul className="flex flex-col divide-y divide-border-light">
      {list.data?.items.map((x) => <li key={x.id} data-testid={`org-variable-${x.key}`} className="flex flex-wrap items-center justify-between gap-3 py-3">
        <div className="flex min-w-0 flex-col gap-1">
          <Mono className="font-medium text-title">{x.key}</Mono>
          <div className="flex flex-wrap gap-1.5">
            {x.production && <Badge>{v.production}</Badge>}
            {x.previews && <Badge tone="warn">{v.previews}</Badge>}
            {x.build_time && <Badge tone="outline">{v.buildTime}</Badge>}
            <Badge tone="outline">{x.project_ids.length === 0 && x.service_ids.length === 0 ? v.scopeAll
              : x.service_ids.length === 0 ? x.project_ids.map(projectName).join(', ') : v.scopeSummary(x.project_ids.length, x.service_ids.length)}</Badge>
          </div>
        </div>
        <div className="flex items-center gap-2">
          <SavedVariable key={`${org}:${x.id}:${x.updated_at}:${canWrite}`} org={org} env="" variable={x} allowed={canWrite}
            reveal={(signal) => api.revealOrgVariable(org, x.id, signal)} />
          {canWrite && <>
            <Button size="icon-sm" variant="ghost" aria-label={`${v.edit} ${x.key}`} onClick={() => setEditing(x)}><Pencil /></Button>
            <Button size="icon-sm" variant="danger-ghost" aria-label={`${v.remove} ${x.key}`} onClick={() => setRemoving(x)}><Trash2 /></Button>
          </>}
        </div>
      </li>)}
    </ul>
    {editing && <OrgVariableDialog key={typeof editing === 'string' ? editing : editing.id} org={org} projects={projects.data?.items ?? []}
      variable={editing === 'new' ? undefined : editing} onClose={() => setEditing(null)}
      onSaved={(key, items) => { setEditing(null); setAffected({ key, items }) }} />}
    {removing && <ConfirmDialog open danger title={`${v.remove} ${removing.key}`} body={v.removeBody(removing.key)} loading={remove.isPending}
      onOpenChange={(open) => !open && setRemoving(null)} onConfirm={() => remove.mutate(removing)} />}
  </section>
}

function OrgVariableDialog({ org, projects, variable, onClose, onSaved }: {
  org: string
  projects: Project[]
  variable?: OrgVariable
  onClose: () => void
  onSaved: (key: string, affected: OrgVariableTarget[]) => void
}) {
  const t = useT(); const v = useOrgVariablesText(); const qc = useQueryClient()
  const [form, setForm] = React.useState<OrgVariableForm>(() => formOf(variable))
  const [attempted, setAttempted] = React.useState(false)
  const err = formError(form, variable)
  const set = (p: Partial<OrgVariableForm>) => setForm((f) => ({ ...f, ...p }))
  const save = useMutation({
    mutationFn: () => variable ? api.updateOrgVariable(org, variable.id, inputOf(form, variable)) : api.createOrgVariable(org, inputOf(form)),
    // The body carries a plain value: never keep it in the mutation cache.
    gcTime: 0,
    onSuccess: (r) => {
      setForm((f) => ({ ...f, value: '' }))
      void qc.invalidateQueries({ queryKey: qk.orgVariables(org) })
      void qc.invalidateQueries({ queryKey: ['org', org, 'org-variables', 'inherited'] })
      toast(v.saved)
      onSaved(r.variable.key, r.affected)
    },
    onError: (e) => toastError(t, e),
  })
  const toggle = (list: string[], id: string, on: boolean) => on ? [...new Set([...list, id])] : list.filter((x) => x !== id)
  return <Dialog open onOpenChange={(o) => !o && onClose()}>
    <DialogContent title={variable ? `${v.edit} ${variable.key}` : v.add} description={v.subtitle}
      footer={<>
        <Button onClick={onClose}>{t.common.cancel}</Button>
        <Button variant="primary" loading={save.isPending} onClick={() => { setAttempted(true); if (!err) save.mutate() }}>{t.common.save}</Button>
      </>}>
      <div className="flex flex-col gap-4">
        <Field label={v.key} error={attempted && err === 'key' ? v.keyInvalid : undefined}>
          <Input aria-label={v.key} className="font-mono" placeholder="DATABASE_URL" disabled={!!variable} value={form.key}
            onChange={(e) => set({ key: e.target.value.replace(/[^A-Za-z0-9_]/g, '_') })} />
        </Field>
        <Field label={v.value} hint={variable ? v.valueKeep : undefined} error={attempted && err === 'value' ? v.valueRequired : undefined}>
          <VariableValueInput compact value={form.value} onChange={(value) => set({ value })} aria-label={v.value} placeholder={variable ? `••••${variable.last4}` : ''} />
        </Field>
        <fieldset className="flex flex-col gap-2">
          <legend className="mb-1 text-base font-medium text-title">{v.scope}</legend>
          <label className="inline-flex items-center gap-2 text-sm"><Switch aria-label={v.production} checked={form.production} onCheckedChange={(production) => set({ production })} />{v.production}</label>
          <label className="inline-flex items-center gap-2 text-sm"><Switch aria-label={v.previews} checked={form.previews} onCheckedChange={(previews) => set({ previews })} />{v.previews}</label>
          <p className="text-xs text-description">{v.previewsHint}</p>
          {attempted && err === 'class' && <p className="text-sm text-danger-fg">{v.classRequired}</p>}
          <label className="inline-flex items-center gap-2 text-sm"><Switch aria-label={v.buildTime} checked={form.build_time} onCheckedChange={(build_time) => set({ build_time })} />{v.buildTime}</label>
          <p className="text-xs text-description">{v.buildTimeHint}</p>
        </fieldset>
        <fieldset className="flex flex-col gap-2">
          <label className="inline-flex items-center gap-2 text-sm">
            <Checkbox type="checkbox" className="size-4 accent-[var(--primary)]" checked={form.allProjects} onChange={(e) => set({ allProjects: e.target.checked })} />{v.scopeAll}
          </label>
          {!form.allProjects && <div className="max-h-64 divide-y divide-border-light overflow-y-auto rounded-lg border border-border-light bg-fill-weak scrollbar-thin">
            {projects.map((p) => <ProjectScope key={p.id} org={org} project={p} form={form}
              onProject={(on) => set({ project_ids: toggle(form.project_ids, p.id, on) })}
              onService={(id, on) => set({ service_ids: toggle(form.service_ids, id, on) })} />)}
          </div>}
          {attempted && err === 'scope' && <p className="text-sm text-danger-fg">{v.scopeSelected}</p>}
        </fieldset>
      </div>
    </DialogContent>
  </Dialog>
}

function ProjectScope({ org, project, form, onProject, onService }: {
  org: string
  project: Project
  form: OrgVariableForm
  onProject: (on: boolean) => void
  onService: (id: string, on: boolean) => void
}) {
  const whole = form.project_ids.includes(project.id)
  const services = useQuery({ ...q.services(org, project.id), enabled: !whole })
  return <div className="px-3 py-2">
    <label className="flex min-h-8 items-center gap-3 text-sm font-medium text-title">
      <Checkbox type="checkbox" className="size-4 accent-[var(--primary)]" aria-label={project.name} checked={whole} onChange={(e) => onProject(e.target.checked)} />{project.name}
    </label>
    {!whole && <div className="ml-7 flex flex-col">
      {(services.data?.items ?? []).filter((s) => s.source.type !== 'database').map((s) => <label key={s.id} className="flex min-h-8 items-center gap-3 text-sm text-subtitle">
        <Checkbox type="checkbox" className="size-4 accent-[var(--primary)]" aria-label={`${project.name} / ${s.name}`} checked={form.service_ids.includes(s.id)} onChange={(e) => onService(s.id, e.target.checked)} />{s.name}
      </label>)}
    </div>}
  </div>
}

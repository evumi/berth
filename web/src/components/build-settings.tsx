import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { api } from '@/lib/api'
import { qk } from '@/lib/queries'
import type { Build, Service } from '@/lib/types'
import { useT } from '@/i18n'
import { can, toastError, useOrgRole } from './shell'
import { BuildIntegrationChecklist } from './build-integration'
import { Button } from './ui/button'
import { Field, Input } from './ui/input'
import { Callout, toast } from './ui/feedback'

export function BuildSettings({ org, svc }: { org: string; svc: Service }) {
  const t = useT(); const b = t.remoteBuild
  const role = useOrgRole(org); const owner = can(role, 'owner'); const member = can(role, 'member')
  const qc = useQueryClient()
  const a = svc.build?.actions
  const [executor, setExecutor] = React.useState<Build['executor']>(svc.build?.executor || 'berth')
  const [mode, setMode] = React.useState(svc.production_deploy || 'auto')
  const [workflow, setWorkflow] = React.useState(a?.workflow || '.github/workflows/berth-build.yml')
  const [labels, setLabels] = React.useState(a?.runs_on.labels?.join(', ') || 'ubuntu-latest')
  const [group, setGroup] = React.useState(a?.runs_on.group || '')
  const [image, setImage] = React.useState(a?.image_repository || '')
  const [credential, setCredential] = React.useState(a?.registry_credential_id || '')
  const [timeout, setTimeout] = React.useState(a?.timeout_minutes || 60)
  const [fork, setFork] = React.useState(!!a?.allow_fork_on_self_hosted)
  const credentials = useQuery({ queryKey: qk.registryCredentials(org), queryFn: () => api.registryCredentials(org), enabled: owner })
  const save = useMutation({
    mutationFn: () => api.updateService(org, svc.id, {
      production_deploy: mode,
      ...(owner ? { build: { executor, ...(executor === 'github_actions' ? { actions: {
        trigger: 'dispatch' as const, workflow: workflow.trim(), runs_on: { labels: labels.split(',').map(s => s.trim()).filter(Boolean), group: group.trim() },
        image_repository: image.trim(), registry_credential_id: credential, timeout_minutes: timeout, allow_fork_on_self_hosted: fork,
      } } : {}) } } : {}),
    }),
    onSuccess: (s) => { qc.setQueryData(qk.service(org, svc.id), s); void qc.invalidateQueries({ queryKey: qk.production(org, svc.id) }); void qc.invalidateQueries({ queryKey: qk.buildIntegration(org, svc.id) }); void qc.invalidateQueries({ queryKey: qk.buildWorkflow(org, svc.id) }); toast(t.settings.saveOk) },
    onError: (e) => toastError(t, e),
  })
  const selectClass = 'h-9 w-full rounded-md border border-border-light bg-surface-medium px-3 text-sm disabled:opacity-50'
  return <section className="flex flex-col gap-5 rounded-lg bg-surface-medium p-5 shadow-xs sm:p-6">
    <h2 className="text-2xl font-medium text-title">{b.title}</h2>
    <Field label={b.production}><select className={selectClass} aria-label={b.production} disabled={!member} value={mode} onChange={e => setMode(e.target.value as 'auto' | 'manual')}><option value="auto">{b.auto}</option><option value="manual">{b.manual}</option></select></Field>
    <Field label={b.executor}><select className={selectClass} aria-label={b.executor} disabled={!owner} value={executor} onChange={e => setExecutor(e.target.value as Build['executor'])}><option value="berth">{b.berth}</option><option value="github_actions">{b.actions}</option></select></Field>
    {!owner && <Callout>{b.owner}</Callout>}
    {executor === 'github_actions' && <div className="grid gap-5 sm:grid-cols-2">
      <Field label={b.workflow}><Input aria-label={b.workflow} disabled={!owner} value={workflow} onChange={e => setWorkflow(e.target.value)} /></Field>
      <Field label={b.image}><Input aria-label={b.image} disabled={!owner} value={image} onChange={e => setImage(e.target.value)} /></Field>
      <Field label={b.labels}><Input aria-label={b.labels} disabled={!owner} value={labels} onChange={e => setLabels(e.target.value)} /></Field>
      <Field label={b.group}><Input aria-label={b.group} disabled={!owner} value={group} onChange={e => setGroup(e.target.value)} /></Field>
      <Field label={b.credential}><select className={selectClass} aria-label={b.credential} disabled={!owner || credentials.isError} value={credential} onChange={e => setCredential(e.target.value)}><option value="">{b.none}</option>{credential && !credentials.data?.items.some(c => c.id === credential) && <option value={credential}>{credential}</option>}{credentials.data?.items.map(c => <option key={c.id} value={c.id}>{c.name} · {c.server}</option>)}</select></Field>
      <Field label={b.timeout}><Input aria-label={b.timeout} type="number" min={5} max={360} disabled={!owner} value={timeout} onChange={e => setTimeout(Number(e.target.value))} /></Field>
      <label className="flex items-center gap-2 text-sm sm:col-span-2"><input type="checkbox" disabled={!owner} checked={fork} onChange={e => setFork(e.target.checked)} />{b.fork}</label>
      {fork && <div className="sm:col-span-2"><Callout tone="warn">{b.forkHint}</Callout></div>}
    </div>}
    {owner && executor === 'github_actions' && <BuildIntegrationChecklist org={org} service={svc.id} />}
    {member && <div className="flex justify-end"><Button type="button" variant="primary" loading={save.isPending} disabled={owner && executor === 'github_actions' && (!Number.isInteger(timeout) || timeout < 5 || timeout > 360)} onClick={() => save.mutate()}>{t.common.save}</Button></div>}
  </section>
}

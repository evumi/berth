import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { useQuery } from '@tanstack/react-query'
import { Building2, RotateCw } from 'lucide-react'
import { api } from '@/lib/api'
import { qk } from '@/lib/queries'
import { redeployTargets } from '@/lib/org-variables'
import type { Environment, OrgVariableTarget, Service } from '@/lib/types'
import { useT } from '@/i18n'
import { useOrgVariablesText } from '@/i18n/org-variables'
import { toastError } from '@/components/toast-error'
import { Mono } from '@/components/common'
import { SavedVariable } from '@/components/saved-variable'
import { SEC_HEAD } from '@/components/project-settings'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardHeader } from '@/components/ui/card'
import { Callout, toast } from '@/components/ui/feedback'

/** Lists the services an org variable change reaches and redeploys them with the existing
 * deployment API (mode redeploy: the live image with the new variables). */
export function RedeployAffected({ org, title, affected, canWrite, onDone }: {
  org: string
  title: string
  affected: OrgVariableTarget[]
  canWrite: boolean
  onDone: () => void
}) {
  const t = useT(); const v = useOrgVariablesText()
  const targets = redeployTargets(affected)
  const [busy, setBusy] = React.useState(false)
  async function redeploy() {
    setBusy(true)
    const results = await Promise.allSettled(targets.map((a) => api.deploy(org, a.service_id, { environment_id: a.environment_id, mode: 'redeploy' })))
    setBusy(false)
    const failed = results.filter((r) => r.status === 'rejected')
    const ok = results.length - failed.length
    if (ok > 0) toast(v.redeployed(ok))
    if (failed.length > 0) toastError(t, (failed[0] as PromiseRejectedResult).reason)
    if (failed.length === 0) onDone()
  }
  return <div role="region" aria-label={v.affectedTitle} className="flex flex-col gap-3 rounded-lg bg-fill-weak p-4">
    <div>
      <div className="font-medium text-title">{v.affectedTitle}: <Mono>{title}</Mono></div>
      <p className="text-sm text-description">{v.affectedBody}</p>
    </div>
    {affected.length === 0 ? <p className="text-sm text-subtitle">{v.affectedNone}</p> : <ul className="flex flex-col divide-y divide-border-light">
      {affected.map((a) => <li key={`${a.service_id}/${a.environment_id}`} className="flex flex-wrap items-center justify-between gap-2 py-2 text-sm">
        <span className="min-w-0 text-title">{a.project_name} / {a.service_name} <span className="text-description">· {a.environment_name}</span></span>
        <span className="flex gap-1.5">
          {!a.live && <Badge tone="outline">{v.notLive}</Badge>}
          {a.overridden_by && <Badge tone="warn">{v.overridden(a.overridden_by)}</Badge>}
        </span>
      </li>)}
    </ul>}
    <div className="flex flex-wrap justify-end gap-2">
      <Button size="sm" onClick={onDone}>{v.dismiss}</Button>
      {canWrite && targets.length > 0 && <Button size="sm" variant="primary" loading={busy} onClick={() => void redeploy()}><RotateCw />{v.redeployAll(targets.length)}</Button>}
    </div>
  </div>
}

/** Org variables a service inherits in the selected environment (metadata only). */
export function InheritedVariablesCard({ org, svc, env, canWrite }: { org: string; svc: Service; env: Environment; canWrite: boolean }) {
  const t = useT(); const v = useOrgVariablesText()
  const inherited = useQuery({ queryKey: qk.inheritedVariables(org, svc.id, env.id), queryFn: () => api.inheritedVariables(org, svc.id, env.id) })
  if (inherited.isPending || inherited.isError) return null
  const items = inherited.data.items
  return <Card data-testid="inherited-variables">
    <CardHeader className={SEC_HEAD} icon={<Building2 />} title={v.inheritedTitle} description={v.inheritedBody}
      actions={<Link to="/o/$org/settings/variables" params={{ org }} className="text-sm font-medium text-subtitle underline decoration-border underline-offset-4 hover:text-title">{v.manage}</Link>} />
    {items.length === 0 ? <p className="py-4 text-sm text-subtitle">{v.inheritedNone}</p> : <ul className="flex flex-col divide-y divide-border-light py-2">
      {items.map((it) => <li key={it.id} className="flex flex-wrap items-center justify-between gap-2 py-2">
        <span className="flex min-w-0 items-center gap-2">
          <Mono className={it.overridden_by ? 'text-sm text-description line-through' : 'text-sm text-title'}>{it.key}</Mono>
          {it.build_time && <Badge>{t.variables.buildTime}</Badge>}
          {it.overridden_by && <Badge tone="warn">{v.overridden(it.overridden_by)}</Badge>}
        </span>
        <SavedVariable key={`${org}:${it.id}:${it.updated_at}:${canWrite}`} org={org} env={env.id} variable={it} allowed={canWrite}
          reveal={(signal) => api.revealOrgVariable(org, it.id, signal)} />
      </li>)}
    </ul>}
    {env.kind === 'preview' && items.length === 0 && <div className="pb-4"><Callout>{v.previewsHint}</Callout></div>}
  </Card>
}

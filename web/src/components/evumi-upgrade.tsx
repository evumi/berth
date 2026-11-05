import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Network } from 'lucide-react'
import { api } from '@/lib/api'
import { secretInputProps } from '@/lib/form'
import { q, qk } from '@/lib/queries'
import type { Service, EvumiUpgrade, EvumiUpgradeChange, EvumiUpgradeRequest, EvumiUpgradeStep } from '@/lib/types'
import { cn } from '@/lib/utils'
import { useT } from '@/i18n'
import { can, toastError, useOrgRole } from '@/components/shell'
import { Mono } from '@/components/common'
import { ConfirmDialog } from '@/components/confirm'
import { SEC_BODY, SEC_FOOT, SEC_HEAD } from '@/components/project-settings'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardFooter, CardHeader } from '@/components/ui/card'
import { Checkbox, Field, Input } from '@/components/ui/input'
import { Callout, toast } from '@/components/ui/feedback'

// Defaults the server fills in for an empty value (templates.LeaseVariables).
const DEFAULTS: Record<string, string> = { EVUMI_OWNERSHIP: 'redis', EVUMI_S3_REGION: 'auto', EVUMI_S3_PREFIX: 'evumi' }
const SECRET = new Set(['EVUMI_S3_ACCESS_KEY_ID', 'EVUMI_S3_SECRET_ACCESS_KEY'])

const stateTone = { done: 'ok', next: 'progress', pending: 'neutral', blocked: 'warn' } as const

/** Evumi's app (integration) or analytics (DuckDB ownership protocol). */
export function isEvumiService(svc: Pick<Service, 'integration' | 'duckdb'>) {
  return svc.integration === 'evumi' || !!svc.duckdb?.handoff?.startsWith('evumi')
}

/**
 * The Evumi multi-node upgrade, shown in the settings of Evumi's own services. It covers both
 * services, so the API is per project (404 without an installation). Values typed here stay in component state and are cleared once a step runs.
 */
export function EvumiUpgradeCard({ org, project }: { org: string; project: string }) {
  const { data } = useQuery(q.templateUpgrade(org, project))
  if (!data) return null
  return <UpgradeCard org={org} project={project} u={data} />
}

function UpgradeCard({ org, project, u }: { org: string; project: string; u: EvumiUpgrade }) {
  const t = useT()
  const e = t.evumiUpgrade
  const qc = useQueryClient()
  const owner = can(useOrgRole(org), 'owner')
  const [vars, setVars] = React.useState<Record<string, string>>({})
  const [target, setTarget] = React.useState({ bucket: '', endpoint: '', region: 'auto', prefix: '', confirm: false })
  const [review, setReview] = React.useState<EvumiUpgradeChange | null>(null)
  // Optional steps (Redis members) never hold up the upgrade.
  const finished = u.steps.every((s) => s.state === 'done' || s.optional)

  const body = (step: EvumiUpgradeStep['id'], dry: boolean): EvumiUpgradeRequest => {
    const b: EvumiUpgradeRequest = { step, dry_run: dry }
    if (step === 'variables') b.variables = Object.fromEntries(Object.entries(vars).filter(([k, v]) => u.missing_variables.includes(k) && v.trim()).map(([k, v]) => [k, v.trim()]))
    if (step === 'analytics' && u.analytics_storage !== 'r2') {
      b.analytics = { bucket: target.bucket.trim(), endpoint: target.endpoint.trim(), region: target.region.trim(), prefix: target.prefix.trim(), confirm_migrated: target.confirm }
    }
    return b
  }
  const dry = useMutation({
    mutationFn: (step: EvumiUpgradeStep['id']) => api.runTemplateUpgrade(org, project, body(step, true)),
    onSuccess: (r) => setReview(r.change),
    onError: (err) => toastError(t, err),
  })
  const run = useMutation({
    mutationFn: (step: EvumiUpgradeStep['id']) => api.runTemplateUpgrade(org, project, body(step, false)),
    onSuccess: (r) => {
      qc.setQueryData(qk.templateUpgrade(org, project), r.upgrade)
      void qc.invalidateQueries({ queryKey: ['org', org, 'project', project] })
      setReview(null)
      setVars({})
      setTarget({ bucket: '', endpoint: '', region: 'auto', prefix: '', confirm: false })
      toast(r.change.deployment_id ? e.started : e.saved)
    },
    onError: (err) => {
      setReview(null)
      // A 409 means the page was stale: show the steps as they are now.
      void qc.invalidateQueries({ queryKey: qk.templateUpgrade(org, project) })
      toastError(t, err)
    },
  })

  const needsTarget = u.next === 'analytics' && u.analytics_storage !== 'r2'
  const canReview = owner && !!u.next && (!needsTarget || (target.confirm && !!target.bucket.trim() && !!target.endpoint.trim()))
  const stepName = (id: EvumiUpgradeStep['id']) => e.steps[id].name

  return (
    <Card>
      <CardHeader
        className={SEC_HEAD}
        icon={<Network />}
        title={
          <span className="flex flex-wrap items-center gap-2">
            {e.title}
            {u.release && <Badge tone="outline">{e.release(u.release.version)}</Badge>}
          </span>
        }
        description={e.description}
      />
      <CardBody className={cn(SEC_BODY, 'flex flex-col gap-5')}>
        {!u.release && !finished && <Callout>{e.noRelease}</Callout>}
        {finished && <Callout>{e.done}</Callout>}
        <ol className="flex flex-col gap-3">
          {u.steps.map((s, i) => (
            <li key={s.id} className="flex gap-3">
              <span
                className={cn(
                  'mt-0.5 grid size-6 shrink-0 place-items-center rounded-full border text-xs font-semibold tabular-nums',
                  s.state === 'done' ? 'border-success-border bg-success-bg text-success-fg' : s.state === 'next' ? 'border-primary text-title' : 'border-border-light text-description',
                )}
                aria-hidden
              >
                {i + 1}
              </span>
              <div className="min-w-0 flex-1">
                <div className="flex flex-wrap items-center gap-2">
                  <span className={cn('text-base font-medium', s.state === 'pending' ? 'text-description' : 'text-title')}>{e.steps[s.id].name}</span>
                  <Badge tone={stateTone[s.state]}>{e.states[s.state]}</Badge>
                  {s.optional && <Badge tone="outline">{e.optional}</Badge>}
                  {s.reason && <span className="font-desc text-xs text-description">{e.reasons[s.reason]}</span>}
                </div>
                <p className="font-desc text-sm text-description">{e.steps[s.id].hint}</p>
              </div>
              {s.optional && s.state === 'next' && s.id !== u.next && owner && (
                <Button size="sm" variant="secondary" className="self-start" loading={dry.isPending && dry.variables === s.id} onClick={() => dry.mutate(s.id)}>
                  {e.review}
                </Button>
              )}
            </li>
          ))}
        </ol>

        {u.next === 'variables' && owner && (
          <div className="flex flex-col gap-4">
            <h3 className="text-md font-medium text-title">{e.variables}</h3>
            <div className="grid gap-4 sm:grid-cols-2">
              {u.missing_variables
                .filter((k) => k !== 'EVUMI_OWNERSHIP')
                .map((k) => (
                  <Field key={k} label={<Mono>{k}</Mono>} htmlFor={`evu-${k}`} hint={DEFAULTS[k] ? e.defaultValue(DEFAULTS[k]) : undefined}>
                    <Input
                      id={`evu-${k}`}
                      type={SECRET.has(k) ? 'password' : 'text'}
                      {...secretInputProps}
                      placeholder={DEFAULTS[k]}
                      value={vars[k] ?? ''}
                      onChange={(ev) => setVars((x) => ({ ...x, [k]: ev.target.value }))}
                      className="font-mono"
                    />
                  </Field>
                ))}
            </div>
          </div>
        )}

        {needsTarget && owner && (
          <div className="flex flex-col gap-4">
            <Callout tone="warn" title={e.migrateTitle}>{e.migrate}</Callout>
            <div className="grid gap-4 sm:grid-cols-2">
              {(['bucket', 'endpoint', 'region', 'prefix'] as const).map((k) => (
                <Field key={k} label={t.settings.duckdb[k]} htmlFor={`evu-a-${k}`} hint={k === 'endpoint' ? t.settings.duckdb.endpointHint : k === 'prefix' ? t.settings.duckdb.prefixHint : undefined}>
                  <Input id={`evu-a-${k}`} value={target[k]} onChange={(ev) => setTarget((x) => ({ ...x, [k]: ev.target.value }))} className="font-mono" />
                </Field>
              ))}
            </div>
            <label className="flex items-center gap-2 text-base text-title">
              <Checkbox checked={target.confirm} onChange={(ev) => setTarget((x) => ({ ...x, confirm: ev.target.checked }))} />
              {e.confirmMigrated}
            </label>
          </div>
        )}
      </CardBody>
      {u.next && (
        <CardFooter className={SEC_FOOT}>
          <span className="min-w-0 font-desc text-sm text-description">{owner ? e.steps[u.next].name : e.ownerOnly}</span>
          {owner && (
            <Button size="sm" variant="primary" disabled={!canReview} loading={dry.isPending && dry.variables === u.next} onClick={() => dry.mutate(u.next as EvumiUpgradeStep['id'])}>
              {e.review}
            </Button>
          )}
        </CardFooter>
      )}
      <ConfirmDialog
        open={review != null}
        onOpenChange={(v) => !v && setReview(null)}
        title={review ? e.confirmTitle(stepName(review.step)) : ''}
        body={review && <ChangeList change={review} />}
        confirmLabel={e.run}
        loading={run.isPending}
        onConfirm={() => review && run.mutate(review.step as EvumiUpgradeStep['id'])}
      />
    </Card>
  )
}

function ChangeList({ change: c }: { change: EvumiUpgradeChange }) {
  const e = useT().evumiUpgrade.change
  const rows: [string, React.ReactNode][] = []
  if (c.image) rows.push([e.image, <Mono className="break-all">{c.image}</Mono>])
  if (c.replicas) rows.push([e.strategy, `${c.strategy} · ${e.replicas(c.replicas)}`])
  if (c.storage) rows.push([e.storage, c.storage])
  if (c.remove_volumes?.length) rows.push([e.removeVolumes, c.remove_volumes.join(', ')])
  if (c.add_variables?.length) rows.push([e.addVariables, c.add_variables.join(', ')])
  if (c.copy_variables) rows.push([e.copyVariables, Object.entries(c.copy_variables).map(([to, from]) => `${from} → ${to}`).join(', ')])
  return (
    <span className="flex flex-col gap-3">
      <span className="flex flex-col gap-1.5">
        {rows.map(([k, v]) => (
          <span key={k} className="flex flex-col">
            <span className="text-xs font-medium text-subtitle">{k}</span>
            <span className="font-mono text-xs text-body">{v}</span>
          </span>
        ))}
      </span>
      {c.service_id && <span>{e.deploys}</span>}
    </span>
  )
}

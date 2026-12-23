// Replica count of a service: a fixed number (applied on the next deployment, or right now) or
// automatic scaling, and the list of recent scale events.
import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Gauge, TriangleAlert } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { AUTOSCALE_MAX, autoscaleBlock, autoscaleProblem, sameAutoscale, toAutoscale, toAutoscaleForm, type AutoscaleField, type AutoscaleForm } from '@/lib/autoscale'
import { scaleActor } from '@/lib/release'
import type { Service } from '@/lib/types'
import { cn } from '@/lib/utils'
import { fmtDateTime, relTime, useLang, useT } from '@/i18n'
import { useReleaseText } from '@/i18n/release'
import { toastError } from '@/components/toast-error'
import { releaseToast } from '@/components/release'
import { useUserName } from '@/components/deployment'
import { Segmented } from '@/components/common'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { Callout, EmptyState, Skeleton, toast } from '@/components/ui/feedback'
import { Field, Input, Label } from '@/components/ui/input'

type Mode = 'fixed' | 'auto'

function useSavedService(org: string, svc: Service) {
  const qc = useQueryClient()
  return (s: Service) => {
    qc.setQueryData(qk.service(org, svc.id), s)
    void qc.invalidateQueries({ queryKey: qk.check(org, svc.id) })
    void qc.invalidateQueries({ queryKey: qk.services(org, svc.project_id) })
    void qc.invalidateQueries({ queryKey: ['org', org, 'service', svc.id, 'scale-events'] })
  }
}

/**
 * The replicas control of the service settings. `fixedInput` is the form's own number field;
 * `entered` is what it holds now, which "Apply now" sends.
 */
export function ServiceReplicas({
  org,
  svc,
  canWrite,
  production,
  envId,
  fixedInput,
  entered,
}: {
  org: string
  svc: Service
  canWrite: boolean
  /** Scaling in place changes production, so Apply now needs the production environment. */
  production: boolean
  /** The selected environment; its domains tell whether a request-rate target can be measured. */
  envId: string
  fixedInput: React.ReactNode
  entered: string
}) {
  const t = useT()
  const r = useReleaseText().scale
  const saved = useSavedService(org, svc)
  const block = autoscaleBlock(svc)
  const [mode, setMode] = React.useState<Mode>(svc.autoscale ? 'auto' : 'fixed')
  // Another tab (or the autoscaler's owner) turned it on or off: follow.
  React.useEffect(() => setMode(svc.autoscale ? 'auto' : 'fixed'), [svc.id, !!svc.autoscale])
  const count = Math.trunc(Number(entered))
  const valid = Number.isInteger(count) && count >= 1 && String(count) === entered.trim()
  const qc = useQueryClient()
  const qcRefresh = () =>
    Promise.all([
      qc.invalidateQueries({ queryKey: qk.service(org, svc.id) }),
      qc.invalidateQueries({ queryKey: ['org', org, 'service', svc.id, 'deployment-pages'] }),
      qc.invalidateQueries({ queryKey: ['org', org, 'service', svc.id, 'scale-events'] }),
    ])
  const apply = useMutation({
    mutationFn: () => api.scaleService(org, svc.id, count),
    onSuccess: () => {
      toast(r.applied(count))
      // The service's new count and the scale's bookkeeping deployment.
      void qcRefresh()
    },
    onError: (e) => releaseToast(t, e),
  })
  const off = useMutation({
    mutationFn: () => api.updateService(org, svc.id, { autoscale: null }),
    onSuccess: (s) => {
      saved(s)
      toast(r.turnedOff)
    },
    onError: (e) => toastError(t, e),
  })

  const fixed = (
    <div className="flex flex-col gap-3" data-testid="replicas-fixed">
      {svc.autoscale && (
        <Callout
          tone="warn"
          title={r.autoIsOn}
          action={
            canWrite ? (
              <Button type="button" size="sm" loading={off.isPending} onClick={() => off.mutate()}>
                {r.turnOff}
              </Button>
            ) : undefined
          }
        >
          {r.autoIsOnBody(svc.replicas)}
        </Callout>
      )}
      {/* The same two columns as the fields below. The button's column repeats the field's shape
          (a label line, then the control) so the button lines up with the input, not with the
          hint under it. */}
      <div className="grid gap-x-5 gap-y-3 sm:grid-cols-2">
        {fixedInput}
        {canWrite && !block && (
          <div className="flex flex-col items-start gap-1.5">
            <Label aria-hidden className="invisible max-sm:hidden">
              {r.applyNow}
            </Label>
            <Button type="button" size="lg" variant="secondary" loading={apply.isPending} disabled={!valid || !!svc.autoscale || !production} onClick={() => apply.mutate()}>
              {r.applyNow}
            </Button>
          </div>
        )}
      </div>
      {!block && <p className="font-desc text-xs text-description">{production ? r.fixedHint : r.previewHint}</p>}
    </div>
  )

  if (block) {
    return (
      <div className="flex flex-col gap-3">
        {fixed}
        <p className="flex items-start gap-1.5 font-desc text-xs text-description" data-testid="autoscale-blocked">
          <Gauge className="mt-0.5 size-3.5 shrink-0" />
          {r.blocked[block]}
        </p>
      </div>
    )
  }
  return (
    <div className="flex flex-col gap-3" data-testid="service-replicas">
      <div className="flex flex-wrap items-center gap-2">
        <Segmented
          size="sm"
          aria-label={t.wizard.replicasLabel}
          value={mode}
          onChange={(m) => canWrite && setMode(m)}
          options={[
            { value: 'fixed', label: r.fixed },
            { value: 'auto', label: r.automatic },
          ]}
        />
      </div>
      {mode === 'fixed' ? fixed : <AutoscaleEditor org={org} svc={svc} canWrite={canWrite} production={production} envId={envId} onSaved={saved} />}
    </div>
  )
}

function AutoscaleEditor({ org, svc, canWrite, production, envId, onSaved }: { org: string; svc: Service; canWrite: boolean; production: boolean; envId: string; onSaved: (s: Service) => void }) {
  const t = useT()
  const r = useReleaseText().scale
  const [f, setF] = React.useState<AutoscaleForm>(() => toAutoscaleForm(svc.autoscale))
  const key = JSON.stringify(svc.autoscale ?? null)
  React.useEffect(() => setF(toAutoscaleForm(svc.autoscale)), [key])
  const [tried, setTried] = React.useState(false)
  // The autoscaler measures the request rate at the ingress, so it needs a production domain.
  const domains = useQuery({ ...q.domains(org, svc.id, envId), enabled: production })
  const noDomain = production && domains.isSuccess && domains.data.items.length === 0
  const bad = autoscaleProblem(f)
  const dirty = !svc.autoscale || !sameAutoscale(svc.autoscale, f)
  const save = useMutation({
    mutationFn: () => api.updateService(org, svc.id, { autoscale: toAutoscale(f) }),
    onSuccess: (s) => {
      onSaved(s)
      toast(r.saved)
    },
    onError: (e) => toastError(t, e),
  })
  const err = (field: AutoscaleField) => (tried && bad === field ? r.problems[field] : undefined)
  const input = (name: keyof AutoscaleForm, label: string, field: AutoscaleField, opts: { hint?: string; min?: number; max?: number; optional?: boolean }) => (
    <Field label={label} hint={opts.hint} error={err(field)} htmlFor={`as-${name}`} optional={opts.optional ? t.common.optional : undefined}>
      <Input id={`as-${name}`} type="number" inputMode="numeric" min={opts.min} max={opts.max} step={1} disabled={!canWrite} value={f[name]} onChange={(e) => setF({ ...f, [name]: e.target.value })} aria-invalid={!!err(field)} />
    </Field>
  )
  return (
    <div className="flex flex-col gap-5" data-testid="autoscale-editor">
      <p className="font-desc text-sm text-description">{r.autoHint}</p>
      {svc.autoscale && (
        <p className="text-base text-title" data-testid="autoscale-current">{r.current(svc.replicas)}</p>
      )}
      <div className="grid gap-5 sm:grid-cols-2">
        {input('min', r.min, 'min', { min: 1, max: AUTOSCALE_MAX })}
        {input('max', r.max, 'max', { min: 1, max: AUTOSCALE_MAX })}
      </div>
      <div className="flex flex-col gap-3 border-t border-border-light pt-4">
        <div>
          <h3 className="text-base font-medium text-title">{r.targets}</h3>
          <p className={cn('font-desc text-sm', err('targets') ? 'text-danger-fg' : 'text-description')}>{err('targets') ?? r.targetsHint}</p>
        </div>
        <div className="grid gap-5 sm:grid-cols-3">
          {input('cpu', r.cpu, 'cpu', { hint: r.cpuHint, min: 10, max: 95, optional: true })}
          {input('memory', r.memory, 'memory', { hint: r.memoryHint, min: 10, max: 95, optional: true })}
          {input('qps', r.qps, 'qps', { hint: r.qpsHint, min: 1, max: 100000, optional: true })}
          {input('p95LatencyMs', r.p95Latency, 'p95LatencyMs', { hint: r.p95LatencyHint, min: 10, max: 60000, optional: true })}
          {input('inFlightPerReplica', r.inFlight, 'inFlightPerReplica', { hint: r.inFlightHint, min: 1, max: 10000, optional: true })}
        </div>
        {noDomain && (f.qps.trim() !== '' || f.p95LatencyMs.trim() !== '' || f.inFlightPerReplica.trim() !== '') && (
          <p className="flex items-start gap-1.5 font-desc text-sm text-warning-fg" data-testid="autoscale-no-domain">
            <TriangleAlert className="mt-0.5 size-3.5 shrink-0" />
            {r.qpsNeedsDomain}
          </p>
        )}
      </div>
      {canWrite && (
        <div className="flex justify-end">
          <Button
            type="button"
            variant="primary"
            disabled={!dirty}
            loading={save.isPending}
            onClick={() => {
              setTried(true)
              if (!bad) save.mutate()
            }}
          >
            {r.save}
          </Button>
        </div>
      )}
    </div>
  )
}

/** Recent changes of the replica count: time, from to, who and why. */
export function ScaleEvents({ org, service, environment }: { org: string; service: string; environment: string }) {
  const r = useReleaseText().events
  const lang = useLang()
  const userName = useUserName(org)
  const query = useQuery(q.scaleEvents(org, service, environment))
  const items = (query.data?.items ?? []).filter((e) => !e.environment_id || e.environment_id === environment)
  return (
    <section aria-label={r.title} data-testid="scale-events">
      {/* The tab names this list. */}
      <Card>
        {query.isPending ? (
          <div className="flex flex-col gap-3 py-2">
            <Skeleton className="h-5 w-full" />
            <Skeleton className="h-5 w-4/5" />
            <Skeleton className="h-5 w-2/3" />
          </div>
        ) : query.isError ? (
          <Callout tone="danger">{r.error}</Callout>
        ) : items.length === 0 ? (
          <EmptyState icon={Gauge} title={r.emptyTitle} body={r.emptyBody} />
        ) : (
          <ul className="divide-y divide-border-light border-t border-border-light">
            {items.map((e) => {
              const who = scaleActor(e.actor, userName)
              return (
                <li key={e.id} className={cn('grid grid-cols-[auto_minmax(0,1fr)] items-start gap-x-4 gap-y-1 py-3 last:pb-0 sm:grid-cols-[9rem_6rem_9rem_minmax(0,1fr)]')} data-blocked={e.blocked ? 'true' : undefined}>
                  <span className="font-desc text-sm text-description" title={fmtDateTime(lang, e.at)}>{relTime(lang, e.at)}</span>
                  <span className="text-base font-medium tabular-nums text-title">
                    {e.from} → {e.to}
                  </span>
                  <span className="font-desc text-sm text-subtitle">{who.auto ? r.autoscaler : who.name}</span>
                  <span className="col-span-2 min-w-0 font-desc text-sm text-body [overflow-wrap:anywhere] sm:col-span-1">
                    {e.blocked && <Badge tone="warn" className="mr-1.5">{r.blocked}</Badge>}
                    {e.reason}
                  </span>
                </li>
              )
            })}
          </ul>
        )}
      </Card>
    </section>
  )
}

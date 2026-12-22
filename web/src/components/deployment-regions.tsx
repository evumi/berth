import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Check, Info, MapPin } from 'lucide-react'
import { api, placementConflicts } from '@/lib/api'
import { qk } from '@/lib/queries'
import { errorText, useT } from '@/i18n'
import type { Messages } from '@/i18n/zh'
import type { Environment, PlacementConflict, PlacementPlan, PlacementWarning, ProjectCapabilities, RegionOption, Service } from '@/lib/types'
import { enginesLabel, engineName } from '@/lib/node-engine'
import { distribution, initRegions, isAuto, isDirty, needsDeploy, regionChoices, regionsReducer, runsOutside, type RegionsAction, type RegionsState } from '@/lib/regions'
import { cn } from '@/lib/utils'
import { toastError } from './toast-error'
import { SettingsCard } from './settings-card'
import { Button } from './ui/button'
import { Badge, Chip } from './ui/badge'
import { Callout, Skeleton, toast } from './ui/feedback'

type R = Messages['regions']

/** Debounced copy of a value: the placement check runs once the user stops clicking. */
function useDebounced<T>(value: T, ms: number): T {
  const [v, setV] = React.useState(value)
  React.useEffect(() => {
    const h = setTimeout(() => setV(value), ms)
    return () => clearTimeout(h)
  }, [value, ms])
  return v
}

/** Editor state for a saved list that may change on the server underneath. */
function useRegionsState(saved: readonly string[]): [RegionsState, React.Dispatch<RegionsAction>] {
  const [state, dispatch] = React.useReducer(regionsReducer, saved, initRegions)
  const key = saved.join(',')
  React.useEffect(() => dispatch({ type: 'server', saved: key ? key.split(',') : [] }), [key])
  return [state, dispatch]
}

export interface RegionsViewProps {
  title: string
  description: string
  state: RegionsState
  /** GET /regions; undefined while loading. */
  options?: RegionOption[]
  optionsError?: boolean
  canWrite: boolean
  /** Shown instead of the save bar to people who cannot change it. */
  readonlyNote?: string
  /** Where the saved list puts things now (GET placement); services only. */
  current?: PlacementPlan
  envName?: string
  /** POST placement/check for the unsaved selection. */
  check?: PlacementPlan
  checking?: boolean
  checkError?: string
  saving?: boolean
  /** Save the list and queue a deployment that applies it (a list whose check says a deployment is needed). */
  onSaveAndDeploy?: () => void
  /** Shown with "Redeploy to apply" (a link to the deploy action). */
  applyAction?: React.ReactNode
  /** `section`: a titled block inside another panel (the project Valkey) instead of a settings card. */
  frame?: 'card' | 'section'
  onToggle: (region: string) => void
  onAuto: () => void
  onReset: () => void
  onSave: () => void
}

/** The deployment regions card: Auto or an ordered region list, current placement and what saving would change. */
export function RegionsView(p: RegionsViewProps) {
  const t = useT()
  const r = t.regions
  const { state } = p
  const dirty = isDirty(state)
  const auto = isAuto(state.draft)
  const choices = regionChoices(p.options, state.saved, state.draft)
  // Unsaved: the check of the draft. Saved: the plan the saved list gives now.
  const plan = dirty ? p.check : p.current
  const blocked = dirty && p.check?.requirement === 'data_migration_required'
  const disabled = !p.canWrite || p.saving
  return (
    <Frame
      frame={p.frame ?? 'card'}
      title={p.title}
      description={p.description}
      footer={
        p.canWrite ? (
          <>
            <p className="flex items-center gap-1.5 font-desc text-sm text-description">
              <Info className="size-3.5 shrink-0" />
              {(p.current ?? plan)?.volume ? r.saveHintVolume : r.saveHint}
            </p>
            <div className="flex justify-end gap-2">
              <Button type="button" variant="ghost" disabled={!dirty || p.saving} onClick={p.onReset}>
                {r.revert}
              </Button>
              {p.onSaveAndDeploy && dirty && !blocked && needsDeploy(p.check?.requirement) && (
                <Button type="button" variant="secondary" disabled={p.checking || p.saving} onClick={p.onSaveAndDeploy} data-testid="regions-save-deploy">
                  {r.saveAndDeploy}
                </Button>
              )}
              <Button type="button" variant="primary" disabled={!dirty || blocked || p.checking} loading={p.saving} onClick={p.onSave} data-testid="regions-save">
                {r.save}
              </Button>
            </div>
          </>
        ) : p.readonlyNote ? (
          <p className="flex items-center gap-1.5 font-desc text-sm text-description">
            <Info className="size-3.5 shrink-0" />
            {p.readonlyNote}
          </p>
        ) : undefined
      }
    >
      <div className="flex flex-col gap-5" data-testid="deployment-regions">
        <button
          type="button"
          role="checkbox"
          aria-checked={auto}
          disabled={disabled}
          onClick={() => !auto && p.onAuto()}
          data-testid="regions-auto"
          className={cn(
            'flex items-start gap-2.5 rounded-lg border border-transparent bg-fill-weak px-3.5 py-2.5 text-left transition-[border-color,background-color] duration-100 hover:border-border hover:bg-fill disabled:cursor-not-allowed disabled:opacity-50 disabled:hover:border-transparent disabled:hover:bg-fill-weak',
            auto && 'border-primary bg-surface shadow-xs hover:border-primary hover:bg-surface',
          )}
        >
          <span className={cn('mt-0.5 grid size-4 shrink-0 place-items-center rounded-full border border-border', auto && 'border-primary')}>
            {auto && <span className="size-2 rounded-full bg-primary" />}
          </span>
          <span>
            <span className="block text-base font-medium text-title">{r.auto}</span>
            <span className="block font-desc text-xs text-description">{r.autoHint}</span>
          </span>
        </button>

        <div>
          <div className="mb-1.5 text-base font-medium text-title">{r.pick}</div>
          <p className="mb-2 font-desc text-xs text-description">{r.pickHint}</p>
          {p.optionsError ? (
            <Callout tone="danger">{r.regionsError}</Callout>
          ) : !p.options ? (
            <Skeleton className="h-16 w-full rounded-lg" />
          ) : !choices.length ? (
            <Callout>{r.noRegions}</Callout>
          ) : (
            <div role="group" aria-label={r.pick} className="grid gap-2 sm:grid-cols-2 lg:grid-cols-3">
              {choices.map((o) => {
                const at = state.draft.indexOf(o.region)
                const on = at >= 0
                const engines = enginesLabel(o.engines)
                return (
                  <button
                    key={o.region}
                    type="button"
                    role="checkbox"
                    aria-checked={on}
                    disabled={disabled}
                    onClick={() => p.onToggle(o.region)}
                    data-testid={`region-option-${o.region}`}
                    className={cn(
                      'flex items-center gap-2.5 rounded-lg border border-transparent bg-fill-weak px-3.5 py-2.5 text-left transition-[border-color,background-color] duration-100 hover:border-border hover:bg-fill disabled:cursor-not-allowed disabled:opacity-50 disabled:hover:border-transparent disabled:hover:bg-fill-weak',
                      on && 'border-primary bg-surface shadow-xs hover:border-primary hover:bg-surface',
                    )}
                  >
                    <span className={cn('grid size-5 shrink-0 place-items-center rounded-full border border-border text-xs font-semibold tabular-nums', on && 'border-primary bg-primary text-on-primary')}>
                      {on ? at + 1 : null}
                    </span>
                    <span className="min-w-0 flex-1">
                      <span className="block truncate font-mono text-base text-title">{o.region}</span>
                      {engines && (
                        // Visible text, not a tooltip: keyboard and touch users never see a title.
                        <span className="block font-desc text-xs text-description" data-testid={`region-engines-${o.region}`}>
                          {r.enginesHint(engines)}
                        </span>
                      )}
                    </span>
                    <Badge tone={o.available ? 'ok' : 'warn'} data-testid={`region-availability-${o.region}`} data-available={o.available}>
                      {o.available ? r.available : r.unavailable}
                    </Badge>
                  </button>
                )
              })}
            </div>
          )}
        </div>

        {!auto && (
          <div data-testid="regions-order">
            <div className="flex flex-wrap items-center gap-1.5">
              <span className="mr-1 font-desc text-sm text-subtitle">{r.order}</span>
              {state.draft.map((x, i) => (
                <Chip key={x} mono data-testid="regions-order-chip">
                  <span className="tabular-nums text-description">{i + 1}</span>
                  {x}
                </Chip>
              ))}
            </div>
            <p className="mt-1.5 font-desc text-xs text-description">{r.orderHint}</p>
          </div>
        )}

        {p.current && <CurrentPlacement r={r} plan={p.current} envName={p.envName} />}

        {state.conflicts && (
          <Callout tone="danger" title={r.saveFailedTitle}>
            <span className="block">{r.saveFailed}</span>
            <ConflictList r={r} conflicts={state.conflicts} testid="regions-save-conflicts" />
          </Callout>
        )}

        {dirty && p.checking && !p.check && <p className="font-desc text-sm text-description">{r.checking}</p>}
        {dirty && p.checkError && <Callout tone="danger" title={r.checkFailed}>{p.checkError}</Callout>}
        {/* Warnings describe the saved list too: a service that stays on its volume node must keep saying so after the save. */}
        {plan && (dirty || plan.requirement !== 'none' || (plan.mode === 'selected' && plan.warnings.length > 0)) && <PlanFeedback r={r} plan={plan} dirty={dirty} applyAction={p.applyAction} justSaved={!!state.savedNow} />}
        {/* Right after a save the placement may still be the old one: say it until the new plan says so too. */}
        {!dirty && state.savedNow && needsDeploy(state.savedNow.requirement) && !needsDeploy(plan?.requirement) && (
          <Callout tone="warn" title={r.applyTitle} action={p.applyAction}>{r.apply}</Callout>
        )}
      </div>
    </Frame>
  )
}

function Frame({ frame, title, description, footer, children }: { frame: 'card' | 'section'; title: string; description: string; footer?: React.ReactNode; children: React.ReactNode }) {
  if (frame === 'card')
    return (
      <SettingsCard icon={<MapPin />} title={title} description={description} footer={footer}>
        {children}
      </SettingsCard>
    )
  return (
    <section aria-labelledby="regions-title" className="mt-4 border-t border-border-light pt-4">
      <h4 id="regions-title" className="flex items-center gap-2 text-base font-medium text-title">
        <MapPin className="size-4 text-description" aria-hidden />
        {title}
      </h4>
      <p className="mb-3 mt-1 font-desc text-sm text-description">{description}</p>
      {children}
      {footer && <div className="mt-3 flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">{footer}</div>}
    </section>
  )
}

function CurrentPlacement({ r, plan, envName }: { r: R; plan: PlacementPlan; envName?: string }) {
  const rows = distribution(plan)
  const running = plan.instances.length > 0 || rows.some((x) => x.instances > 0)
  return (
    <div className="rounded-lg bg-fill-weak px-3.5 py-3" data-testid="regions-current">
      <div className="flex flex-wrap items-baseline justify-between gap-2">
        <span className="text-base font-medium text-title">{r.current}</span>
        <span className="font-desc text-xs text-description">
          {envName ? `${r.currentEnv(envName)} · ` : ''}
          {r.replicas(plan.replicas)}
        </span>
      </div>
      {running ? (
        <ul className="mt-2 flex flex-wrap gap-1.5">
          {rows.map((x) => (
            <li key={x.region || '-'} data-testid={`regions-current-${x.region || 'none'}`}>
              <Chip mono className={cn(x.outside && 'border-warning-border bg-warning-bg text-warning-fg')}>
                {x.region || r.noRegion} · {Object.keys(x.roles).length ? Object.entries(x.roles).map(([role, n]) => `${n} ${r.roles[role] ?? role}`).join(', ') : r.instances(x.instances)}
                {x.outside && <span className="font-sans">· {r.outside}</span>}
              </Chip>
            </li>
          ))}
        </ul>
      ) : (
        <p className="mt-1 font-desc text-sm text-description">{r.notRunning}</p>
      )}
      {plan.volume && (
        <p className={cn('mt-2 font-desc text-xs', plan.mode === 'selected' && !plan.volume.in_selection ? 'text-warning-fg' : 'text-description')} data-testid="regions-volume">
          {r.volume(plan.volume.node_name, plan.volume.region || r.noRegion, plan.volume.container_engine ? engineName(plan.volume.container_engine) : '')}
          {plan.mode === 'selected' && !plan.volume.in_selection && ` · ${r.volumeOutside}`}
        </p>
      )}
      {running && plan.mode === 'selected' && (
        <p className="mt-2 font-desc text-xs text-description" data-testid="regions-outside">
          {/* Volumes never move with a deployment: do not promise that the next one moves them in. */}
          {runsOutside(plan) ? (plan.volume && !plan.volume.in_selection ? r.someOutsideVolume : r.someOutside) : r.allInside}
        </p>
      )}
    </div>
  )
}

function ConflictList({ r, conflicts, testid }: { r: R; conflicts: PlacementConflict[]; testid: string }) {
  if (!conflicts.length) return null
  return (
    <ul className="mt-1.5 list-disc pl-4 text-sm" data-testid={testid}>
      {conflicts.map((c, i) => (
        <li key={`${c.environment_id}-${c.kind}-${c.node_name}-${i}`} data-kind={c.kind}>
          {r.conflict(r.conflictKinds[c.kind] ?? c.kind, c.environment_name || c.environment_id, c.node_name, c.region || r.noRegion)}
        </li>
      ))}
    </ul>
  )
}

export function warningText(r: R, w: PlacementWarning, plan: PlacementPlan): string {
  switch (w.code) {
    case 'replicas_below_regions':
      return r.warnings.replicas_below_regions(plan.replicas, plan.deployment_regions.length)
    case 'volume_single_region':
      return r.warnings.volume_single_region
    case 'region_unschedulable': {
      const names = plan.regions.filter((x) => x.selected && !x.available).map((x) => x.region)
      return names.length ? r.warnings.region_unschedulable(names.join(', ')) : r.warnings.region_unschedulable_generic
    }
    case 'region_arch_mismatch': {
      const names = plan.regions.filter((x) => x.selected && x.arch_mismatch).map((x) => x.region)
      return names.length && plan.image_arch ? r.warnings.region_arch_mismatch(names.join(', '), plan.image_arch) : w.message
    }
    case 'replication_member_limit':
      return r.warnings.replication_member_limit
    case 'dns_cross_region': {
      const dns = plan.dns ?? []
      if (!dns.length) return w.message
      const uniq = (xs: string[]) => [...new Set(xs)].join(', ')
      return r.warnings.dns_cross_region(dns.map((d) => d.host).join(', '), uniq(dns.flatMap((d) => d.points_to)), uniq(dns.flatMap((d) => d.recommended)))
    }
    default:
      return w.message
  }
}

function PlanFeedback({ r, plan, dirty, applyAction, justSaved }: { r: R; plan: PlacementPlan; dirty: boolean; applyAction?: React.ReactNode; justSaved: boolean }) {
  const req = plan.requirement
  return (
    <div className="flex flex-col gap-2" data-testid="regions-plan" data-requirement={req}>
      {req === 'none' && dirty && (
        <p className="flex items-center gap-1.5 font-desc text-sm text-success-fg">
          <Check className="size-3.5 shrink-0" />
          {plan.mode === 'auto' ? r.requirement.noneAuto : r.requirement.none}
        </p>
      )}
      {req === 'redeploy' &&
        (dirty ? (
          <Callout tone="info" title={r.requirement.redeployTitle}>{r.requirement.redeploy}</Callout>
        ) : (
          <Callout tone="warn" title={r.applyTitle} action={applyAction}>
            {justSaved ? r.apply : r.requirement.redeploy}
          </Callout>
        ))}
      {req === 'replication' && (
        <Callout tone="warn" title={dirty ? r.requirement.replicationTitle : r.applyTitle} action={dirty ? undefined : applyAction}>
          {r.requirement.replication}
        </Callout>
      )}
      {req === 'data_migration_required' && (
        <Callout tone="danger" title={r.requirement.migrationTitle}>
          <span className="block">{r.requirement.migration}</span>
          <ConflictList r={r} conflicts={plan.conflicts} testid="regions-plan-conflicts" />
        </Callout>
      )}
      {plan.mode === 'selected' &&
        // One line per code: region_unschedulable may come once per region, and its text names them all.
        plan.warnings.filter((w, i) => plan.warnings.findIndex((x) => x.code === w.code) === i).map((w, i) => (
          <Callout key={`${w.code}-${i}`} tone="warn">
            <span data-testid={`regions-warning-${w.code}`}>{warningText(r, w, plan)}</span>
          </Callout>
        ))}
    </div>
  )
}

/** Service settings: the service's deployment regions, its placement in the viewed environment and the check of an unsaved list. */
export function ServiceDeploymentRegions({ org, svc, env, canWrite }: { org: string; svc: Service; env: Environment; canWrite: boolean }) {
  const t = useT()
  const qc = useQueryClient()
  const saved = svc.deployment_regions ?? []
  const [state, dispatch] = useRegionsState(saved)
  const options = useQuery({ queryKey: qk.regions(org), queryFn: () => api.regions(org), refetchInterval: 30_000 })
  const current = useQuery({ queryKey: qk.placement(org, svc.id, env.id), queryFn: () => api.placement(org, svc.id, env.id), refetchInterval: 15_000 })
  const draft = useDebounced(state.draft, 400)
  const wantCheck = canWrite && isDirty(state) && draft.join(',') === state.draft.join(',')
  const check = useQuery({
    queryKey: qk.placementCheck(org, svc.id, env.id, draft),
    queryFn: ({ signal }) => api.checkPlacement(org, svc.id, { deployment_regions: draft, environment_id: env.id }, signal),
    enabled: wantCheck,
    retry: false,
    staleTime: 10_000,
  })
  const save = useMutation({
    mutationFn: (regions: string[]) => api.updateService(org, svc.id, { deployment_regions: regions }),
    onSuccess: (s, regions) => {
      qc.setQueryData(qk.service(org, svc.id), s)
      dispatch({ type: 'saved', saved: s.deployment_regions ?? regions, requirement: check.data?.requirement })
      void qc.invalidateQueries({ queryKey: qk.placement(org, svc.id, env.id) })
      void qc.invalidateQueries({ queryKey: qk.check(org, svc.id) })
      toast(t.regions.saved)
    },
    onError: (e) => {
      const conflicts = placementConflicts(e)
      if (conflicts) dispatch({ type: 'conflicts', conflicts })
      else toastError(t, e)
    },
  })
  const deploy = useMutation({
    mutationFn: () => api.deploy(org, svc.id, { environment_id: env.id, mode: 'redeploy' }),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: ['org', org, 'service', svc.id] })
      toast(t.regions.deployQueued)
    },
    onError: (e) => toastError(t, e),
  })
  const fresh = check.data && draft.join(',') === state.draft.join(',') ? check.data : undefined
  return (
    <RegionsView
      title={t.regions.title}
      description={t.regions.description}
      state={state}
      options={options.data?.items}
      optionsError={options.isError}
      canWrite={canWrite}
      readonlyNote={t.regions.readonly}
      current={current.data}
      envName={env.name}
      check={isDirty(state) ? fresh : undefined}
      checking={isDirty(state) && canWrite && !check.isError && (!fresh || check.isFetching)}
      checkError={isDirty(state) && check.isError ? errorText(t, check.error) : undefined}
      saving={save.isPending || deploy.isPending}
      applyAction={
        <span className="flex flex-wrap gap-2">
          {canWrite && (
            <Button type="button" size="sm" variant="primary" loading={deploy.isPending} onClick={() => deploy.mutate()} data-testid="regions-deploy-now">
              {t.regions.deployNow}
            </Button>
          )}
          <Button asChild size="sm">
            <Link to="/o/$org/services/$service/deployments" params={{ org, service: svc.id }} search={{ env: env.id }}>
              {t.regions.applyAction}
            </Link>
          </Button>
        </span>
      }
      // The deployment is queued only once the list is saved: a failed save deploys nothing.
      onSaveAndDeploy={() => save.mutate(state.draft, { onSuccess: () => deploy.mutate() })}
      onToggle={(region) => dispatch({ type: 'toggle', region })}
      onAuto={() => dispatch({ type: 'auto' })}
      onReset={() => dispatch({ type: 'reset' })}
      onSave={() => save.mutate(state.draft)}
    />
  )
}

/** Project capabilities: the same control for the project Valkey (owners; no placement check endpoint). */
export function ValkeyDeploymentRegions({ org, project, caps, isOwner }: { org: string; project: string; caps: ProjectCapabilities; isOwner: boolean }) {
  const t = useT()
  const qc = useQueryClient()
  const saved = caps.valkey.deployment_regions ?? []
  const [state, dispatch] = useRegionsState(saved)
  const options = useQuery({ queryKey: qk.regions(org), queryFn: () => api.regions(org), refetchInterval: 30_000 })
  const save = useMutation({
    mutationFn: (regions: string[]) => api.setValkeyRegions(org, project, regions),
    onSuccess: (c, regions) => {
      qc.setQueryData(qk.capabilities(org, project), c)
      dispatch({ type: 'saved', saved: c.valkey.deployment_regions ?? regions })
      toast(t.regions.savedValkey)
    },
    onError: (e) => {
      const conflicts = placementConflicts(e)
      if (conflicts) dispatch({ type: 'conflicts', conflicts })
      else toastError(t, e)
    },
    onSettled: () => void qc.invalidateQueries({ queryKey: qk.capabilities(org, project) }),
  })
  // Panels before deployment regions do not report the field: nothing to show.
  if (caps.valkey.deployment_regions === undefined || caps.valkey.status === 'none') return null
  return (
    <RegionsView
      title={t.regions.valkeyTitle}
      description={t.regions.valkeyDescription}
      state={state}
      options={options.data?.items}
      optionsError={options.isError}
      frame="section"
      canWrite={isOwner}
      readonlyNote={t.regions.ownersOnly}
      saving={save.isPending}
      onToggle={(region) => dispatch({ type: 'toggle', region })}
      onAuto={() => dispatch({ type: 'auto' })}
      onReset={() => dispatch({ type: 'reset' })}
      onSave={() => save.mutate(state.draft)}
    />
  )
}

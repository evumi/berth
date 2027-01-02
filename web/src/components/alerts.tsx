import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { useInfiniteQuery, useMutation, useQueries, useQuery, useQueryClient } from '@tanstack/react-query'
import { BellOff, BellRing, Check, CircleCheck, Pencil, Plus, Siren, Trash2 } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import {
  REPEAT_OPTIONS,
  groupRules,
  incidentDurationMs,
  ruleForm,
  ruleParams,
  ruleScope,
  validateRuleForm,
  windowMinutes,
  windowScale,
  type AlertIncident,
  type AlertKindInfo,
  type AlertRule,
  type AlertRuleInput,
  type AlertSilence,
  type AlertSilenceInput,
  type IncidentState,
  type RuleForm,
  type RuleFormErrors,
} from '@/lib/alerts'
import { normalizeRole, type Environment, type List } from '@/lib/types'
import { fromLocalInput, toLocalInput } from '@/lib/release'
import { cn } from '@/lib/utils'
import { errorText, fmtDateTime, localeFor, relTime, useLang, useT, type Lang } from '@/i18n'
import type { Messages } from '@/i18n/zh'
import {
  can,
  canManageAnyMonitorsOrSilences,
  canManageMonitorsOrSilences,
  effectiveProjectRoleFor,
  useOrgMembership,
  useOrgRole,
} from '@/components/shell'
import { toastError } from '@/components/toast-error'
import { ErrorState, Segmented } from '@/components/common'
import { ConfirmDialog } from '@/components/confirm'
import { ListSkeleton } from '@/components/loading-skeleton'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { DatePicker, splitLocal } from '@/components/ui/date-picker'
import { Field, Input, NativeSelect } from '@/components/ui/input'
import { Switch } from '@/components/ui/menu'
import { Callout, EmptyState, toast } from '@/components/ui/feedback'
import { Pagination, useCursorPagination } from '@/components/ui/pagination'
import { TimeSelect } from '@/components/ui/time-select'

// ---------- formatting ----------

/** A rule window: whole hours as hours, under a minute as seconds, otherwise minutes. */
export function fmtWindow(t: Messages, seconds: number): string {
  // A window that is not whole minutes (the kinds with a 15 s step) is said in seconds: 90 s
  // rounded to "2 minutes" would not be the rule that was saved.
  if (seconds < 60 || seconds % 60 !== 0) return t.common.seconds(seconds)
  if (seconds >= 3600 && seconds % 3600 === 0) return t.common.hours(seconds / 3600)
  return t.common.minutes(seconds / 60)
}

/** A span of time at a readable precision (incident durations). */
export function fmtSpan(t: Messages, ms: number): string {
  const s = Math.max(0, Math.round(ms / 1000))
  if (s < 60) return t.common.seconds(s)
  const m = Math.floor(s / 60)
  if (m < 60) return t.common.minutes(m)
  const h = Math.floor(m / 60)
  if (h < 24) return m % 60 ? `${t.common.hours(h)} ${t.common.minutes(m % 60)}` : t.common.hours(h)
  const d = Math.floor(h / 24)
  return h % 24 ? `${t.common.days(d)} ${t.common.hours(h % 24)}` : t.common.days(d)
}

function fmtNum(lang: Lang, n: number): string {
  return new Intl.NumberFormat(localeFor(lang), { maximumFractionDigits: 2 }).format(n)
}

export function kindName(t: Messages, kind: string): string {
  return t.alerts.kinds[kind]?.name ?? t.alerts.unknownKind(kind)
}

function ruleSummary(t: Messages, lang: Lang, info: AlertKindInfo, r: Pick<AlertRule, 'threshold' | 'window_seconds' | 'min_requests'>): string {
  const sum = t.alerts.summary[info.kind]
  if (!sum) return ''
  return sum(fmtNum(lang, r.threshold), r.window_seconds ? fmtWindow(t, r.window_seconds) : '', fmtNum(lang, r.min_requests))
}

function repeatLabel(t: Messages, seconds: number): string {
  return t.alerts.repeatOptions[seconds] ?? t.alerts.repeat.every(fmtWindow(t, seconds))
}

export function incidentValue(t: Messages, lang: Lang, i: Pick<AlertIncident, 'kind' | 'value' | 'threshold' | 'detail'>): string {
  const v = t.alerts.incidents.value
  switch (i.kind) {
    case 'crash_loop':
      return v.crash_loop(i.value, i.threshold)
    case 'oom':
      return v.oom(i.value)
    case 'waf_ban':
      return v.waf_ban(i.value, i.threshold)
    case 'health_check':
      return v.health_check(fmtSpan(t, i.value * 1000))
    case 'uptime':
      return v.uptime(i.value)
    case 'otel_p95_latency':
      return v.ms(fmtNum(lang, i.value), fmtNum(lang, i.threshold))
    case 'otel_dropped':
      return v.otel_dropped(fmtNum(lang, i.value), fmtNum(lang, i.threshold))
    case 'error_new':
      return v.error_new(fmtNum(lang, i.value))
    case 'error_spike':
      return v.error_spike(fmtNum(lang, i.value), fmtNum(lang, i.threshold))
    case 'node_offline':
      return v.node_offline(fmtSpan(t, i.value * 1000))
    case 'node_flapping':
      return v.node_flapping(i.value, i.threshold)
    case 'mesh_control_down':
      return v.mesh_control_down(fmtSpan(t, i.value * 1000))
    case 'mesh_version_conflict':
      return v.mesh_version_conflict
    case 'mesh_cert_expiring':
    case 'mesh_api_key_expiring':
      // Whole days, rounded down like the notices.
      return i.value < 0 ? v.mesh_expired : v.mesh_days_left(Math.floor(i.value), i.threshold)
    case 'mesh_upgrade_failed':
      return v.mesh_upgrade_failed
    case 'edge_no_backend': {
      // Which ingress it was is the first thing to know: it names the link.
      const nodes = (i.detail?.ingress_nodes ?? []).map((n) => n.name || n.id).join(', ')
      return nodes ? v.edge_no_backend_on(nodes, fmtSpan(t, i.value * 1000)) : v.edge_no_backend(fmtSpan(t, i.value * 1000))
    }
    case 'storage_member_offline':
      return v.storage_member_offline
    case 'storage_no_quorum':
      return v.storage_no_quorum(i.value, i.threshold)
    case 'storage_no_leader':
      return v.storage_no_leader
    case 'storage_repair':
      return v.storage_repair(i.value)
    case 'storage_disk':
      return v.storage_disk(fmtNum(lang, i.value), fmtNum(lang, i.threshold))
    case 'storage_amplification':
      return v.storage_amplification(fmtNum(lang, i.value))
    case 'autoscale_blocked':
      return v.autoscale_blocked(i.value)
    case 'autoscale_at_max':
      return v.autoscale_at_max(i.value, i.threshold)
    default:
      return v.percent(fmtNum(lang, i.value), fmtNum(lang, i.threshold))
  }
}

// ---------- names of the things rules point at ----------

export interface OrgCatalog {
  projects: { id: string; name: string }[]
  project: (id: string) => string | undefined
  service: (id: string) => { name: string; project_id: string } | undefined
  servicesOf: (project: string) => { id: string; name: string }[]
  envsOf: (project: string) => Environment[]
  env: (id: string) => Environment | undefined
}

/** Projects, services and environments of the org, for scope pickers and labels. */
export function useOrgCatalog(org: string): OrgCatalog {
  const projects = useQuery(q.projects(org))
  const ids = projects.data?.items.map((p) => p.id) ?? []
  const services = useQueries({ queries: ids.map((p) => ({ ...q.services(org, p), refetchInterval: false as const })) })
  const envs = useQueries({ queries: ids.map((p) => ({ ...q.environments(org, p), refetchInterval: false as const })) })
  const svcData = services.map((s) => s.data)
  const envData = envs.map((e) => e.data)
  // A fixed-size dependency: the number of projects changes the number of queries.
  const version = [...services, ...envs].map((r) => r.dataUpdatedAt).join(',')
  return React.useMemo(() => {
    const ps = projects.data?.items ?? []
    const svcs = svcData.flatMap((d) => d?.items ?? [])
    const es = envData.flatMap((d) => d?.items ?? []).filter((e) => e.status !== 'deleted' && !e.capability_scope)
    return {
      projects: ps.map((p) => ({ id: p.id, name: p.name })),
      project: (id) => ps.find((p) => p.id === id)?.name,
      service: (id) => svcs.find((s) => s.id === id),
      servicesOf: (p) => svcs.filter((s) => s.project_id === p).map((s) => ({ id: s.id, name: s.name })),
      envsOf: (p) => es.filter((e) => e.project_id === p).sort((a, b) => Number(b.kind === 'production') - Number(a.kind === 'production')),
      env: (id) => es.find((e) => e.id === id),
    }
    // svcData/envData change exactly when `version` does.
  }, [projects.data, version])
}

export function scopeLabel(t: Messages, cat: OrgCatalog, r: Pick<AlertRule, 'project_id' | 'service_id' | 'environment_id'>): string {
  const s = t.alerts.scope
  switch (ruleScope(r)) {
    case 'org':
      return s.org
    case 'project':
      return s.project(cat.project(r.project_id) ?? s.unknown)
    case 'service':
    case 'service_env': {
      const svc = cat.service(r.service_id)
      const name = svc ? `${cat.project(svc.project_id) ?? ''} / ${svc.name}`.replace(/^ \/ /, '') : s.unknown
      if (!r.environment_id) return s.service(name)
      return s.serviceEnv(name, cat.env(r.environment_id)?.name ?? s.unknown)
    }
  }
}

// ---------- rules ----------

export function AlertRulesPanel({ org }: { org: string }) {
  const t = useT()
  const lang = useLang()
  const qc = useQueryClient()
  const isOwner = can(useOrgRole(org), 'owner')
  const kinds = useQuery(q.alertKinds(org))
  const rules = useQuery(q.alertRules(org))
  const cat = useOrgCatalog(org)
  const [editing, setEditing] = React.useState<{ info: AlertKindInfo; rule?: AlertRule } | null>(null)
  const [removing, setRemoving] = React.useState<AlertRule | null>(null)

  const replace = (r: AlertRule) =>
    qc.setQueryData(qk.alertRules(org), (old: List<AlertRule> | undefined) => (old ? { ...old, items: old.items.map((x) => (x.id === r.id ? r : x)) } : old))
  const toggle = useMutation({
    mutationFn: (v: { rule: AlertRule; enabled: boolean }) => api.updateAlertRule(org, v.rule.id, { enabled: v.enabled }),
    onSuccess: (r) => {
      replace(r)
      toast(r.enabled ? t.alerts.enabledToast(kindName(t, r.kind)) : t.alerts.disabledToast(kindName(t, r.kind)))
    },
    onError: (e) => toastError(t, e),
  })
  const del = useMutation({
    mutationFn: (r: AlertRule) => api.deleteAlertRule(org, r.id),
    onSuccess: (_v, r) => {
      qc.setQueryData(qk.alertRules(org), (old: List<AlertRule> | undefined) => (old ? { ...old, items: old.items.filter((x) => x.id !== r.id) } : old))
      toast(t.alerts.deleted)
      void qc.invalidateQueries({ queryKey: qk.alertRules(org) })
    },
    onError: (e) => toastError(t, e),
    onSettled: () => setRemoving(null),
  })

  if (kinds.isPending || rules.isPending) return <ListSkeleton rows={5} />
  if (kinds.isError || rules.isError)
    return <ErrorState error={kinds.error ?? rules.error} onRetry={() => void (kinds.refetch(), rules.refetch())} />
  const groups = groupRules(kinds.data, rules.data.items)
  if (groups.length === 0)
    return (
      <Card>
        <EmptyState icon={BellRing} title={t.alerts.emptyTitle} body={t.alerts.emptyBody} />
      </Card>
    )

  return (
    <div className="flex flex-col gap-4">
      <Callout>
        {t.alerts.precedence} {t.alerts.channelsHint}{' '}
        <Link to="/o/$org/settings/notifications" params={{ org }} className="font-medium text-title underline underline-offset-4">
          {t.alerts.channelsLink}
        </Link>
      </Callout>
      {!isOwner && <Callout>{t.alerts.ownerOnly}</Callout>}
      <ul className="flex flex-col gap-3" aria-label={t.alerts.tabs.rules}>
        {groups.map(({ info, base, overrides }) => {
          const name = kindName(t, info.kind)
          return (
            <li key={info.kind} className="rounded-lg border border-border-light bg-surface" data-testid={`alert-kind-${info.kind}`}>
              <div className="flex items-start gap-3 p-4">
                <div className="min-w-0 flex-1">
                  <div className="flex flex-wrap items-center gap-2">
                    <h3 className="text-md font-medium text-title">{name}</h3>
                    {base && <Badge tone={base.enabled ? 'ok' : 'neutral'}>{base.enabled ? t.alerts.on : t.alerts.off}</Badge>}
                  </div>
                  <p className="mt-0.5 font-desc text-sm text-description">{t.alerts.kinds[info.kind]?.desc}</p>
                  {base && (
                    <p className="mt-2 font-desc text-sm text-subtitle [overflow-wrap:anywhere]">
                      <span className="text-description">{t.alerts.scope.orgShort} · </span>
                      {ruleSummary(t, lang, info, base)}
                      {base.repeat_seconds > 0 && <span className="text-description"> · {repeatLabel(t, base.repeat_seconds)}</span>}
                    </p>
                  )}
                </div>
                {base && (
                  <div className="flex shrink-0 items-center gap-1">
                    {isOwner && (
                      <Button size="icon-sm" variant="ghost" aria-label={`${t.alerts.editRule}: ${name}`} onClick={() => setEditing({ info, rule: base })}>
                        <Pencil />
                      </Button>
                    )}
                    <Switch
                      checked={base.enabled}
                      disabled={!isOwner || (toggle.isPending && toggle.variables?.rule.id === base.id)}
                      onCheckedChange={(v) => toggle.mutate({ rule: base, enabled: v })}
                      aria-label={t.alerts.enableRule(name)}
                    />
                  </div>
                )}
              </div>
              {(overrides.length > 0 || (isOwner && info.scopable)) && (
                <div className="border-t border-border-light px-4 py-3">
                  {overrides.length > 0 && (
                    <ul className="mb-2 flex flex-col gap-2" aria-label={t.alerts.overrides(overrides.length)}>
                      {overrides.map((r) => {
                        const scope = scopeLabel(t, cat, r)
                        return (
                          <li key={r.id} className="flex items-start gap-2 rounded-md bg-fill-weak px-3 py-2">
                            <div className="min-w-0 flex-1">
                              <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
                                <span className="min-w-0 text-base font-medium text-title [overflow-wrap:anywhere]">{scope}</span>
                                {!r.enabled && (
                                  <Badge tone="neutral">
                                    <BellOff />
                                    {t.alerts.silenced}
                                  </Badge>
                                )}
                              </div>
                              {r.enabled && (
                                <p className="font-desc text-sm text-description [overflow-wrap:anywhere]">
                                  {ruleSummary(t, lang, info, r)}
                                  {r.repeat_seconds > 0 && ` · ${repeatLabel(t, r.repeat_seconds)}`}
                                </p>
                              )}
                            </div>
                            {isOwner && (
                              <div className="flex shrink-0 gap-1">
                                <Button size="icon-sm" variant="ghost" aria-label={`${t.alerts.editRule}: ${scope}`} onClick={() => setEditing({ info, rule: r })}>
                                  <Pencil />
                                </Button>
                                <Button size="icon-sm" variant="danger-ghost" aria-label={`${t.alerts.deleteRule}: ${scope}`} onClick={() => setRemoving(r)}>
                                  <Trash2 />
                                </Button>
                              </div>
                            )}
                          </li>
                        )
                      })}
                    </ul>
                  )}
                  {isOwner && info.scopable && (
                    <Button size="sm" variant="ghost" onClick={() => setEditing({ info })}>
                      <Plus />
                      {t.alerts.addOverride}
                    </Button>
                  )}
                </div>
              )}
            </li>
          )
        })}
      </ul>

      {editing && (
        <RuleDialog
          key={editing.rule?.id ?? `new-${editing.info.kind}`}
          org={org}
          info={editing.info}
          rule={editing.rule}
          catalog={cat}
          onClose={() => setEditing(null)}
        />
      )}
      <ConfirmDialog
        open={!!removing}
        onOpenChange={(o) => !o && setRemoving(null)}
        title={t.alerts.deleteTitle}
        body={removing ? t.alerts.deleteBody(scopeLabel(t, cat, removing)) : ''}
        danger
        confirmLabel={t.common.delete}
        loading={del.isPending}
        onConfirm={() => removing && del.mutate(removing)}
      />
    </div>
  )
}

type ScopeKind = 'project' | 'service'

function RuleDialog({ org, info, rule, catalog, onClose }: { org: string; info: AlertKindInfo; rule?: AlertRule; catalog: OrgCatalog; onClose: () => void }) {
  const t = useT()
  const qc = useQueryClient()
  const creating = !rule
  const [form, setForm] = React.useState<RuleForm>(() => ruleForm(info, rule))
  const [scopeKind, setScopeKind] = React.useState<ScopeKind>('service')
  const [project, setProject] = React.useState('')
  const [service, setService] = React.useState('')
  const [environment, setEnvironment] = React.useState('')
  const [touched, setTouched] = React.useState(false)
  const [serverError, setServerError] = React.useState<unknown>(null)
  const projectId = project || catalog.projects[0]?.id || ''
  const services = catalog.servicesOf(projectId)
  const serviceId = services.some((s) => s.id === service) ? service : services[0]?.id ?? ''
  const envs = catalog.envsOf(projectId)

  const errors: RuleFormErrors = validateRuleForm(info, form)
  const scopeMissing = creating && (!projectId || (scopeKind === 'service' && !serviceId))
  const invalid = Object.keys(errors).length > 0 || scopeMissing

  const save = useMutation({
    mutationFn: async () => {
      const params = ruleParams(info, form)
      if (rule) return api.updateAlertRule(org, rule.id, params)
      const body: AlertRuleInput = { kind: info.kind, ...params }
      if (scopeKind === 'project') body.project_id = projectId
      else {
        body.service_id = serviceId
        if (environment) body.environment_id = environment
      }
      return api.createAlertRule(org, body)
    },
    onSuccess: (r) => {
      qc.setQueryData(qk.alertRules(org), (old: List<AlertRule> | undefined) =>
        old ? { ...old, items: creating ? [...old.items, r] : old.items.map((x) => (x.id === r.id ? r : x)) } : old,
      )
      void qc.invalidateQueries({ queryKey: qk.alertRules(org) })
      toast(creating ? t.alerts.created : t.alerts.saved)
      onClose()
    },
    onError: (e) => setServerError(e),
  })

  const name = kindName(t, info.kind)
  const fieldOf = (e: unknown) => (e instanceof ApiError && e.code === 'invalid' ? e.field : undefined)
  const serverField = fieldOf(serverError)
  const serverText = serverError ? errorText(t, serverError) : undefined
  const msg = (f: keyof RuleFormErrors, bounds?: { min: number; max: number }) => {
    if (serverField === f) return serverText
    const e = errors[f]
    if (!e || !touched) return undefined
    if (e === 'range' && bounds) return t.alerts.errors.range(bounds.min, bounds.max)
    if (e === 'step' && f === 'window_seconds') return t.alerts.errors.step(info.window?.step ?? 60)
    return e === 'integer' ? t.alerts.errors.integer : t.alerts.errors.required
  }
  const set = (patch: Partial<RuleForm>) => {
    setForm((f) => ({ ...f, ...patch }))
    setTouched(true)
    setServerError(null)
  }
  const unit =
    info.threshold?.unit === 'percent'
      ? t.alerts.dialog.percentUnit
      : info.threshold?.unit === 'ms'
        ? t.alerts.dialog.msUnit
        : info.threshold?.unit === 'days'
          ? t.alerts.dialog.daysUnit
          : t.alerts.dialog.countUnit
  const wm = info.window ? windowMinutes(info.window) : null
  const secondsWindow = !!info.window && windowScale(info.window) === 1
  const repeatChoices: number[] = [...REPEAT_OPTIONS]
  if (!repeatChoices.includes(form.repeat)) repeatChoices.push(form.repeat)
  const isOverride = creating || !rule?.builtin

  return (
    <Dialog open onOpenChange={(o) => !o && !save.isPending && onClose()}>
      <DialogContent
        title={creating ? t.alerts.dialog.overrideTitle(name) : t.alerts.dialog.editTitle(name)}
        description={creating ? t.alerts.dialog.overrideHint : rule ? scopeLabel(t, catalog, rule) : undefined}
        className="sm:max-w-lg"
        footer={
          <>
            <Button onClick={onClose} disabled={save.isPending}>
              {t.common.cancel}
            </Button>
            <Button
              variant="primary"
              loading={save.isPending}
              disabled={invalid}
              onClick={() => {
                setTouched(true)
                if (!invalid) save.mutate()
              }}
            >
              {creating ? t.common.add : t.common.save}
            </Button>
          </>
        }
      >
        <form
          className="flex flex-col gap-4"
          onSubmit={(e) => {
            e.preventDefault()
            setTouched(true)
            if (!invalid && !save.isPending) save.mutate()
          }}
        >
          {creating && (
            <fieldset className="flex min-w-0 flex-col gap-3">
              <legend className="mb-1.5 text-base font-medium text-title">{t.alerts.dialog.scope}</legend>
              <Segmented
                aria-label={t.alerts.dialog.scope}
                value={scopeKind}
                onChange={(v) => {
                  setScopeKind(v)
                  setServerError(null)
                }}
                options={[
                  { value: 'service', label: t.alerts.dialog.scopeService },
                  { value: 'project', label: t.alerts.dialog.scopeProject },
                ]}
                className="self-start"
              />
              <Field label={t.alerts.dialog.project} htmlFor="rule-project">
                <NativeSelect
                  id="rule-project"
                  value={projectId}
                  onChange={(e) => {
                    setProject(e.target.value)
                    setService('')
                    setEnvironment('')
                    setServerError(null)
                  }}
                >
                  {catalog.projects.length === 0 && <option value="">{t.alerts.dialog.pickProject}</option>}
                  {catalog.projects.map((p) => (
                    <option key={p.id} value={p.id}>
                      {p.name}
                    </option>
                  ))}
                </NativeSelect>
              </Field>
              {scopeKind === 'service' && (
                <>
                  <Field
                    label={t.alerts.dialog.service}
                    htmlFor="rule-service"
                    error={serverField === 'service_id' ? serverText : undefined}
                    hint={services.length === 0 ? t.alerts.dialog.noServices : undefined}
                  >
                    <NativeSelect
                      id="rule-service"
                      value={serviceId}
                      disabled={services.length === 0}
                      onChange={(e) => {
                        setService(e.target.value)
                        setServerError(null)
                      }}
                    >
                      {services.length === 0 && <option value="">{t.alerts.dialog.pickService}</option>}
                      {services.map((s) => (
                        <option key={s.id} value={s.id}>
                          {s.name}
                        </option>
                      ))}
                    </NativeSelect>
                  </Field>
                  <Field
                    label={t.alerts.dialog.environment}
                    htmlFor="rule-env"
                    hint={t.alerts.dialog.envHint}
                    error={serverField === 'environment_id' ? serverText : undefined}
                  >
                    <NativeSelect
                      id="rule-env"
                      value={environment}
                      onChange={(e) => {
                        setEnvironment(e.target.value)
                        setServerError(null)
                      }}
                    >
                      <option value="">{t.alerts.dialog.envDefault}</option>
                      {envs.map((e) => (
                        <option key={e.id} value={e.id}>
                          {e.name}
                        </option>
                      ))}
                    </NativeSelect>
                  </Field>
                </>
              )}
              {scopeKind === 'project' && serverField === 'service_id' && <Callout tone="danger">{serverText}</Callout>}
            </fieldset>
          )}

          <label className="flex items-center justify-between gap-4">
            <span className="min-w-0">
              <span className="block text-base font-medium text-title">{t.alerts.dialog.enabled}</span>
              {isOverride && <span className="block font-desc text-xs text-description">{t.alerts.dialog.enabledOverrideHint}</span>}
            </span>
            <Switch checked={form.enabled} onCheckedChange={(v) => set({ enabled: v })} aria-label={t.alerts.dialog.enabled} />
          </label>

          {info.threshold && (
            <Field
              label={t.alerts.kinds[info.kind]?.threshold}
              htmlFor="rule-threshold"
              hint={t.alerts.dialog.thresholdHint(info.threshold.min, info.threshold.max, unit)}
              error={msg('threshold', info.threshold)}
            >
              <div className="flex items-center gap-2">
                <Input
                  id="rule-threshold"
                  inputMode={info.threshold.integer ? 'numeric' : 'decimal'}
                  value={form.threshold}
                  onChange={(e) => set({ threshold: e.target.value })}
                  aria-invalid={!!msg('threshold', info.threshold)}
                  className="w-32"
                />
                {unit && <span className="font-desc text-sm text-description">{unit}</span>}
              </div>
            </Field>
          )}
          {info.window && wm && (
            <Field label={t.alerts.kinds[info.kind]?.window} htmlFor="rule-window" hint={(secondsWindow ? t.alerts.dialog.windowHintSeconds : t.alerts.dialog.windowHint)(wm.min, wm.max)} error={msg('window_seconds', wm)}>
              <div className="flex items-center gap-2">
                <Input
                  id="rule-window"
                  inputMode="numeric"
                  value={form.window}
                  onChange={(e) => set({ window: e.target.value })}
                  aria-invalid={!!msg('window_seconds', wm)}
                  className="w-32"
                />
                <span className="font-desc text-sm text-description">{secondsWindow ? t.alerts.dialog.windowUnitSeconds : t.alerts.dialog.windowUnit}</span>
              </div>
            </Field>
          )}
          {info.min_requests && (
            <Field
              label={t.alerts.dialog.minRequests}
              htmlFor="rule-minreq"
              hint={t.alerts.dialog.minRequestsHint(info.min_requests.min, info.min_requests.max)}
              error={msg('min_requests', info.min_requests)}
            >
              <Input
                id="rule-minreq"
                inputMode="numeric"
                value={form.minRequests}
                onChange={(e) => set({ minRequests: e.target.value })}
                aria-invalid={!!msg('min_requests', info.min_requests)}
                className="w-32"
              />
            </Field>
          )}
          <Field label={t.alerts.repeat.label} htmlFor="rule-repeat" hint={t.alerts.repeat.hint} error={serverField === 'repeat_seconds' ? serverText : undefined}>
            <NativeSelect id="rule-repeat" value={String(form.repeat)} onChange={(e) => set({ repeat: Number(e.target.value) })}>
              {repeatChoices.map((s) => (
                <option key={s} value={String(s)}>
                  {repeatLabel(t, s)}
                </option>
              ))}
            </NativeSelect>
          </Field>
          {serverError != null &&
            !['threshold', 'window_seconds', 'min_requests', 'repeat_seconds', 'service_id', 'environment_id'].includes(serverField ?? '') && (
              <Callout tone="danger">{serverText}</Callout>
            )}
          {/* Lets Enter submit from any field. */}
          <button type="submit" hidden aria-hidden tabIndex={-1} />
        </form>
      </DialogContent>
    </Dialog>
  )
}

// ---------- incidents ----------

type StateFilter = 'all' | IncidentState

export function AlertIncidentsPanel({ org }: { org: string }) {
  const t = useT()
  const lang = useLang()
  const [state, setState] = React.useState<StateFilter>('all')
  const [kind, setKind] = React.useState('')
  const [search, setSearch] = React.useState('')
  const qc = useQueryClient()
  const canManage = useCanManageAlerts(org)
  const [acking, setAcking] = React.useState<AlertIncident | null>(null)
  const ack = useMutation({
    mutationFn: (i: AlertIncident) => api.acknowledgeAlertIncident(org, i.id, { evidence_at: i.evidence_at }),
    // Acknowledged by someone else and over since the list was loaded: 200, but nothing to do.
    onSuccess: (i) => toast(i.state === 'resolved' ? t.alerts.incidents.ack.ended : t.alerts.incidents.ack.done),
    onError: (e) => (e instanceof ApiError && e.code === 'conflict' ? toast(t.alerts.incidents.ack.ended) : toastError(t, e)),
    // The lists and the counts in the tab and the sidebar, before the dialog closes. After an
    // error too: the incident ended or someone else handled it.
    onSettled: async () => {
      await qc.invalidateQueries({ queryKey: qk.alertIncidentLists(org) })
      setAcking(null)
    },
  })
  const kinds = useQuery(q.alertKinds(org))
  const log = useInfiniteQuery({
    queryKey: qk.alertIncidents(org, state),
    queryFn: ({ pageParam }) => api.alertIncidents(org, { state: state === 'all' ? undefined : state, before: pageParam || undefined }),
    initialPageParam: '',
    getNextPageParam: (last) => last.next || undefined,
    retry: false,
    // A firing alert's last value and a fresh resolution show up without a reload.
    refetchInterval: 30_000,
  })
  const pagination = useCursorPagination(log, `${org}:${state}`)
  const needle = search.trim().toLowerCase()
  const items = pagination.items.filter((i) => (!kind || i.kind === kind) && (!needle || i.target_name.toLowerCase().includes(needle)))
  const filtered = !!kind || !!needle
  const now = Date.now()

  return (
    <div className="flex flex-col gap-3">
      <div className="flex flex-col gap-2 sm:flex-row sm:flex-wrap sm:items-center">
        <Segmented
          aria-label={t.alerts.incidents.stateLabel}
          size="sm"
          value={state}
          onChange={setState}
          options={(['all', 'firing', 'acknowledged', 'resolved'] as const).map((s) => ({ value: s, label: t.alerts.incidents.state[s] }))}
          className="self-start"
        />
        <NativeSelect
          aria-label={t.alerts.incidents.kindLabel}
          inputSize="sm"
          value={kind}
          onChange={(e) => setKind(e.target.value)}
          className="sm:w-52"
        >
          <option value="">{t.alerts.incidents.allKinds}</option>
          {(kinds.data ?? []).map((k) => (
            <option key={k.kind} value={k.kind}>
              {kindName(t, k.kind)}
            </option>
          ))}
        </NativeSelect>
        <Input
          type="search"
          inputSize="sm"
          aria-label={t.alerts.incidents.search}
          placeholder={t.alerts.incidents.search}
          value={search}
          onChange={(e) => setSearch(e.target.value)}
          className="sm:w-60"
        />
      </div>
      {filtered && <p className="font-desc text-xs text-description">{t.alerts.incidents.filteredHint}</p>}
      <Card>
        {log.isError && <ErrorState error={log.error} onRetry={() => (log.isFetchNextPageError ? log.fetchNextPage() : log.refetch())} />}
        {log.isPending ? (
          <ListSkeleton rows={4} />
        ) : items.length === 0 ? (
          !log.isError && (
            <EmptyState
              icon={filtered || state !== 'all' ? Siren : CircleCheck}
              title={filtered || state !== 'all' ? t.alerts.incidents.emptyFiltered : t.alerts.incidents.emptyTitle}
              body={filtered || state !== 'all' ? undefined : t.alerts.incidents.emptyBody}
            />
          )
        ) : (
          <ul className="flex flex-col divide-y divide-border-light" aria-label={t.alerts.incidents.title}>
            {items.map((i) => (
              <IncidentRow
                key={i.id}
                org={org}
                incident={i}
                t={t}
                lang={lang}
                now={now}
                onAck={i.state === 'firing' && canManage(i.project_id) ? () => setAcking(i) : undefined}
              />
            ))}
          </ul>
        )}
        {log.data && (pagination.hasNext || pagination.hasPrevious) && (
          <Pagination {...pagination} loading={log.isFetching} onPrevious={pagination.previous} onNext={pagination.next} />
        )}
      </Card>
      <ConfirmDialog
        open={!!acking}
        onOpenChange={(o) => !o && setAcking(null)}
        title={t.alerts.incidents.ack.title}
        body={`${t.alerts.incidents.ack.body}${lang === 'zh' || lang === 'ja' ? '' : ' '}${acking?.kind === 'node_flapping' ? t.alerts.incidents.ack.reopens : t.alerts.incidents.ack.holds}`}
        confirmLabel={t.alerts.incidents.ack.action}
        loading={ack.isPending}
        onConfirm={() => acking && ack.mutate(acking)}
      >
        {acking && (
          <p className="text-base text-title [overflow-wrap:anywhere]">
            {kindName(t, acking.kind)} · {acking.target_name}
          </p>
        )}
      </ConfirmDialog>
    </div>
  )
}

/** Whether the caller may silence or acknowledge alerts of a project (none: org-wide ones). */
function useCanManageAlerts(org: string): (projectId?: string) => boolean {
  const membership = useOrgMembership(org)
  return (projectId) => {
    if (!membership) return false
    if (projectId) return canManageMonitorsOrSilences(effectiveProjectRoleFor(membership, projectId))
    return membership.access_scope !== 'selected_projects' && canManageMonitorsOrSilences(normalizeRole(membership.role))
  }
}

function IncidentRow({ org, incident: i, t, lang, now, onAck }: { org: string; incident: AlertIncident; t: Messages; lang: Lang; now: number; onAck?: () => void }) {
  const firing = i.state === 'firing'
  const ended = i.state === 'resolved'
  const ack = i.acknowledgement
  const dur = fmtSpan(t, incidentDurationMs(i, now))
  const target = (i.kind === 'error_new' || i.kind === 'error_spike') && i.service_id ? (
    <Link
      to="/o/$org/services/$service/otel"
      params={{ org, service: i.service_id }}
      search={{ ...(i.environment_id ? { env: i.environment_id } : {}), tab: 'errors' }}
      className="rounded-xs font-medium text-title underline-offset-4 hover:underline [overflow-wrap:anywhere]"
      aria-label={t.alerts.incidents.openTarget(i.target_name)}
    >
      {i.target_name}
    </Link>
  ) : i.service_id ? (
    <Link
      to="/o/$org/services/$service"
      params={{ org, service: i.service_id }}
      search={i.environment_id ? { env: i.environment_id } : {}}
      className="rounded-xs font-medium text-title underline-offset-4 hover:underline [overflow-wrap:anywhere]"
      aria-label={t.alerts.incidents.openTarget(i.target_name)}
    >
      {i.target_name}
    </Link>
  ) : i.kind.startsWith('storage_') && i.project_id ? (
    <Link
      to="/o/$org/projects/$project/storage"
      params={{ org, project: i.project_id }}
      className="rounded-xs font-medium text-title underline-offset-4 hover:underline [overflow-wrap:anywhere]"
      aria-label={t.alerts.incidents.openTarget(i.target_name)}
    >
      {i.target_name}
    </Link>
  ) : i.monitor_id ? (
    <Link to="/o/$org/uptime" params={{ org }} className="rounded-xs font-medium text-title underline-offset-4 hover:underline [overflow-wrap:anywhere]">
      {i.target_name}
    </Link>
  ) : (
    <span className="font-medium text-title [overflow-wrap:anywhere]">{i.target_name}</span>
  )
  return (
    <li className="flex flex-col gap-1.5 py-3.5 first:pt-1 last:pb-0 sm:flex-row sm:items-start sm:gap-4" data-testid="incident-row" data-state={i.state}>
      <div className="flex shrink-0 flex-wrap items-center gap-1.5 sm:w-28">
        <Badge tone={firing ? 'danger' : ended ? 'ok' : 'neutral'}>
          {firing ? <Siren /> : ended ? <CircleCheck /> : <Check />}
          {t.alerts.incidents.state[i.state]}
        </Badge>
        {i.silenced && (
          <Badge tone="neutral">
            <BellOff />
            {t.alerts.incidents.silencedBadge}
          </Badge>
        )}
      </div>
      <div className="min-w-0 flex-1">
        <div className="flex flex-wrap items-baseline gap-x-2 gap-y-0.5 text-base">
          <span className="text-subtitle">{kindName(t, i.kind)}</span>
          <span className="text-description" aria-hidden>
            ·
          </span>
          {target}
        </div>
        <p className="mt-0.5 font-desc text-sm text-description">{incidentValue(t, lang, i)}</p>
        {ack && (
          <p className="mt-0.5 font-desc text-sm text-description [overflow-wrap:anywhere]" data-testid="incident-ack">
            {ack.reopened_at
              ? t.alerts.incidents.ack.reopened(ack.user_name || ack.user_id, fmtDateTime(lang, ack.at), fmtDateTime(lang, ack.reopened_at))
              : t.alerts.incidents.ack.by(ack.user_name || ack.user_id, fmtDateTime(lang, ack.at))}
          </p>
        )}
      </div>
      <div className="shrink-0 font-desc text-sm tabular-nums text-description sm:order-last sm:text-right">
        <div title={fmtDateTime(lang, i.started_at)}>
          <span className="sr-only">{t.alerts.incidents.columns.started}: </span>
          {fmtDateTime(lang, i.started_at)}
          {i.resolved_at && (
            <>
              {' – '}
              <span className="sr-only">{t.alerts.incidents.columns.ended}: </span>
              <span title={relTime(lang, i.resolved_at)}>{fmtDateTime(lang, i.resolved_at)}</span>
            </>
          )}
        </div>
        <div className={cn(firing && 'text-danger-fg')}>{ended ? t.alerts.incidents.lasted(dur) : t.alerts.incidents.ongoing(dur)}</div>
      </div>
      {onAck && (
        <Button size="sm" className="self-start max-sm:min-h-10" aria-label={t.alerts.incidents.ack.actionFor(i.target_name)} onClick={onAck}>
          {t.alerts.incidents.ack.action}
        </Button>
      )}
    </li>
  )
}

/** The number of firing, not acknowledged incidents (first page), for a nav dot. */
export function useFiringCount(org: string, enabled = true): number {
  const firing = useQuery({
    queryKey: [...qk.alertIncidents(org, 'firing'), 'count'],
    queryFn: () => api.alertIncidents(org, { state: 'firing', limit: 200 }),
    enabled,
    refetchInterval: 60_000,
    retry: false,
  })
  return firing.data?.items.length ?? 0
}

// ---------- silences ----------

export function AlertSilencesPanel({ org }: { org: string }) {
  const t = useT()
  const lang = useLang()
  const qc = useQueryClient()
  const membership = useOrgMembership(org)
  const canWrite = canManageAnyMonitorsOrSilences(membership)
  const canManage = useCanManageAlerts(org)
  const silencesQ = useQuery(q.alertSilences(org))
  const kindsQ = useQuery(q.alertKinds(org))
  const cat = useOrgCatalog(org)
  const [creating, setCreating] = React.useState(false)
  const [removing, setRemoving] = React.useState<AlertSilence | null>(null)

  const del = useMutation({
    mutationFn: (s: AlertSilence) => api.deleteAlertSilence(org, s.id),
    onSuccess: () => {
      toast(t.alerts.silences.deleted)
      void qc.invalidateQueries({ queryKey: qk.alertSilences(org) })
    },
    onError: (e) => toastError(t, e),
    onSettled: () => setRemoving(null),
  })

  if (silencesQ.isPending) return <ListSkeleton rows={3} />
  if (silencesQ.isError) return <ErrorState error={silencesQ.error} onRetry={() => void silencesQ.refetch()} />

  const items = silencesQ.data.items
  const now = Date.now()
  const statusOf = (s: AlertSilence) => {
    if (s.active) return 'active'
    return Date.parse(s.starts_at) > now ? 'scheduled' : 'expired'
  }
  const describeScope = (s: AlertSilence) => {
    const parts: string[] = []
    if (s.service_id) {
      const svc = cat.service(s.service_id)
      parts.push(t.alerts.scope.service(svc?.name ?? s.service_id))
    } else if (s.project_id) {
      parts.push(t.alerts.scope.project(cat.project(s.project_id) ?? s.project_id))
    } else {
      parts.push(t.alerts.silences.allScope)
    }
    if (s.kind) parts.push(kindName(t, s.kind))
    return parts.join(' · ')
  }

  return (
    <div className="flex flex-col gap-4" data-testid="alert-silences-panel">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <p className="font-desc text-sm text-description">{t.alerts.silences.description}</p>
        {canWrite && items.length > 0 && (
          <Button variant="primary" size="sm" onClick={() => setCreating(true)}>
            <Plus />
            {t.alerts.silences.create}
          </Button>
        )}
      </div>
      {!canWrite && <Callout>{t.alerts.silences.readonly}</Callout>}
      <Card>
        {items.length === 0 ? (
          <EmptyState
            icon={BellOff}
            title={t.alerts.silences.emptyTitle}
            body={t.alerts.silences.emptyBody}
            action={
              canWrite ? (
                <Button variant="primary" onClick={() => setCreating(true)}>
                  <Plus />
                  {t.alerts.silences.create}
                </Button>
              ) : undefined
            }
          />
        ) : (
          <ul className="divide-y divide-border-light">
            {items.map((s) => {
              const st = statusOf(s)
              return (
                <li key={s.id} className="flex flex-wrap items-start justify-between gap-4 py-3.5 first:pt-1 last:pb-0">
                  <div className="min-w-0 flex-1 space-y-1">
                    <div className="flex flex-wrap items-center gap-2">
                      <Badge tone={st === 'active' ? 'warn' : st === 'scheduled' ? 'accent' : 'neutral'}>
                        {t.alerts.silences[st]}
                      </Badge>
                      <span className="font-medium text-title">{describeScope(s)}</span>
                    </div>
                    {s.reason && <p className="font-desc text-sm text-body [overflow-wrap:anywhere]">{s.reason}</p>}
                    <p className="font-desc text-xs tabular-nums text-description">
                      {fmtDateTime(lang, s.starts_at)} – {fmtDateTime(lang, s.ends_at)}
                    </p>
                  </div>
                  {canManage(s.project_id) && (
                    <Button size="icon-sm" variant="danger-ghost" aria-label={t.common.delete} onClick={() => setRemoving(s)}>
                      <Trash2 />
                    </Button>
                  )}
                </li>
              )
            })}
          </ul>
        )}
      </Card>
      {creating && <SilenceDialog org={org} catalog={cat} kinds={kindsQ.data ?? []} onClose={() => setCreating(false)} />}
      <ConfirmDialog
        open={!!removing}
        onOpenChange={(o) => !o && setRemoving(null)}
        title={t.alerts.silences.deleteTitle}
        body={t.alerts.silences.deleteBody}
        danger
        confirmLabel={t.common.delete}
        loading={del.isPending}
        onConfirm={() => removing && del.mutate(removing)}
      />
    </div>
  )
}

function SilenceDialog({ org, catalog, kinds, onClose }: { org: string; catalog: OrgCatalog; kinds: AlertKindInfo[]; onClose: () => void }) {
  const t = useT()
  const lang = useLang()
  const qc = useQueryClient()
  const membership = useOrgMembership(org)
  const isRestricted = normalizeRole(membership?.role) !== 'owner' && membership?.access_scope === 'selected_projects'
  const canOrgWide = !isRestricted && canManageMonitorsOrSilences(normalizeRole(membership?.role))
  const writableProjects = React.useMemo(
    () => catalog.projects.filter((p) => canManageMonitorsOrSilences(effectiveProjectRoleFor(membership, p.id))),
    [catalog.projects, membership],
  )
  const [projectId, setProjectId] = React.useState(() => (canOrgWide ? '' : (writableProjects[0]?.id ?? '')))
  const [serviceId, setServiceId] = React.useState('')
  const [kind, setKind] = React.useState('')
  const [duration, setDuration] = React.useState<'1h' | '2h' | '4h' | '24h' | 'custom'>('2h')
  const [customEndISO, setCustomEndISO] = React.useState(() => new Date(Date.now() + 2 * 3600_000).toISOString())
  const [reason, setReason] = React.useState('')
  React.useEffect(() => {
    if (!canOrgWide && (!projectId || !writableProjects.some((p) => p.id === projectId))) {
      setProjectId(writableProjects[0]?.id ?? '')
      setServiceId('')
    }
  }, [canOrgWide, projectId, writableProjects])
  const services = projectId ? catalog.servicesOf(projectId) : []

  const create = useMutation({
    mutationFn: () => {
      const hours: Record<string, number> = { '1h': 1, '2h': 2, '4h': 4, '24h': 24 }
      const endsAt = duration === 'custom' ? customEndISO : new Date(Date.now() + (hours[duration] ?? 2) * 3600_000).toISOString()
      const body: AlertSilenceInput = {
        ...(projectId ? { project_id: projectId } : {}),
        ...(serviceId ? { service_id: serviceId } : {}),
        ...(kind ? { kind } : {}),
        reason: reason.trim(),
        ends_at: endsAt,
      }
      return api.createAlertSilence(org, body)
    },
    onSuccess: () => {
      toast(t.alerts.silences.created)
      void qc.invalidateQueries({ queryKey: qk.alertSilences(org) })
      onClose()
    },
    onError: (e) => toastError(t, e),
  })

  const [customDate, customTime] = splitLocal(toLocalInput(customEndISO))
  const setCustomMoment = (d: string, tm: string) => setCustomEndISO(d ? fromLocalInput(`${d}T${tm || '00:00'}`) : '')
  const disabled = (!canOrgWide && !projectId) || (duration === 'custom' && (!customEndISO || Number.isNaN(Date.parse(customEndISO))))

  return (
    <Dialog open onOpenChange={(o) => !o && !create.isPending && onClose()}>
      <DialogContent
        title={t.alerts.silences.createTitle}
        description={t.alerts.silences.description}
        footer={
          <>
            <Button onClick={onClose} disabled={create.isPending}>
              {t.common.cancel}
            </Button>
            <Button type="submit" form="create-silence" variant="primary" loading={create.isPending} disabled={disabled}>
              {t.alerts.silences.create}
            </Button>
          </>
        }
      >
        <form
          id="create-silence"
          className="space-y-4"
          onSubmit={(e) => {
            e.preventDefault()
            create.mutate()
          }}
        >
          <div className="grid gap-4 sm:grid-cols-2">
            <Field label={t.alerts.silences.project} htmlFor="sil-project">
              <NativeSelect
                id="sil-project"
                value={projectId}
                onChange={(e) => {
                  setProjectId(e.target.value)
                  setServiceId('')
                }}
              >
                {canOrgWide && <option value="">{t.alerts.silences.allProjects}</option>}
                {writableProjects.map((p) => (
                  <option key={p.id} value={p.id}>
                    {p.name}
                  </option>
                ))}
              </NativeSelect>
            </Field>
            <Field label={t.alerts.silences.service} htmlFor="sil-service">
              <NativeSelect id="sil-service" value={serviceId} disabled={!projectId || services.length === 0} onChange={(e) => setServiceId(e.target.value)}>
                <option value="">{t.alerts.silences.allServices}</option>
                {services.map((s) => (
                  <option key={s.id} value={s.id}>
                    {s.name}
                  </option>
                ))}
              </NativeSelect>
            </Field>
          </div>
          <Field label={t.alerts.silences.kind} htmlFor="sil-kind">
            <NativeSelect id="sil-kind" value={kind} onChange={(e) => setKind(e.target.value)}>
              <option value="">{t.alerts.silences.allKinds}</option>
              {kinds.map((k) => (
                <option key={k.kind} value={k.kind}>
                  {kindName(t, k.kind)}
                </option>
              ))}
            </NativeSelect>
          </Field>
          <Field label={t.alerts.silences.duration} htmlFor="sil-duration">
            <NativeSelect id="sil-duration" value={duration} onChange={(e) => setDuration(e.target.value as typeof duration)}>
              {(['1h', '2h', '4h', '24h', 'custom'] as const).map((d) => (
                <option key={d} value={d}>
                  {t.alerts.silences.durations[d]}
                </option>
              ))}
            </NativeSelect>
          </Field>
          {duration === 'custom' && (
            <Field label={t.alerts.silences.endsAt} htmlFor="sil-ends-at">
              <div className="flex gap-2">
                <DatePicker
                  id="sil-ends-at"
                  className="min-w-0 flex-1"
                  lang={lang}
                  labels={t.common.datePicker}
                  value={customDate}
                  onChange={(d) => setCustomMoment(d, customTime)}
                />
                <TimeSelect
                  className="w-28 shrink-0"
                  aria-label={t.alerts.silences.endsAt}
                  disabled={!customDate}
                  value={customTime || '00:00'}
                  onChange={(tm) => setCustomMoment(customDate, tm)}
                />
              </div>
            </Field>
          )}
          <Field label={t.alerts.silences.reason} htmlFor="sil-reason">
            <Input id="sil-reason" maxLength={500} value={reason} onChange={(e) => setReason(e.target.value)} placeholder={t.alerts.silences.reasonPlaceholder} />
          </Field>
        </form>
      </DialogContent>
    </Dialog>
  )
}

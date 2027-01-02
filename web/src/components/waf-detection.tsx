import * as React from 'react'
import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ChevronRight } from 'lucide-react'
import { fmtDateTime, relTime, useLang, useT } from '@/i18n'
import { ApiError } from '@/lib/api'
import { q as queries } from '@/lib/queries'
import { wafAPI, type WAFProjectView } from '@/lib/waf'
import {
  DETECTION_NUMBERS, WAF_MAX_WEIGHT, WAF_SIGNALS, banActive, banState, detectionError, detectionForm, detectionFormErrors, detectionPatch, signalSummary, timeLeft,
  type DetectionForm, type DetectionNumber, type WAFDetection, type WAFDetectionFilters, type WAFDetectionLevel, type WAFDetectionMode, type WAFDetectionNode, type WAFDetectionPolicy,
} from '@/lib/waf-detection'
import { ErrorState, Segmented } from './common'
import { ConfirmDialog } from './confirm'
import { can, useOrgRole } from './shell'
import { toastError } from './toast-error'
import { Badge, Chip } from './ui/badge'
import { Button } from './ui/button'
import { Field, Input, NativeSelect, Textarea } from './ui/input'
import { Callout, Skeleton, toast } from './ui/feedback'

type Kind = 'production' | 'previews'
const MODES: WAFDetectionMode[] = ['off', 'observe', 'enforce']
const LEVELS: WAFDetectionLevel[] = ['observe', 'limit', 'ban']

/** The Attack detection tab: each environment kind's mode and tuning, the bans in force, and what was seen. */
export function WAFDetectionPanel({ org, project, view, writable }: { org: string; project: string; view: WAFProjectView; writable: boolean }) {
  const T = useT(), t = T.extensions.waf.detection
  const owner = can(useOrgRole(org), 'owner')
  const active = useDetections(org, project, { active: true })
  const policies = (['production', 'previews'] as const).map((kind) => [kind, view.settings[kind].detection] as const)
  const guarding = policies.some(([, p]) => p && p.mode !== 'off')

  return <div className="flex flex-col gap-6">
    <div className="flex flex-col gap-3">
      <p className="max-w-[70ch] font-desc text-sm text-description">{t.intro}</p>
      {/* The node notes say the same by name. */}
      {active.isError && view.detection_warning && <Callout tone="warn">{view.detection_warning}</Callout>}
      {guarding && <NodeNotes nodes={active.data?.pages[0]?.nodes ?? []} />}
    </div>
    <div className="divide-y divide-border-light border-y border-border-light">
      {policies.map(([kind, policy]) => policy && <EnvPolicy key={kind} org={org} project={project} kind={kind} policy={policy} writable={writable} owner={owner} />)}
    </div>
    <Detections org={org} project={project} writable={writable} owner={owner} active={active} />
  </div>
}

function NodeNotes({ nodes }: { nodes: WAFDetectionNode[] }) {
  const t = useT().extensions.waf.detection.nodes
  const name = useNodeName()
  const named = (state: WAFDetectionNode['state']) => nodes.filter((n) => n.state === state).map((n) => name(n.node)).join(', ')
  const notes = [
    { state: 'unsupported', tone: 'danger', title: t.unsupportedTitle, body: t.unsupported },
    { state: 'offline', tone: 'warn', title: t.offlineTitle, body: t.offline },
    { state: 'syncing', tone: 'info', title: t.syncingTitle, body: t.syncing },
  ] as const
  return <>{notes.map((n) => { const names = named(n.state); return names && <Callout key={n.state} tone={n.tone} title={n.title(names)}>{n.body}</Callout> })}</>
}

function useNodeName() {
  const nodes = useQuery(queries.nodes())
  return (id: string) => nodes.data?.items.find((n) => n.id === id)?.name || id
}

function useSaveDetection(org: string, project: string, kind: Kind) {
  const qc = useQueryClient(), t = useT().extensions.waf.detection
  return useMutation({
    mutationFn: (patch: Partial<WAFDetectionPolicy>) => wafAPI.putDetection(org, project, kind, patch),
    onSuccess: (v) => {
      qc.setQueryData(['project-waf', org, project], v)
      void qc.invalidateQueries({ queryKey: ['waf-detections', org, project] })
      toast(t.saved)
    },
  })
}

function EnvPolicy({ org, project, kind, policy, writable, owner }: { org: string; project: string; kind: Kind; policy: WAFDetectionPolicy; writable: boolean; owner: boolean }) {
  const T = useT(), t = T.extensions.waf.detection
  const [confirming, setConfirming] = React.useState(false)
  const save = useSaveDetection(org, project, kind)
  const setMode = (mode: WAFDetectionMode) => save.mutate({ mode }, { onSuccess: () => setConfirming(false), onError: (e) => toastError(T, e) })
  const name = t[kind]
  return <section className="flex flex-col gap-2 py-4" aria-labelledby={`waf-detection-${kind}`}>
    <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2">
      <h4 id={`waf-detection-${kind}`} className="text-base font-medium text-title">{name}</h4>
      <fieldset disabled={!writable || save.isPending} className="min-w-0 disabled:opacity-60">
        <Segmented size="sm" aria-label={t.modeLabel(name)} value={policy.mode} options={MODES.map((m) => ({ value: m, label: t.modes[m] }))}
          onChange={(mode) => { if (mode === policy.mode) return; if (mode === 'enforce') setConfirming(true); else setMode(mode) }} />
      </fieldset>
    </div>
    <p className="font-desc text-sm text-description">{t.modeHint[policy.mode]}</p>
    <details className="group">
      <summary className="inline-flex cursor-pointer list-none items-center gap-1 rounded-xs py-1 text-sm font-medium text-subtitle hover:text-title [&::-webkit-details-marker]:hidden">
        <ChevronRight className="size-3.5 transition-transform group-open:rotate-90" aria-hidden="true" />{t.advanced}
      </summary>
      {/* A saved or externally changed policy starts the form over; the mode is not part of it. */}
      <Advanced key={JSON.stringify({ ...policy, mode: undefined })} org={org} project={project} kind={kind} policy={policy} writable={writable} owner={owner} />
    </details>
    <ConfirmDialog open={confirming} onOpenChange={setConfirming} title={t.enforceTitle(name)} body={t.enforceBody(policy.ban_minutes, policy.max_ban_minutes)}
      confirmLabel={t.enforceConfirm} loading={save.isPending} onConfirm={() => setMode('enforce')} />
  </section>
}

function Advanced({ org, project, kind, policy, writable, owner }: { org: string; project: string; kind: Kind; policy: WAFDetectionPolicy; writable: boolean; owner: boolean }) {
  const T = useT(), t = T.extensions.waf.detection
  const [form, setForm] = React.useState(() => detectionForm(policy))
  const [apiError, setApiError] = React.useState<{ field: string; message: string } | null>(null)
  const save = useSaveDetection(org, project, kind)
  const errors = detectionFormErrors(form)
  const patch = detectionPatch(policy, form)
  const dirty = Object.keys(patch).length > 0
  const update = (p: Partial<DetectionForm>) => { setForm((f) => ({ ...f, ...p })); setApiError(null) }
  const id = (field: string) => `waf-detection-${kind}-${field.replace('.', '-')}`
  const errorOf = (field: string) => errors[field] ? t.range(...errors[field]) : apiError?.field === field ? apiError.message : undefined

  const submit = (e: React.FormEvent) => {
    e.preventDefault()
    const first = Object.keys(errors)[0]
    if (first) { document.getElementById(id(first))?.focus(); return }
    if (!dirty) return
    setApiError(null)
    save.mutate(patch, {
      onError: (err) => {
        const found = err instanceof ApiError && err.status === 422 ? detectionError(err.message, err.field) : null
        if (found) setApiError(found)
        else toastError(T, err)
      },
    })
  }
  const number = (key: DetectionNumber) => <Field key={key} label={t[key]} htmlFor={id(key)} error={errorOf(key)} className="justify-between">
    <Input id={id(key)} type="number" inputMode="numeric" className="font-mono" min={DETECTION_NUMBERS[key][0]} max={DETECTION_NUMBERS[key][1]} disabled={!writable}
      aria-invalid={!!errorOf(key) || undefined} value={form.numbers[key]} onChange={(e) => update({ numbers: { ...form.numbers, [key]: e.target.value } })} />
  </Field>
  const list = (key: 'allow_ips' | 'exempt_paths', label: string, hint: string, placeholder: string) => <Field label={label} htmlFor={id(key)} hint={hint} error={errorOf(key)}>
    <Textarea id={id(key)} className="font-mono" rows={3} spellCheck={false} placeholder={placeholder} disabled={!writable} aria-invalid={!!errorOf(key) || undefined}
      value={form[key]} onChange={(e) => update({ [key]: e.target.value })} />
  </Field>
  const group = (label: string, children: React.ReactNode, hint?: string, error?: string) => <fieldset className="flex min-w-0 flex-col gap-2">
    <legend className="mb-2 text-sm font-medium text-title">{label}</legend>
    {hint && <p className="font-desc text-sm text-description">{hint}</p>}
    {children}
    {error && <p className="font-desc text-sm text-danger-fg" role="alert">{error}</p>}
  </fieldset>
  const known = apiError && (apiError.field in DETECTION_NUMBERS || ['ban_scope', 'weights', 'allow_ips', 'exempt_paths'].includes(apiError.field))

  return <form noValidate onSubmit={submit} className="flex flex-col gap-5 pb-1 pt-3">
    <Field label={t.banScope} htmlFor={id('ban_scope')} hint={owner ? undefined : t.ownerOnly} error={errorOf('ban_scope')} className="sm:max-w-xs">
      <NativeSelect id={id('ban_scope')} value={form.ban_scope} disabled={!writable || (!owner && policy.ban_scope === 'organization')} onChange={(e) => update({ ban_scope: e.target.value as DetectionForm['ban_scope'] })}>
        <option value="environment">{t.scopes.environment}</option>
        <option value="project">{t.scopes.project}</option>
        <option value="organization" disabled={!owner}>{t.scopes.organization}</option>
      </NativeSelect>
    </Field>
    {group(t.scores, <div className="grid grid-cols-3 gap-3">{number('observe_score')}{number('limit_score')}{number('ban_score')}</div>)}
    <div className="flex flex-col gap-2">
      <div className="grid gap-3 sm:grid-cols-3">{number('limit_rpm')}{number('min_signals')}{number('min_error_percent')}</div>
      <p className="font-desc text-sm text-description">{t.minErrorHint}</p>
    </div>
    {group(t.durations, <div className="grid grid-cols-3 gap-3">{number('ban_minutes')}{number('repeat_ban_minutes')}{number('max_ban_minutes')}</div>)}
    {group(t.weights, <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">{WAF_SIGNALS.map((signal) => {
      const key = `weights.${signal}`
      return <Field key={signal} label={t.signals[signal]} htmlFor={id(key)} error={errorOf(key)} className="justify-between">
        <Input id={id(key)} type="number" inputMode="numeric" className="font-mono" min={0} max={WAF_MAX_WEIGHT} disabled={!writable} aria-invalid={!!errorOf(key) || undefined}
          value={form.weights[signal]} onChange={(e) => update({ weights: { ...form.weights, [signal]: e.target.value } })} />
      </Field>
    })}</div>, t.weightsHint, apiError?.field === 'weights' ? apiError.message : undefined)}
    <div className="grid gap-3 sm:grid-cols-2">
      {list('allow_ips', t.allow_ips, t.allowHint, '203.0.113.0/24')}
      {list('exempt_paths', t.exempt_paths, t.exemptHint, '/healthz')}
    </div>
    {apiError && !known && <Callout tone="danger">{apiError.message}</Callout>}
    {writable && <div className="flex justify-end"><Button type="submit" variant="primary" disabled={!dirty} loading={save.isPending}>{t.save}</Button></div>}
  </form>
}

// ---------- bans and detections ----------

function useDetections(org: string, project: string, filters: WAFDetectionFilters) {
  return useInfiniteQuery({
    queryKey: ['waf-detections', org, project, filters],
    queryFn: ({ pageParam }) => wafAPI.detections(org, project, filters, pageParam),
    initialPageParam: '',
    getNextPageParam: (last) => last.next_before || undefined,
    refetchInterval: 10000,
  })
}

function useNow(ticking: boolean) {
  const [now, setNow] = React.useState(() => Date.now())
  React.useEffect(() => {
    setNow(Date.now())
    if (!ticking) return
    const timer = window.setInterval(() => setNow(Date.now()), 1000)
    return () => window.clearInterval(timer)
  }, [ticking])
  return now
}

function Detections({ org, project, writable, owner, active }: { org: string; project: string; writable: boolean; owner: boolean; active: ReturnType<typeof useDetections> }) {
  const T = useT(), t = T.extensions.waf.detection, qc = useQueryClient()
  const [env, setEnv] = React.useState(''), [level, setLevel] = React.useState<WAFDetectionLevel | ''>('')
  const recent = useDetections(org, project, { env, level })
  const envs = useQuery(queries.environments(org, project))
  const services = useQuery(queries.services(org, project))
  const nodeName = useNodeName()
  const loaded = active.data?.pages.flatMap((p) => p.items) ?? []
  const now = useNow(loaded.length > 0)
  // A ban that ran out between two polls leaves the list at once.
  const bans = loaded.filter((d) => banActive(d, now))
  const items = recent.data?.pages.flatMap((p) => p.items) ?? []
  const [releasing, setReleasing] = React.useState<WAFDetection | null>(null)
  const release = useMutation({
    mutationFn: (d: WAFDetection) => wafAPI.releaseBan(org, project, d.id),
    onSuccess: (d) => { toast(d.pending_nodes?.length ? t.releasePending(d.pending_nodes.map(nodeName).join(', ')) : t.releaseDone) },
    onError: (e) => toastError(T, e),
    onSettled: () => { setReleasing(null); void qc.invalidateQueries({ queryKey: ['waf-detections', org, project] }) },
  })
  const envName = (id: string) => envs.data?.items.find((e) => e.id === id)?.name ?? (envs.data ? t.unknown : id)
  const serviceName = (id: string) => services.data?.items.find((s) => s.id === id)?.name ?? (services.data ? t.unknown : id)
  const names = { env: envName, service: serviceName, node: nodeName }

  return <>
    <section className="flex flex-col gap-3" aria-labelledby="waf-bans-title">
      <h4 id="waf-bans-title" className="flex items-baseline gap-2 text-md font-medium text-title">{t.bans}{bans.length > 0 && <span className="text-sm font-normal tabular-nums text-description">{bans.length}{active.hasNextPage ? '+' : ''}</span>}</h4>
      {active.isPending ? <Skeleton className="h-16 w-full rounded" />
        : active.isError && !active.data ? <ErrorState error={active.error} onRetry={() => active.refetch()} />
          : bans.length === 0 ? <p className="rounded-lg border border-border-light px-4 py-6 text-center font-desc text-sm text-description">{t.bansEmpty}</p>
            : <ul className="divide-y divide-border-light rounded-lg border border-border-light" data-testid="waf-bans">{bans.map((d) => <Row key={d.id} d={d} now={now} names={names} ban
              action={writable && <Button type="button" size="sm" disabled={d.scope === 'organization' && !owner} title={d.scope === 'organization' && !owner ? t.ownerOnly : undefined} aria-label={t.releaseFor(d.client)} onClick={() => setReleasing(d)}>{t.release}</Button>} />)}</ul>}
      {active.hasNextPage && <Button type="button" className="self-start" loading={active.isFetchingNextPage} onClick={() => void active.fetchNextPage()}>{t.more}</Button>}
    </section>

    <section className="flex flex-col gap-3" aria-labelledby="waf-recent-title">
      <h4 id="waf-recent-title" className="text-md font-medium text-title">{t.recent}</h4>
      <div className="grid gap-3 sm:grid-cols-2">
        <Field label={t.level} htmlFor="waf-detections-level"><NativeSelect id="waf-detections-level" value={level} onChange={(e) => setLevel(e.target.value as WAFDetectionLevel | '')}>
          <option value="">{t.allLevels}</option>{LEVELS.map((l) => <option key={l} value={l}>{t.levels[l]}</option>)}
        </NativeSelect></Field>
        <Field label={t.environment} htmlFor="waf-detections-env"><NativeSelect id="waf-detections-env" value={env} onChange={(e) => setEnv(e.target.value)}>
          <option value="">{t.allEnvironments}</option>{envs.data?.items.map((e) => <option key={e.id} value={e.id}>{e.name}</option>)}
        </NativeSelect></Field>
      </div>
      {recent.isPending ? <Skeleton className="h-16 w-full rounded" />
        : recent.isError && !recent.data ? <ErrorState error={recent.error} onRetry={() => recent.refetch()} />
          : items.length === 0 ? <p className="font-desc text-sm text-description">{env || level ? t.recentFiltered : t.recentEmpty}</p>
            : <ul className="divide-y divide-border-light border-t border-border-light" data-testid="waf-detections">{items.map((d) => <Row key={d.id} d={d} now={now} names={names} />)}</ul>}
      {recent.hasNextPage && <Button type="button" className="self-start" loading={recent.isFetchingNextPage} onClick={() => void recent.fetchNextPage()}>{t.more}</Button>}
    </section>

    <ConfirmDialog open={!!releasing} onOpenChange={(v) => { if (!v) setReleasing(null) }} title={t.releaseTitle}
      body={releasing ? `${t.releaseBody(releasing.client)}${releasing.scope === 'organization' ? ` ${t.releaseOrg}` : ''}` : null}
      confirmLabel={t.release} loading={release.isPending} onConfirm={() => releasing && release.mutate(releasing)} />
  </>
}

type Names = { env: (id: string) => string; service: (id: string) => string; node: (id: string) => string }

/** One detection: who, what it did, and where. A ban row adds its time left and the release button. */
function Row({ d, now, names, ban, action }: { d: WAFDetection; now: number; names: Names; ban?: boolean; action?: React.ReactNode }) {
  const t = useT().extensions.waf.detection, lang = useLang()
  const state = banState(d, now)
  const left = timeLeft(d.expires_at, now)
  const remaining = t.left(left.h, left.m, left.s)
  // A foreign ban tells nothing about the project it began in.
  const where = d.foreign ? [] : [names.env(d.environment_id), names.service(d.service_id), d.host, d.nodes.map(names.node).join(', ')]
  const facts = [
    ...where,
    d.scope !== 'environment' && d.level === 'ban' ? t.wide[d.scope] : '',
    d.level === 'ban' && !d.shadow ? t.blocked(d.blocked) : '',
    ban || d.foreign ? '' : t.score(d.score, d.requests, d.window_minutes),
  ].filter(Boolean)
  return <li className={ban ? 'flex flex-col gap-2 px-3.5 py-3 sm:flex-row sm:items-start sm:justify-between sm:gap-4' : 'flex flex-col gap-1.5 py-3 last:pb-0'}>
    <div className="flex min-w-0 flex-1 flex-col gap-1.5">
      <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
        {!ban && <Badge tone={d.shadow || d.level === 'observe' ? 'outline' : d.level === 'ban' ? 'danger' : 'warn'}>{t.levels[d.level]}</Badge>}
        {!ban && d.shadow && <Chip>{t.shadow}</Chip>}
        <span className="break-all font-mono text-sm font-medium text-title">{d.client}</span>
        {!ban && <time dateTime={d.updated_at} title={fmtDateTime(lang, d.updated_at)} className="ml-auto font-desc text-xs text-description">{relTime(lang, d.updated_at, now)}</time>}
      </div>
      <p className="break-words text-sm text-body">{d.foreign ? t.foreign : signalSummary(d.signals, t.signals, t.signalJoin)}</p>
      <p className="break-words font-desc text-xs text-description">
        {facts.join(' · ')}
        {!ban && state && <>{facts.length > 0 && ' · '}<span className="text-subtitle">{state === 'released' ? t.released(relTime(lang, d.released_at, now)) : state === 'expired' ? t.expired : remaining}</span></>}
      </p>
    </div>
    {ban && <div className="flex shrink-0 items-center justify-between gap-3">
      <span className="font-desc text-sm tabular-nums text-subtitle">{remaining}</span>
      {action}
    </div>}
  </li>
}

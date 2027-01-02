import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ShieldCheck } from 'lucide-react'
import { useT } from '@/i18n'
import { useTelemetryText } from '@/i18n/telemetry'
import { q as queries } from '@/lib/queries'
import { wafAPI, wafStateTone, WAF_RULES_ONLY, type WAFPlatformView, type WAFProjectView, type WAFEnvironment, type WAFNode } from '@/lib/waf'
import { cn } from '@/lib/utils'
import { ErrorState, Segmented } from './common'
import { WAFOverview } from './waf-overview'
import { PlatformWAFLogs } from './waf-logs'
import { WAFEventClient, WAFEventDetails, WAFEventHead } from './waf-events'
import { WAFAPIRoutes } from './waf-api-routes'
import { WAFGatewayKeys } from './waf-gateway'
import { WAFHealth } from './waf-health'
import { formatQuantiles, normalizeWAFPath } from '@/lib/waf-traffic'
import { SettingsSkeleton } from './settings-skeleton'
import { toastError } from './toast-error'
import { canEditArchitecture, useEffectiveProjectRole } from './shell'
import { SEC_BODY, SEC_FOOT, SEC_HEAD, SwitchRow } from './project-settings'
import { Card, CardHeader, CardBody, CardFooter } from './ui/card'
import { TabCount } from './ui/tabs'
import { Button } from './ui/button'
import { Badge } from './ui/badge'
import { Field, Input, NativeSelect } from './ui/input'
import { Callout, Skeleton, toast } from './ui/feedback'
import { WAFRules } from './waf-rules'
import { WAFDetectionPanel } from './waf-detection'
import { PlatformBlocks } from './waf-ip-blocks'
import { ColdArchivePanel } from './cold-archive-panel'
import { isCustomRuleCode } from '@/lib/waf-rules'

function Choice({ label, value, onChange, disabled, children }: { label: string; value: string; onChange: (s: string) => void; disabled?: boolean; children: React.ReactNode }) {
  const id = React.useId()
  return <Field label={label} htmlFor={id}><NativeSelect id={id} value={value} disabled={disabled} onChange={e => onChange(e.target.value)}>{children}</NativeSelect></Field>
}

// Bounds mirror the server's validation so a bad value is flagged before the round trip.
const LIMITS = {
  inspect_timeout_ms: [10, 500],
  body_limit_kb: [0, 1024],
  cpu_limit: [1, 64],
  memory_limit_mb: [64, 4096],
  event_retention_days: [1, 90],
} as const
type NumberKey = keyof typeof LIMITS
const outOfRange = (key: NumberKey, v: number) => !Number.isInteger(v) || v < LIMITS[key][0] || v > LIMITS[key][1]

export function PlatformWAFSettings() {
  const q = useQuery({ queryKey: ['platform-waf'], queryFn: wafAPI.platform, refetchInterval: 10000 })
  if (q.isPending) return <SettingsSkeleton />
  if (q.isError) return <ErrorState error={q.error} onRetry={() => q.refetch()} />
  return <PlatformForm view={q.data} updatedAt={q.dataUpdatedAt} />
}

function PlatformForm({ view, updatedAt }: { view: WAFPlatformView; updatedAt: number }) {
  const T = useT(), t = T.extensions.waf.platform, states = T.extensions.moe.state, qc = useQueryClient()
  const nodes = useQuery(queries.nodes())
  const [draft, setDraft] = React.useState(view.settings)
  const [raw, setRaw] = React.useState<Partial<Record<NumberKey, string>>>({})
  const previous = React.useRef(view.settings)
  // Polling refreshes the view; only adopt it while the user has no unsaved edits.
  React.useEffect(() => { if (JSON.stringify(draft) === JSON.stringify(previous.current)) setDraft(view.settings); previous.current = view.settings }, [view.settings, draft])
  const save = useMutation({ mutationFn: () => wafAPI.putPlatform({ ...draft, client_ip: { ...draft.client_ip, mode: draft.client_ip.mode === 'custom' ? 'custom' : 'cloudflare' } }), onSuccess: v => { qc.setQueryData(['platform-waf'], v); setDraft(v.settings); setRaw({}); toast(t.saved) }, onError: e => toastError(T, e) })
  const reinstall = useMutation({ mutationFn: wafAPI.reinstall, onSuccess: () => { void qc.invalidateQueries({ queryKey: ['platform-waf'] }) }, onError: e => toastError(T, e) })
  const patch = (p: Partial<typeof draft>) => setDraft(v => ({ ...v, ...p }))
  const invalid = (Object.keys(LIMITS) as NumberKey[]).filter(k => outOfRange(k, draft[k]))
  const number = (key: NumberKey, label: string) => {
    const [min, max] = LIMITS[key], bad = invalid.includes(key)
    return <Field key={key} label={label} htmlFor={`waf-${key}`} error={bad ? t.range(min, max) : undefined}>
      <Input id={`waf-${key}`} inputMode="numeric" aria-invalid={bad || undefined} value={raw[key] ?? String(draft[key])} onChange={e => { const s = e.target.value; setRaw(r => ({ ...r, [key]: s })); patch({ [key]: s.trim() === '' ? NaN : Number(s) }) }} />
    </Field>
  }
  const [tab, setTab] = React.useState<'overview' | 'logs' | 'blocks' | 'settings'>(view.settings.enabled ? 'overview' : 'settings')
  return <div className="flex flex-col gap-5">
    <Segmented aria-label={t.views.label} value={tab} onChange={setTab} className="self-start" options={[{ value: 'overview', label: t.views.overview }, { value: 'logs', label: t.views.logs }, { value: 'blocks', label: T.extensions.waf.detection.blocks.platformTab }, { value: 'settings', label: t.views.settings }]} />
    {tab === 'overview' && <>
    <WAFOverview view={view} updatedAt={updatedAt} />
    {view.pow_stats && (view.pow_stats.issued > 0 || view.pow_stats.blocked_non_browser > 0 || view.pow_stats.auto_triggered > 0) && (
      <p className="font-desc text-xs tabular-nums text-description" data-testid="waf-pow-stats">
        {T.extensions.waf.project.attackStats(view.pow_stats)}
      </p>
    )}
    <Card>
      <CardHeader className={SEC_HEAD} title={t.nodesTitle} actions={<Button type="button" size="sm" onClick={() => reinstall.mutate()} loading={reinstall.isPending}>{t.reinstall}</Button>} />
      <CardBody className={SEC_BODY}>
        {view.nodes.length === 0 && <p className="font-desc text-sm text-description">{t.noNodes}</p>}
        <ul className="divide-y divide-border-light">{view.nodes.map(n => <li key={n.node} className="py-4 first:pt-0 last:pb-0">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <span className="break-words text-sm font-medium text-title" title={n.node}>{nodes.data?.items.find(node => node.id === n.node)?.name || n.node}</span>
            <span className="flex items-center gap-2"><Badge tone={wafStateTone(n.state)}>{states[n.state as keyof typeof states] ?? n.state}</Badge>{n.version && <span className="font-mono text-xs text-description">{n.version}</span>}</span>
          </div>
          {n.error && <p className={n.state === WAF_RULES_ONLY ? 'mt-1 text-sm text-warning-fg' : 'mt-1 text-sm text-danger-fg'} data-testid={`waf-node-note-${n.node}`}>{n.error}</p>}
          {n.state === WAF_RULES_ONLY
            ? <p className="mt-2 flex flex-wrap gap-x-4 font-desc text-sm text-description"><span>{t.rulesOnlyCounts(n)}</span></p>
            : <p className="mt-2 flex flex-wrap gap-x-4 font-desc text-sm text-description"><span>{t.memoryUsed((n.rss_bytes / 1048576).toFixed(1))}</span><span>{t.nodeCounts(n)}</span>{n.canceled !== undefined && <span>{T.extensions.waf.traffic.platform.canceled(n.canceled)}</span>}</p>}
          <NodeTimings node={n} />
        </li>)}</ul>
      </CardBody>
    </Card>
    </>}
    {tab === 'logs' && <PlatformWAFLogs />}
    {tab === 'blocks' && <PlatformBlocks />}
    {tab === 'settings' && <form noValidate onSubmit={e => { e.preventDefault(); if (invalid.length) { toast(t.fixErrors, 'info'); document.getElementById(`waf-${invalid[0]}`)?.focus(); return } save.mutate() }}>
      <Card>
        <CardHeader className={SEC_HEAD} icon={<ShieldCheck />} title={t.title} description={t.description} />
        <CardBody className={`${SEC_BODY} flex flex-col gap-5`}>
          <SwitchRow id="waf-platform-enabled" label={t.enable} checked={draft.enabled} onChange={enabled => patch({ enabled })} />
          <div className="grid gap-4 sm:grid-cols-2">
            <Choice label={t.maxParanoia} value={String(draft.max_paranoia)} onChange={v => patch({ max_paranoia: Number(v) })}>{[1, 2, 3, 4].map(n => <option key={n} value={n}>{n}</option>)}</Choice>
            <Choice label={t.failMode} value={draft.fail_mode} onChange={v => patch({ fail_mode: v as 'open' | 'closed' })}><option value="open">{t.allow}</option><option value="closed">{t.reject}</option></Choice>
            {number('inspect_timeout_ms', t.timeout)}
            {number('body_limit_kb', t.bodyLimit)}
            {number('cpu_limit', t.cpu)}
            {number('memory_limit_mb', t.memory)}
            {number('event_retention_days', t.retention)}
            <Choice label={t.ipSource} value={draft.client_ip.mode === 'custom' ? 'custom' : 'cloudflare'} onChange={v => patch({ client_ip: { ...draft.client_ip, mode: v as typeof draft.client_ip.mode, header: draft.client_ip.header || 'X-Real-IP' } })}><option value="cloudflare">{t.automatic}</option><option value="custom">{t.customProxy}</option></Choice>
          </div>
          {draft.client_ip.mode === 'custom' && <div className="grid gap-4 sm:grid-cols-2">
            <Choice label={t.ipHeader} value={draft.client_ip.header || 'X-Real-IP'} onChange={header => patch({ client_ip: { ...draft.client_ip, header } })}>{['X-Real-IP', 'X-Forwarded-For', 'True-Client-IP', 'Fastly-Client-IP'].map(v => <option key={v}>{v}</option>)}</Choice>
            <Field label={t.cidrs} htmlFor="waf-cidrs" hint={t.cidrsHint}><Input id="waf-cidrs" className="font-mono" value={draft.client_ip.trusted_cidrs.join(', ')} onChange={e => patch({ client_ip: { ...draft.client_ip, trusted_cidrs: e.target.value.split(',').map(s => s.trim()).filter(Boolean), header: draft.client_ip.header || 'X-Real-IP' } })} /></Field>
          </div>}
          {draft.client_ip.mode !== 'custom' && <Callout tone={view.cloudflare_ranges.error ? 'warn' : undefined}>{t.cloudflare}{view.cloudflare_ranges.error && <> {view.cloudflare_ranges.error}</>}</Callout>}
          <SwitchRow id="waf-allow-block" label={t.allowBlock} checked={draft.allow_block_mode} onChange={allow_block_mode => patch({ allow_block_mode })} />
          <p className="font-desc text-sm text-description">{t.softLimits}</p>
        </CardBody>
        <CardFooter className={cn(SEC_FOOT, 'justify-end')}><Button type="submit" variant="primary" loading={save.isPending}>{T.common.save}</Button></CardFooter>
      </Card>
    </form>}
  </div>
}

/** The last hour's inspection times of a node and what its engine says about itself. */
function NodeTimings({ node: n }: { node: WAFNode }) {
  const p = useT().extensions.waf.traffic.platform
  const h = n.timings, e = n.engine
  if (!h && !e) return null
  return <div className="mt-1 flex flex-col gap-1 font-desc text-sm text-description" data-testid={`waf-node-timings-${n.node}`}>
    {h && h.requests > 0 && <p className="flex flex-wrap gap-x-4"><span>{p.lastHour(h.requests)}</span><span className="tabular-nums">{p.total(formatQuantiles(h.total_ms))}</span><span>{p.timeouts(h.timeouts)}</span><span>{p.canceled(h.outcomes.client_canceled ?? 0)}</span></p>}
    {e && <details><summary className="cursor-pointer text-subtitle">{p.engine}</summary>
      <p className="mt-1 flex flex-wrap gap-x-4 tabular-nums"><span>{p.slots(e.in_use, e.slots)}</span><span>{p.waiting(e.waiting)}</span><span>{p.abandoned(e.abandoned, e.abandoned_total)}</span><span>{p.cpu(e.cpu_percent.toFixed(0))}</span><span>{p.heap((e.heap_bytes / 1048576).toFixed(0))}</span><span>{p.gc(e.gc_pause_ms.toFixed(0), e.gc_cpu_percent.toFixed(1))}</span></p>
    </details>}
  </div>
}

export function ProjectWAFSettings({ org, project }: { org: string; project: string }) {
  const q = useQuery({ queryKey: ['project-waf', org, project], queryFn: () => wafAPI.project(org, project) })
  if (q.isPending) return <SettingsSkeleton />
  if (q.isError) return <ErrorState error={q.error} onRetry={() => q.refetch()} />
  return <ProjectForm key={`${org}:${project}`} org={org} project={project} view={q.data} />
}

type AttackEnvRaw = { rps?: string; ttl?: string; bypass?: string }

function ProjectForm({ org, project, view }: { org: string; project: string; view: WAFProjectView }) {
  const T = useT(), t = T.extensions.waf.project, telT = useTelemetryText(), qc = useQueryClient()
  const writable = canEditArchitecture(useEffectiveProjectRole(org, project))
  const [draft, setDraft] = React.useState(view.settings)
  const [attackRaw, setAttackRaw] = React.useState<Record<'production' | 'previews', AttackEnvRaw>>({ production: {}, previews: {} })
  const previous = React.useRef(view.settings)
  React.useEffect(() => {
    if (JSON.stringify(draft) === JSON.stringify(previous.current)) {
      setDraft(view.settings)
      setAttackRaw({ production: {}, previews: {} })
    }
    previous.current = view.settings
  }, [view.settings, draft])
  const [rule, setRule] = React.useState(''), [path, setPath] = React.useState(''), [target, setTarget] = React.useState('')
  const [match, setMatch] = React.useState<'' | 'exact' | 'segment'>('exact')
  const [requestID, setRequestID] = React.useState(''), [before, setBefore] = React.useState('')
  const [trendRange, setTrendRange] = React.useState<'7d' | '30d' | '90d' | '180d' | '1y' | '3y'>('30d')
  const [tab, setTab] = React.useState<'protection' | 'detection' | 'rules' | 'routes' | 'exclusions' | 'events' | 'timing' | 'gateway'>('protection')
  const stats = useQuery({ queryKey: ['waf-stats', org, project], queryFn: () => wafAPI.stats(org, project), refetchInterval: 10000 })
  const trend = useQuery({ queryKey: ['waf-trend', org, project, trendRange], queryFn: () => wafAPI.trend(org, project, trendRange), enabled: tab === 'events', refetchInterval: 60000 })
  const events = useQuery({ queryKey: ['waf-events', org, project, requestID, before], queryFn: () => wafAPI.events(org, project, requestID, before), refetchInterval: 10000 })
  const services = useQuery(queries.services(org, project))
  const envs = useQuery(queries.environments(org, project))
  const serviceName = (id: string) => services.data?.items.find(s => s.id === id)?.name ?? (services.data ? t.unknown : id)
  const envName = (id: string) => envs.data?.items.find(e => e.id === id)?.name ?? (envs.data ? t.unknown : id)
  const save = useMutation({
    mutationFn: () => {
      // Rules and API routes save themselves too.
      const { rules: _rules, next_rule_code: _next, api_routes: _routes, ...rest } = draft
      // Attack detection saves itself: sending the copy in this draft could undo it.
      const normEnv = ({ detection: _detection, ...env }: WAFEnvironment): WAFEnvironment => {
        if (!env.attack_mode) return env
        const rps = env.attack_mode.auto_trigger_rps ?? 0
        const ttl = env.attack_mode.ttl_minutes ?? 30
        return {
          ...env,
          attack_mode: {
            ...env.attack_mode,
            auto_trigger_rps: rps <= 0 ? 0 : Math.max(10, Math.min(100000, Math.trunc(rps))),
            ttl_minutes: Math.max(5, Math.min(1440, Math.trunc(ttl) || 30)),
          },
        }
      }
      return wafAPI.putProject(org, project, { ...rest, production: normEnv(rest.production), previews: normEnv(rest.previews) })
    },
    onSuccess: v => {
      qc.setQueryData(['project-waf', org, project], v)
      setDraft(v.settings)
      setAttackRaw({ production: {}, previews: {} })
      previous.current = v.settings
      toast(v.routes_warning || t.saved)
    },
    onError: e => toastError(T, e),
  })
  // A tab picked from "More" sits at the end of the strip, off a phone's screen.
  const tabs = React.useRef<HTMLDivElement>(null)
  React.useEffect(() => { if ((tab === 'timing' || tab === 'gateway') && tabs.current) tabs.current.scrollLeft = tabs.current.scrollWidth }, [tab])
  const ruleBad = rule !== '' && !/^9\d{5}$/.test(rule)
  // Exact and "and below" compare a fixed path; "starts with" takes what is typed, as before.
  const exclusionPath = match && path.trim() ? normalizeWAFPath(path.trim()) : path.trim()
  const pathBad = exclusionPath === null
  const full = draft.exclusions.length >= 200
  const [focusCode, setFocusCode] = React.useState<number>()
  const ruleCount = view.settings.rules?.length ?? 0
  const ruleName = (code: number) => view.settings.rules?.find(r => r.code === code)?.name
  const ssrfName = (id: number): string | undefined => T.extensions.waf.detection.ssrfRules[id]
  const openRule = (code: number) => { setFocusCode(code); setTab('rules') }
  const clearFocus = React.useCallback(() => setFocusCode(undefined), [])
  const prepare = (id: number) => { setRule(String(id)); setTab('exclusions'); requestAnimationFrame(() => document.getElementById('waf-rule')?.focus()) }

  const envRow = (key: 'production' | 'previews') => {
    const env = draft[key], update = (p: Partial<WAFEnvironment>) => setDraft(s => ({ ...s, [key]: { ...s[key], ...p } }))
    const am = env.attack_mode ?? { enabled: false, difficulty: 18, ttl_minutes: 30, auto_trigger_rps: 0, bypass_paths: [] }
    const updateAM = (p: Partial<NonNullable<WAFEnvironment['attack_mode']>>) =>
      update({ attack_mode: { enabled: am.enabled, difficulty: am.difficulty ?? 18, ttl_minutes: am.ttl_minutes ?? 30, auto_trigger_rps: am.auto_trigger_rps ?? 0, bypass_paths: am.bypass_paths ?? [], ...p } })
    const rawEnv = attackRaw[key]
    const setRawField = (patch: Partial<AttackEnvRaw>) =>
      setAttackRaw(r => ({ ...r, [key]: { ...r[key], ...patch } }))
    const showAMConfig = !!am.enabled || (am.auto_trigger_rps ?? 0) > 0
    const ssrf = T.extensions.waf.detection.ssrf
    return <div key={key} className="flex flex-col gap-4 py-4 first:pt-0">
      <SwitchRow id={`waf-${key}`} label={key === 'production' ? t.production : t.previews} checked={env.enabled} disabled={!writable || !view.platform_enabled} onChange={enabled => update({ enabled })} />
      <div className="grid gap-3 sm:grid-cols-3">
        <Choice label={t.mode} value={env.mode} disabled={!writable} onChange={mode => update({ mode: mode as 'log' | 'block' })}><option value="log">{t.logOnly}</option><option value="block" disabled={!view.allow_block_mode}>{t.block}</option></Choice>
        <Choice label={t.paranoia} value={String(env.paranoia)} disabled={!writable} onChange={v => update({ paranoia: Number(v) })}>{[1, 2, 3, 4].map(n => <option key={n} value={n} disabled={n > view.max_paranoia}>{n}{n > view.max_paranoia ? t.platformLimited : ''}</option>)}</Choice>
        <Choice label={t.failMode} value={env.fail_mode} disabled={!writable} onChange={v => update({ fail_mode: v as WAFEnvironment['fail_mode'] })}><option value="inherit">{t.inherit}</option><option value="open">{t.allow}</option><option value="closed">{t.reject}</option></Choice>
      </div>
      <div className="grid items-end gap-x-3 gap-y-1.5 sm:grid-cols-3">
        <Choice label={ssrf.label} value={env.ssrf || 'log'} disabled={!writable} onChange={v => update({ ssrf: v as WAFEnvironment['ssrf'] })}><option value="log">{ssrf.modes.log}</option><option value="block" disabled={env.mode !== 'block'}>{ssrf.modes.block}</option><option value="off">{ssrf.modes.off}</option></Choice>
        <p className="font-desc text-xs text-description sm:col-span-2">{ssrf.hint}{env.mode !== 'block' && <span className="block">{ssrf.needsBlock}</span>}</p>
      </div>
      <SwitchRow id={`waf-${key}-response`} label={t.responseHeaders} hint={t.responseHeadersHint} checked={env.response_headers} disabled={!writable} onChange={response_headers => update({ response_headers })} />
      <SwitchRow id={`waf-${key}-attack`} label={t.attackMode} hint={t.attackModeHint} checked={!!am.enabled} disabled={!writable} onChange={enabled => updateAM({ enabled })} />
      <div className="grid gap-3 rounded-lg border border-border-light bg-fill-weak p-3.5 sm:grid-cols-2">
        <Field label={t.attackAutoRps} htmlFor={`waf-${key}-attack-rps`} hint={t.attackAutoRpsHint}>
          <Input
            id={`waf-${key}-attack-rps`}
            inputMode="numeric"
            disabled={!writable}
            className="font-mono"
            value={rawEnv.rps ?? String(am.auto_trigger_rps ?? 0)}
            onChange={e => {
              const s = e.target.value
              setRawField({ rps: s })
              const n = Math.trunc(Number(s))
              if (s.trim() === '' || Number.isNaN(n) || n <= 0) {
                updateAM({ auto_trigger_rps: 0 })
              } else {
                updateAM({ auto_trigger_rps: Math.min(100000, n) })
              }
            }}
            onBlur={() => {
              const cur = am.auto_trigger_rps ?? 0
              const norm = cur <= 0 ? 0 : Math.max(10, Math.min(100000, cur))
              updateAM({ auto_trigger_rps: norm })
              setRawField({ rps: undefined })
            }}
          />
        </Field>
        {showAMConfig && (
          <Choice label={t.attackDifficulty} value={String(am.difficulty ?? 18)} disabled={!writable} onChange={v => updateAM({ difficulty: Number(v) })}>
            {[14, 16, 18, 20, 22].map(bits => <option key={bits} value={bits}>{bits} bits</option>)}
          </Choice>
        )}
        {showAMConfig && (
          <Field label={t.attackTtl} htmlFor={`waf-${key}-attack-ttl`}>
            <Input
              id={`waf-${key}-attack-ttl`}
              inputMode="numeric"
              disabled={!writable}
              className="font-mono"
              value={rawEnv.ttl ?? String(am.ttl_minutes ?? 30)}
              onChange={e => {
                const s = e.target.value
                setRawField({ ttl: s })
                const n = Math.trunc(Number(s))
                if (s.trim() !== '' && !Number.isNaN(n)) {
                  updateAM({ ttl_minutes: n })
                }
              }}
              onBlur={() => {
                const norm = Math.max(5, Math.min(1440, am.ttl_minutes || 30))
                updateAM({ ttl_minutes: norm })
                setRawField({ ttl: undefined })
              }}
            />
          </Field>
        )}
        {showAMConfig && (
          <Field label={t.attackBypass} htmlFor={`waf-${key}-attack-bypass`} hint={t.attackBypassHint}>
            <Input
              id={`waf-${key}-attack-bypass`}
              disabled={!writable}
              className="font-mono"
              placeholder="/healthz, /api/webhooks/"
              value={rawEnv.bypass ?? (am.bypass_paths ?? []).join(', ')}
              onChange={e => {
                const s = e.target.value
                setRawField({ bypass: s })
                updateAM({ bypass_paths: s.split(',').map(p => p.trim()).filter(Boolean) })
              }}
              onBlur={() => setRawField({ bypass: undefined })}
            />
          </Field>
        )}
      </div>
      {env.fail_mode === 'closed' && <Callout tone="warn">{t.failClosedWarn}</Callout>}
    </div>
  }

  return <Card>
      <CardHeader className={SEC_HEAD} icon={<ShieldCheck />} title={t.title} description={tab === 'detection' || tab === 'routes' || tab === 'timing' || tab === 'gateway' ? undefined : t.description} />
      <CardBody className={`${SEC_BODY} flex flex-col gap-5`}>
        {!view.platform_enabled && tab !== 'detection' && tab !== 'gateway' && <Callout>{t.platformOff}</Callout>}
        {view.rules_warning && <Callout tone="warn">{view.rules_warning}</Callout>}
        {view.pow_warning && <Callout tone="warn">{view.pow_warning}</Callout>}
        {view.routes_warning && <Callout tone="warn">{view.routes_warning}</Callout>}
        {view.api_routes_warning && <Callout tone="warn">{view.api_routes_warning}</Callout>}
        <div ref={tabs} className="-mx-1 overflow-x-auto px-1 scrollbar-none">
          <Segmented aria-label={t.views.label} value={tab} onChange={setTab} overflowAfter="events" options={[
            { value: 'protection', label: t.views.protection },
            { value: 'detection', label: T.extensions.waf.detection.tab },
            { value: 'rules', label: <>{T.extensions.waf.rules.tab} <TabCount>{ruleCount}</TabCount></> },
            { value: 'routes', label: <>{T.extensions.waf.traffic.tabs.routes} <TabCount>{view.settings.api_routes?.length ?? 0}</TabCount></> },
            { value: 'exclusions', label: <>{t.views.exclusions} <TabCount>{draft.exclusions.length}</TabCount></> },
            { value: 'events', label: <>{t.views.events} <TabCount>{stats.data?.total ?? '—'}</TabCount></> },
            { value: 'timing', label: T.extensions.waf.traffic.tabs.timing },
            { value: 'gateway', label: T.extensions.waf.traffic.tabs.gateway },
          ]} />
        </div>

        {tab === 'detection'
          ? <WAFDetectionPanel org={org} project={project} view={view} writable={writable} />
          : tab === 'routes' ? <WAFAPIRoutes org={org} project={project} view={view} writable={writable} />
          : tab === 'timing' ? <WAFHealth org={org} project={project} />
          : tab === 'gateway' ? <WAFGatewayKeys org={org} project={project} writable={writable} />
          : <form className="flex flex-col gap-5" onSubmit={e => { e.preventDefault(); if (tab !== 'events' && tab !== 'rules') save.mutate() }}>
        {tab === 'protection' && <>
          <div className="divide-y divide-border-light">{envRow('production')}{envRow('previews')}</div>
          <SwitchRow id="waf-api-compat" label={t.apiCompat} hint={t.apiCompatHint} checked={draft.api_compat} disabled={!writable} onChange={api_compat => setDraft(s => ({ ...s, api_compat }))} />
          <SwitchRow id="waf-repo" label={t.repoConfig} hint={t.repoConfigHint} checked={draft.allow_repo_config} disabled={!writable} onChange={allow_repo_config => setDraft(s => ({ ...s, allow_repo_config }))} />
        </>}

        {tab === 'rules' && <WAFRules org={org} project={project} view={view} writable={writable} focusCode={focusCode} onFocused={clearFocus} onApiCompat={api_compat => setDraft(s => ({ ...s, api_compat }))} />}

        {tab === 'exclusions' && <section className="flex flex-col gap-3">
          <p className="font-desc text-sm text-description">{t.exclusionsHint}</p>
          {draft.exclusions.length === 0
            ? <p className="font-desc text-sm text-description">{t.exclusionsEmpty}</p>
            : <ul className="divide-y divide-border-light border-t border-border-light">{draft.exclusions.map((x, i) => <li key={x.id || i} className="flex flex-wrap items-center justify-between gap-3 py-2.5 last:pb-0">
              <span className="flex min-w-0 flex-wrap items-center gap-x-4 gap-y-1 text-sm">
                <span className="font-mono font-medium text-title">{x.rule_id}</span>
                {ssrfName(x.rule_id) && <span className="text-body">{ssrfName(x.rule_id)}</span>}
                <span className="text-description">{T.extensions.waf.traffic.exclusion.matchLabel}: {x.path_prefix ? <><code className="font-mono text-body">{x.path_prefix}</code> {T.extensions.waf.traffic.exclusion.match[x.path_match || 'prefix']}</> : t.allPaths}</span>
                <span className="text-description">{t.target}: {x.target ? <code className="font-mono text-body">{x.target}</code> : t.allTargets}</span>
              </span>
              {writable && <Button type="button" size="sm" variant="danger-ghost" onClick={() => setDraft(s => ({ ...s, exclusions: s.exclusions.filter((_, n) => n !== i) }))}>{t.remove}</Button>}
            </li>)}</ul>}
          {writable && <>
            <div className="grid gap-3 sm:grid-cols-2">
              <Field label={t.rule} htmlFor="waf-rule" hint={ruleBad ? undefined : t.ruleHint} error={ruleBad ? t.ruleInvalid : undefined}><Input id="waf-rule" inputMode="numeric" className="font-mono" aria-invalid={ruleBad || undefined} value={rule} onChange={e => setRule(e.target.value.trim())} placeholder="941100" /></Field>
              <Field label={t.target + t.optional} htmlFor="waf-target"><Input id="waf-target" className="font-mono" value={target} onChange={e => setTarget(e.target.value)} placeholder="ARGS:content" /></Field>
              <Field label={T.extensions.waf.traffic.editor.path + t.optional} htmlFor="waf-path" error={pathBad ? T.extensions.waf.traffic.exclusion.invalidPath : undefined}><Input id="waf-path" className="font-mono" aria-invalid={pathBad || undefined} value={path} onChange={e => setPath(e.target.value)} placeholder="/api/posts" /></Field>
              <Choice label={T.extensions.waf.traffic.exclusion.matchLabel} value={match || 'prefix'} onChange={v => setMatch(v === 'prefix' ? '' : v as 'exact' | 'segment')}>
                {(['exact', 'segment', 'prefix'] as const).map(m => <option key={m} value={m}>{T.extensions.waf.traffic.exclusion.match[m]}</option>)}
              </Choice>
            </div>
            <div className="flex flex-wrap items-center gap-3">
              <Button type="button" disabled={!/^9\d{5}$/.test(rule) || full || pathBad} onClick={() => { setDraft(s => ({ ...s, exclusions: [...s.exclusions, { rule_id: Number(rule), path_prefix: exclusionPath ?? '', ...(match && exclusionPath ? { path_match: match } : {}), target: target.trim() }] })); setRule(''); setPath(''); setTarget('') }}>{t.add}</Button>
              <span className="font-desc text-sm text-description">{full ? t.limit : t.addHint}</span>
            </div>
          </>}
        </section>}

        {tab === 'events' && <div className="flex flex-col gap-4">
          <div className="flex flex-col gap-3 rounded-lg bg-fill-weak p-3.5">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <span className="text-sm font-medium text-subtitle">{telT.wafTrendTitle}</span>
              <div className="-mx-1 max-w-full overflow-x-auto px-1 scrollbar-none">
                <Segmented
                  size="sm"
                  aria-label={telT.wafTrendTitle}
                  value={trendRange}
                  onChange={setTrendRange}
                  overflowAfter="90d"
                  options={(['7d', '30d', '90d', '180d', '1y', '3y'] as const).map((r) => ({
                    value: r,
                    label: T.edgeTraffic.ranges[r] ?? T.metrics.range[r as keyof typeof T.metrics.range] ?? r,
                  }))}
                />
              </div>
            </div>
            {(() => {
              if (trend.isPending) {
                return <Skeleton className="h-20 w-full rounded" />
              }
              if (trend.isError) {
                return <ErrorState error={trend.error} onRetry={() => trend.refetch()} />
              }
              const totals = (trend.data?.items ?? []).filter((d) => d.rule_id === 0)
              const byDay = new Map<string, { blocked: number; logged: number }>()
              for (const row of totals) {
                const key = row.day.slice(0, 10)
                const cur = byDay.get(key) ?? { blocked: 0, logged: 0 }
                if (row.action === 'block') cur.blocked += row.count
                else cur.logged += row.count
                byDay.set(key, cur)
              }
              const days = [...byDay.entries()].sort(([a], [b]) => a.localeCompare(b))
              if (days.length === 0) {
                return <p className="font-desc text-xs text-description">{telT.wafTrendEmpty}</p>
              }
              const sumBlocked = days.reduce((s, [, v]) => s + v.blocked, 0)
              const sumLogged = days.reduce((s, [, v]) => s + v.logged, 0)
              const bars: Array<[string, { blocked: number; logged: number; label: string }]> =
                days.length > 120
                  ? (() => {
                      const byWeek = new Map<string, { blocked: number; logged: number }>()
                      for (const [day, v] of days) {
                        const d = new Date(`${day}T00:00:00Z`)
                        let wk = day
                        if (!Number.isNaN(d.getTime())) {
                          d.setUTCDate(d.getUTCDate() - ((d.getUTCDay() + 6) % 7))
                          wk = d.toISOString().slice(0, 10)
                        }
                        const cur = byWeek.get(wk) ?? { blocked: 0, logged: 0 }
                        cur.blocked += v.blocked
                        cur.logged += v.logged
                        byWeek.set(wk, cur)
                      }
                      return [...byWeek.entries()]
                        .sort(([a], [b]) => a.localeCompare(b))
                        .map(([wk, v]) => [wk, { ...v, label: telT.wafTrendWeek(wk) }])
                    })()
                  : days.map(([day, v]) => [day, { ...v, label: day }])
              const maxBar = Math.max(1, ...bars.map(([, v]) => v.blocked + v.logged))
              return (
                <div className="flex flex-col gap-2">
                  <div className="flex flex-wrap gap-4 font-desc text-xs tabular-nums text-description">
                    <span>{telT.wafTrendBlocked}: <strong className="text-danger-fg">{sumBlocked.toLocaleString()}</strong></span>
                    <span>{telT.wafTrendLogged}: <strong className="text-title">{sumLogged.toLocaleString()}</strong></span>
                  </div>
                  <div
                    role="img"
                    className={cn(
                      'flex h-16 items-end overflow-hidden rounded bg-surface px-1 pt-1',
                      bars.length > 90 ? 'gap-0' : 'gap-px',
                    )}
                    aria-label={telT.wafTrendTitle}
                  >
                    {bars.map(([key, v]) => {
                      const total = v.blocked + v.logged
                      const hPct = Math.max(6, Math.round((total / maxBar) * 100))
                      return (
                        <div
                          key={key}
                          className="flex min-w-0 flex-1 flex-col justify-end"
                          style={{ height: `${hPct}%` }}
                          title={`${v.label}: ${telT.wafTrendBlocked} ${v.blocked.toLocaleString()}, ${telT.wafTrendLogged} ${v.logged.toLocaleString()}`}
                        >
                          {v.blocked > 0 && <div className="w-full bg-danger/80" style={{ flex: v.blocked }} />}
                          {v.logged > 0 && <div className="w-full bg-info/60" style={{ flex: v.logged }} />}
                        </div>
                      )
                    })}
                  </div>
                </div>
              )
            })()}
          </div>
          <p className="font-desc text-sm text-description">{t.eventsDescription} {stats.data && t.retained(stats.data.total, stats.data.blocked, stats.data.logged)}{stats.data?.blocked_requests !== undefined && ` ${T.extensions.waf.detection.requestTotals(stats.data.blocked_requests, stats.data.logged_requests ?? 0)}`}</p>
          <Field label={t.filter} htmlFor="waf-request-id"><Input id="waf-request-id" className="font-mono" value={requestID} onChange={e => { setRequestID(e.target.value); setBefore('') }} /></Field>
          {events.isError && <ErrorState error={events.error} onRetry={() => events.refetch()} />}
          {events.data?.items.length === 0 && <p className="font-desc text-sm text-description">{t.noEvents}</p>}
          <ul className="divide-y divide-border-light">{events.data?.items.map(e => <li key={e.id} className="flex flex-col gap-2 py-4 first:pt-0">
            <WAFEventHead event={e} action={t.action[e.action] ?? e.action} />
            <p className="flex flex-wrap gap-x-4 gap-y-1 font-desc text-xs text-description">
              <span>{t.environment}: <span className="text-body">{envName(e.environment_id)}</span></span>
              <span>{t.service}: <span className="text-body">{serviceName(e.service_id)}</span></span>
              <WAFEventClient event={e} />
              {e.content_type && e.content_type !== '*' && <span className="font-mono">{e.content_type}</span>}
              <button type="button" className="break-all font-mono underline decoration-border hover:text-title" onClick={() => { setRequestID(e.request_id); setBefore('') }}>{e.request_id}</button>
              <WAFEventDetails event={e} />
            </p>
            {e.matches.length > 0 && <div className="flex flex-wrap gap-2">{e.matches.map(m => isCustomRuleCode(m.rule_id)
              ? <Button key={m.rule_id} type="button" size="sm" variant="outline" onClick={() => openRule(m.rule_id)} title={T.extensions.waf.rules.openRule(m.rule_id)}><span className="font-mono tabular-nums">{m.rule_id}</span>{ruleName(m.rule_id) ?? T.extensions.waf.rules.customRule(m.rule_id)}</Button>
              : writable ? <Button key={m.rule_id} type="button" size="sm" className="h-auto min-h-8 whitespace-normal py-1" onClick={() => prepare(m.rule_id)}>{t.exclude(m.rule_id)}{ssrfName(m.rule_id) && <span className="font-normal text-description">{ssrfName(m.rule_id)}</span>}</Button>
              : ssrfName(m.rule_id) && <Badge key={m.rule_id} tone="outline">{m.rule_id} {ssrfName(m.rule_id)}</Badge>)}</div>}
          </li>)}</ul>
          {(before || events.data?.next) && <div className="flex gap-2">{before && <Button type="button" onClick={() => setBefore('')}>{t.latest}</Button>}{events.data?.next && <Button type="button" onClick={() => setBefore(events.data!.next)}>{t.older}</Button>}</div>}
          <ColdArchivePanel org={org} dataset="waf-events" />
        </div>}
            {writable && tab !== 'events' && tab !== 'rules' && <CardFooter className={cn(SEC_FOOT, 'mt-0 justify-end')}><Button type="submit" variant="primary" loading={save.isPending}>{T.common.save}</Button></CardFooter>}
          </form>}
      </CardBody>
  </Card>
}

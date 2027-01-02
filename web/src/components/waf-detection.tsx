import * as React from 'react'
import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Ban, Plus, SlidersHorizontal, Trash2 } from 'lucide-react'
import { fmtDateTime, relTime, useLang, useT } from '@/i18n'
import { ApiError } from '@/lib/api'
import { q as queries } from '@/lib/queries'
import { wafAPI, type WAFProjectView } from '@/lib/waf'
import {
  DETECTION_NUMBERS, WAF_APP_EVENTS, WAF_MAX_EVENT_KEYS, WAF_MAX_GROUP_CLIENTS, WAF_SIGNALS, banActive, banState, detectionError, detectionForm, detectionFormErrors, detectionPatch, signalSummary, topSignals,
  type DetectionForm, type DetectionNumber, type WAFScanGroup, type WAFDetection, type WAFDetectionFilters, type WAFDetectionLevel, type WAFDetectionMode, type WAFDetectionNode, type WAFDetectionPolicy, type WAFEventKey,
} from '@/lib/waf-detection'
import { BlockDialog, BlockTable, EmptyList, EndedBlocks, EndedToggle, Facts, useActiveBlocks, useManualBlocks, useNodeList, useNow, usePage, useTimeLeft, type BlockPrefill, type BlockRow } from './waf-ip-blocks'
import { blockActive, blockReason, type WAFIPBlock } from '@/lib/waf-ip-blocks'
import { CopyButton, ErrorState, Segmented } from './common'
import { visibleEnvs } from './preview'
import { ConfirmDialog } from './confirm'
import { can, useOrgRole } from './shell'
import { toastError } from './toast-error'
import { Badge, Chip } from './ui/badge'
import { Button } from './ui/button'
import { DataTable, columnHelper } from './ui/data-table'
import { Dialog, DialogContent } from './ui/dialog'
import { Tooltip } from './ui/menu'
import { Callout, Skeleton, toast } from './ui/feedback'
import { Checkbox, Field, Input, NativeSelect, Textarea } from './ui/input'
import { Pagination, useCursorPagination } from './ui/pagination'
import { TabCount } from './ui/tabs'

type Kind = 'production' | 'previews'
const MODES: WAFDetectionMode[] = ['off', 'observe', 'enforce']
const LEVELS: WAFDetectionLevel[] = ['observe', 'limit', 'ban']
// Few enough that the modes, the list and its pager share one laptop screen.
const PAGE = 5
const MAX_BANS = 200

/** The Attack detection tab: each environment kind's mode, and one list of what is blocked now (by hand or by
 *  detection) or of what was seen. */
export function WAFDetectionPanel({ org, project, view, writable }: { org: string; project: string; view: WAFProjectView; writable: boolean }) {
  const owner = can(useOrgRole(org), 'owner')
  const active = useDetections(org, project, { active: true }, MAX_BANS)
  const policies = (['production', 'previews'] as const).map((kind) => [kind, view.settings[kind].detection] as const)
  const guarding = policies.some(([, p]) => p && p.mode !== 'off')
  const blocks = useActiveBlocks({ org, project })
  // Manual blocks act whatever the modes are, and their list knows more agents that cannot enforce them.
  const nodes = blocks.data?.items.length ? blocks.data.nodes : guarding ? active.data?.pages[0]?.nodes ?? [] : []

  return <div className="flex flex-col gap-4">
    <div className="grid gap-x-8 gap-y-4 lg:grid-cols-2">
      {policies.map(([kind, policy]) => policy && <EnvPolicy key={kind} org={org} project={project} kind={kind} policy={policy} writable={writable} owner={owner} />)}
    </div>
    {/* The node notes say the same by name. */}
    {active.isError && view.detection_warning && <Callout tone="warn">{view.detection_warning}</Callout>}
    <NodeNotes nodes={nodes} />
    <Detections org={org} project={project} writable={writable} owner={owner} active={active} blocks={blocks} />
  </div>
}

function NodeNotes({ nodes }: { nodes: WAFDetectionNode[] }) {
  const t = useT().extensions.waf.detection.nodes
  const nodeList = useNodeList()
  const named = (state: WAFDetectionNode['state']) => nodeList(nodes.filter((n) => n.state === state).map((n) => n.node))
  const notes = [
    { state: 'unsupported', tone: 'danger', title: t.unsupportedTitle, body: t.unsupported },
    { state: 'offline', tone: 'warn', title: t.offlineTitle, body: t.offline },
    { state: 'syncing', tone: 'info', title: t.syncingTitle, body: t.syncing },
  ] as const
  return <>{notes.map((n) => { const names = named(n.state); return names && <Callout key={n.state} tone={n.tone}><span className="font-medium">{n.title(names)}</span>{t.sep}{n.body}</Callout> })}</>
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
  const [editing, setEditing] = React.useState(false)
  const save = useSaveDetection(org, project, kind)
  const setMode = (mode: WAFDetectionMode) => save.mutate({ mode }, { onSuccess: () => setConfirming(false), onError: (e) => toastError(T, e) })
  const name = t[kind]
  return <section className="flex flex-col gap-1.5" aria-labelledby={`waf-detection-${kind}`}>
    <div className="flex flex-wrap items-center gap-2">
      <h4 id={`waf-detection-${kind}`} className="mr-auto text-base font-medium text-title">{name}</h4>
      <fieldset disabled={!writable || save.isPending} className="min-w-0 disabled:opacity-60 max-sm:order-last max-sm:w-full">
        <Segmented size="sm" aria-label={t.modeLabel(name)} value={policy.mode} options={MODES.map((m) => ({ value: m, label: t.modes[m] }))}
          onChange={(mode) => { if (mode === policy.mode) return; if (mode === 'enforce') setConfirming(true); else setMode(mode) }} />
      </fieldset>
      <Tooltip content={t.advanced}><Button type="button" size="icon-sm" aria-label={t.settingsTitle(name)} onClick={() => setEditing(true)}><SlidersHorizontal /></Button></Tooltip>
    </div>
    <p className="font-desc text-xs text-description">{t.modeHint[policy.mode]}</p>
    <ConfirmDialog open={confirming} onOpenChange={setConfirming} title={t.enforceTitle(name)} body={t.enforceBody(policy.ban_minutes, policy.repeat_ban_minutes, policy.max_ban_minutes)}
      confirmLabel={t.enforceConfirm} loading={save.isPending} onConfirm={() => setMode('enforce')} />
    <Dialog open={editing} onOpenChange={setEditing}>
      {editing && <PolicyDialog org={org} project={project} kind={kind} policy={policy} writable={writable} owner={owner} onSaved={() => setEditing(false)} />}
    </Dialog>
  </section>
}

type Group = 'limits' | 'weights' | 'exceptions' | 'events'
const groupOf = (field: string): Group => field.startsWith('weights') ? 'weights' : field === 'allow_ips' || field === 'exempt_paths' ? 'exceptions' : field === 'app_events_off' ? 'events' : 'limits'

/** The tuning of one environment kind, in short groups instead of one long form. */
function PolicyDialog({ org, project, kind, policy, writable, owner, onSaved }: { org: string; project: string; kind: Kind; policy: WAFDetectionPolicy; writable: boolean; owner: boolean; onSaved: () => void }) {
  const T = useT(), t = T.extensions.waf.detection
  const [form, setForm] = React.useState(() => detectionForm(policy))
  const [group, setGroup] = React.useState<Group>('limits')
  const [apiError, setApiError] = React.useState<{ field: string; message: string } | null>(null)
  // Values of keys made here, by ID: kept in memory while the dialog is open, across its groups.
  const [made, setMade] = React.useState<Record<string, string>>({})
  const save = useSaveDetection(org, project, kind)
  const errors = detectionFormErrors(form)
  const patch = detectionPatch(policy, form)
  const dirty = Object.keys(patch).length > 0
  const update = (p: Partial<DetectionForm>) => { setForm((f) => ({ ...f, ...p })); setApiError(null) }
  const id = (field: string) => `waf-detection-${kind}-${field.replace('.', '-')}`
  const errorOf = (field: string) => errors[field] ? t.range(...errors[field]) : apiError?.field === field ? apiError.message : undefined
  // The field can be in a group that is not shown.
  const reveal = (field: string) => { setGroup(groupOf(field)); window.setTimeout(() => document.getElementById(id(field))?.focus(), 0) }

  const submit = (e: React.FormEvent) => {
    e.preventDefault()
    const first = Object.keys(errors)[0]
    if (first) { reveal(first); return }
    if (!dirty) return
    setApiError(null)
    save.mutate(patch, {
      onSuccess: onSaved,
      onError: (err) => {
        const found = err instanceof ApiError && err.status === 422 ? detectionError(err.message, err.field) : null
        if (!found) { toastError(T, err); return }
        setApiError(found)
        reveal(found.field)
      },
    })
  }
  const number = (key: DetectionNumber) => <Field key={key} label={t[key]} htmlFor={id(key)} error={errorOf(key)} className="justify-between">
    <Input id={id(key)} inputMode="numeric" className="font-mono" disabled={!writable}
      aria-invalid={!!errorOf(key) || undefined} value={form.numbers[key]} onChange={(e) => update({ numbers: { ...form.numbers, [key]: e.target.value } })} />
  </Field>
  const list = (key: 'allow_ips' | 'exempt_paths', label: string, hint: string, placeholder: string) => <Field label={label} htmlFor={id(key)} hint={hint} error={errorOf(key)}>
    <Textarea id={id(key)} className="font-mono" rows={4} spellCheck={false} placeholder={placeholder} disabled={!writable} aria-invalid={!!errorOf(key) || undefined}
      value={form[key]} onChange={(e) => update({ [key]: e.target.value })} />
  </Field>
  const row = (label: string, children: React.ReactNode) => <fieldset className="min-w-0"><legend className="mb-2 text-sm font-medium text-title">{label}</legend><div className="grid grid-cols-3 gap-3">{children}</div></fieldset>
  const known = apiError && (apiError.field in DETECTION_NUMBERS || ['ban_scope', 'weights', 'allow_ips', 'exempt_paths', 'app_events_off'].includes(apiError.field))
  const formId = `waf-detection-${kind}-form`

  return <DialogContent title={t.settingsTitle(t[kind])} className="sm:max-w-[600px]"
    footer={writable && <Button type="submit" form={formId} variant="primary" disabled={!dirty} loading={save.isPending}>{t.save}</Button>}>
    <form id={formId} noValidate onSubmit={submit} className="flex flex-col gap-5 pt-1">
      <Segmented size="sm" aria-label={t.settingsTitle(t[kind])} className="self-start" value={group} onChange={setGroup}
        options={(['limits', 'weights', 'exceptions', 'events'] as const).map((g) => ({ value: g, label: t.settingsGroups[g] }))} />
      {group === 'limits' && <>
        <Field label={t.banScope} htmlFor={id('ban_scope')} hint={owner ? undefined : t.ownerOnly} error={errorOf('ban_scope')}>
          <NativeSelect id={id('ban_scope')} value={form.ban_scope} disabled={!writable || (!owner && policy.ban_scope === 'organization')} onChange={(e) => update({ ban_scope: e.target.value as DetectionForm['ban_scope'] })}>
            <option value="environment">{t.scopes.environment}</option>
            <option value="project">{t.scopes.project}</option>
            <option value="organization" disabled={!owner}>{t.scopes.organization}</option>
          </NativeSelect>
        </Field>
        {row(t.scores, <>{number('observe_score')}{number('limit_score')}{number('ban_score')}</>)}
        {row(t.durations, <>{number('ban_minutes')}{number('repeat_ban_minutes')}{number('max_ban_minutes')}</>)}
        <div className="flex flex-col gap-2">
          <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">{number('limit_rpm')}{number('min_signals')}{number('min_error_percent')}{number('group_clients')}</div>
          <p className="font-desc text-sm text-description">{t.minErrorHint}</p>
          <p className="font-desc text-sm text-description">{t.groupHint}</p>
        </div>
      </>}
      {group === 'weights' && <div className="flex flex-col gap-3">
        <p className="font-desc text-sm text-description">{t.weightsHint}</p>
        <div className="grid grid-cols-2 gap-3 sm:grid-cols-3">{WAF_SIGNALS.map((signal) => {
          const key = `weights.${signal}`
          return <Field key={signal} label={t.signals[signal]} htmlFor={id(key)} error={errorOf(key)} className="justify-between">
            <Input id={id(key)} inputMode="numeric" className="font-mono" disabled={!writable} aria-invalid={!!errorOf(key) || undefined}
              value={form.weights[signal]} onChange={(e) => update({ weights: { ...form.weights, [signal]: e.target.value } })} />
          </Field>
        })}</div>
        {apiError?.field === 'weights' && <p className="font-desc text-sm text-danger-fg" role="alert">{apiError.message}</p>}
      </div>}
      {group === 'exceptions' && <>
        {list('allow_ips', t.allow_ips, t.allowHint, '203.0.113.0/24')}
        {list('exempt_paths', t.exempt_paths, t.exemptHint, '/healthz')}
      </>}
      {group === 'events' && <>
        <p className="font-desc text-sm text-description">{t.events.hint}</p>
        <EventKeys org={org} project={project} kind={kind} writable={writable} made={made} setMade={setMade} />
        <fieldset className="min-w-0" disabled={!writable}>
          <legend className="mb-2 text-sm font-medium text-title">{t.events.types}</legend>
          <div className="grid gap-x-3 gap-y-2 sm:grid-cols-3">{WAF_APP_EVENTS.map((type) => <label key={type} className="flex items-center gap-2 text-sm text-body">
            <Checkbox checked={!form.app_events_off.includes(type)} onChange={(e) => update({ app_events_off: e.target.checked ? form.app_events_off.filter((x) => x !== type) : [...form.app_events_off, type] })} />
            {t.events.type[type]}
          </label>)}</div>
          {errorOf('app_events_off') && <p className="mt-2 font-desc text-sm text-danger-fg" role="alert">{errorOf('app_events_off')}</p>}
        </fieldset>
      </>}
      {apiError && !known && <Callout tone="danger">{apiError.message}</Callout>}
    </form>
  </DialogContent>
}

/** The keys of this kind's environments. They are made and deleted at once, not with the form. */
function EventKeys({ org, project, kind, writable, made, setMade }: { org: string; project: string; kind: Kind; writable: boolean; made: Record<string, string>; setMade: React.Dispatch<React.SetStateAction<Record<string, string>>> }) {
  const T = useT(), t = T.extensions.waf.detection.events, lang = useLang(), qc = useQueryClient()
  const key = ['waf-event-keys', org, project]
  const keys = useQuery({ queryKey: key, queryFn: () => wafAPI.eventKeys(org, project) })
  const envs = useQuery(queries.environments(org, project))
  const sameKind = (e: { kind: string }) => (e.kind === 'production') === (kind === 'production')
  // Keys of a preview that is gone stay listed, so they can be deleted; none can be made for it.
  const mine = (envs.data?.items ?? []).filter(sameKind)
  const choices = visibleEnvs(envs.data?.items ?? []).filter(sameKind)
  const [chosen, setChosen] = React.useState('')
  const env = choices.find((e) => e.id === chosen) ?? choices[0]
  const [removing, setRemoving] = React.useState<WAFEventKey | null>(null)
  const refresh = () => void qc.invalidateQueries({ queryKey: key })
  const create = useMutation({ mutationFn: (id: string) => wafAPI.createEventKey(org, project, id), gcTime: 0, onSuccess: (k) => setMade((m) => ({ ...m, [k.id]: k.key ?? '' })), onError: (e) => toastError(T, e), onSettled: refresh })
  const remove = useMutation({
    mutationFn: (k: WAFEventKey) => wafAPI.deleteEventKey(org, project, k.id),
    onSuccess: (_, k) => { toast(t.removed); setMade(({ [k.id]: _gone, ...rest }) => rest) },
    onError: (e) => toastError(T, e),
    onSettled: () => { setRemoving(null); refresh() },
  })
  const items = (keys.data?.items ?? []).filter((k) => mine.some((e) => e.id === k.environment_id))
  const full = !!env && items.filter((k) => k.environment_id === env.id).length >= WAF_MAX_EVENT_KEYS
  return <section className="flex flex-col gap-2" aria-label={t.keys}>
    <div className="flex flex-wrap items-center gap-2">
      <h5 className="mr-auto text-sm font-medium text-title">{t.keys}</h5>
      {writable && <>
        {choices.length > 1 && <NativeSelect inputSize="sm" aria-label={t.environment} className="w-40" value={env?.id} onChange={(e) => setChosen(e.target.value)}>
          {choices.map((e) => <option key={e.id} value={e.id}>{e.name}</option>)}
        </NativeSelect>}
        <Button type="button" size="sm" disabled={!env || full || keys.isPending} loading={create.isPending} onClick={() => env && create.mutate(env.id)}><Plus />{t.create}</Button>
      </>}
    </div>
    {keys.isError && !keys.data ? <ErrorState error={keys.error} onRetry={() => keys.refetch()} />
      : keys.isPending || envs.isPending ? <Skeleton className="h-10 w-full rounded" />
        : items.length === 0 ? <p className="font-desc text-sm text-description">{t.keysEmpty}</p>
          : <ul className="divide-y divide-border-light rounded-lg border border-border-light">{items.map((k) => <li key={k.id} className="flex flex-col gap-1.5 px-3 py-2">
            <div className="flex items-center gap-3 text-sm">
              <span className="min-w-0 flex-1 truncate font-mono text-title">{k.id}</span>
              <span className="truncate text-body max-sm:hidden">{mine.find((e) => e.id === k.environment_id)?.name}</span>
              <span className="whitespace-nowrap font-desc text-description">{t.at(relTime(lang, k.created_at))}</span>
              {writable && <Tooltip content={t.remove}><Button type="button" size="icon-sm" variant="ghost" aria-label={`${t.remove} ${k.id}`} onClick={() => setRemoving(k)}><Trash2 /></Button></Tooltip>}
            </div>
            {made[k.id] && <div className="flex flex-col gap-1.5 pb-1">
              <div className="flex items-center gap-2"><code className="min-w-0 flex-1 truncate rounded bg-surface-strong px-2 py-1 font-mono text-xs text-body">{made[k.id]}</code><CopyButton value={made[k.id]!} /></div>
              <p className="font-desc text-xs text-description">{t.created}</p>
            </div>}
          </li>)}</ul>}
    {full && writable && <p className="font-desc text-xs text-description">{t.full}</p>}
    <ConfirmDialog open={!!removing} onOpenChange={(v) => { if (!v) setRemoving(null) }} title={t.removeTitle} body={t.removeBody} confirmLabel={t.remove} danger loading={remove.isPending}
      onConfirm={() => removing && remove.mutate(removing)} />
  </section>
}

// ---------- bans and detections ----------

function useDetections(org: string, project: string, filters: WAFDetectionFilters, limit: number) {
  return useInfiniteQuery({
    queryKey: ['waf-detections', org, project, filters, limit],
    queryFn: async ({ pageParam }) => {
      const page = await wafAPI.detections(org, project, filters, pageParam, limit)
      return { ...page, next: page.next_before ?? '' }
    },
    initialPageParam: '',
    getNextPageParam: (last) => last.next || undefined,
    refetchInterval: 10000,
  })
}

const col = columnHelper<WAFDetection>()
const signalCol = columnHelper<WAFDetection['signals'][number]>()

function Detections({ org, project, writable, owner, active, blocks }: { org: string; project: string; writable: boolean; owner: boolean; active: ReturnType<typeof useDetections>; blocks: ReturnType<typeof useActiveBlocks> }) {
  const T = useT(), t = T.extensions.waf.detection, lang = useLang(), qc = useQueryClient()
  const [env, setEnv] = React.useState(''), [level, setLevel] = React.useState<WAFDetectionLevel | ''>('')
  const recent = useDetections(org, project, { env, level }, PAGE)
  // A poll in the background must not swallow a click on Next: only loading a page counts.
  const history = useCursorPagination({ ...recent, isFetching: recent.isFetchingNextPage }, `${org} ${project} ${env} ${level}`)
  const envs = useQuery(queries.environments(org, project))
  const services = useQuery(queries.services(org, project))
  const nodeList = useNodeList()
  const loaded = active.data?.pages[0]?.items ?? []
  const manualLoaded = blocks.data?.items ?? []
  const now = useNow(loaded.length + manualLoaded.length > 0)
  // A ban that ran out between two polls leaves the list at once.
  const bans = loaded.filter((d) => banActive(d, now))
  const manualNow = manualLoaded.filter((b) => blockActive(b, now))
  const total = bans.length + manualNow.length
  const pending = active.isPending || blocks.isPending
  // Opens on what is blocked when there is any; an environment that only observes may have nothing.
  const [chosen, setChosen] = React.useState<'bans' | 'recent' | null>(null)
  const any = total > 0
  React.useEffect(() => { if (!pending) setChosen((c) => c ?? (any ? 'bans' : 'recent')) }, [pending, any])
  const view = chosen ?? 'bans'
  const [ended, setEnded] = React.useState(false)
  const [adding, setAdding] = React.useState<BlockPrefill | null>(null)

  const [openId, setOpenId] = React.useState<string | null>(null)
  const [releasing, setReleasing] = React.useState<WAFDetection | null>(null)
  const release = useMutation({
    mutationFn: (d: WAFDetection) => wafAPI.releaseBan(org, project, d.id),
    onSuccess: (d) => { toast(d.pending_nodes?.length ? t.releasePending(nodeList(d.pending_nodes)) : t.releaseDone) },
    onError: (e) => toastError(T, e),
    onSettled: () => { setReleasing(null); void qc.invalidateQueries({ queryKey: ['waf-detections', org, project] }) },
  })
  const envName = (id: string) => envs.data?.items.find((e) => e.id === id)?.name ?? (envs.data ? t.unknown : id)
  const serviceName = (id: string) => services.data?.items.find((s) => s.id === id)?.name ?? (services.data ? t.unknown : id)
  const timeLeftText = useTimeLeft(now)
  const canRelease = (d: WAFDetection) => writable && banActive(d, now) && (d.scope !== 'organization' || owner)
  const opened = openId ? [...bans, ...history.items].find((d) => d.id === openId) : undefined

  const scopeName = (b: WAFIPBlock) => b.scope === 'environment' ? envName(b.environment_id ?? '') : b.scope === 'organization' ? t.scopes.organization : t.scopes.project
  const manual = useManualBlocks({ owner: { org, project }, writable, isOwner: owner, scopeName, now })
  const autoRow = (d: WAFDetection): BlockRow => ({
    id: d.id, address: d.client,
    meta: `${t.blocks.automatic} · ${d.foreign ? t.wide.organization : d.scope === 'environment' ? envName(d.environment_id) : t.scopes[d.scope]}`,
    reason: d.foreign ? t.foreign : signalSummary(d.signals, t.signals, t.signalJoin),
    left: timeLeftText(d.expires_at), refused: d.blocked,
    onOpen: () => setOpenId(d.id),
    onLift: canRelease(d) ? () => setReleasing(d) : undefined,
    locked: writable && !canRelease(d) ? t.ownerOnly : undefined,
  })
  // Newest first, whoever added it.
  const blocked = [
    ...manualNow.map((b) => ({ at: b.created_at, row: manual.row(b) })),
    ...bans.map((d) => ({ at: d.started_at, row: autoRow(d) })),
  ].sort((a, b) => b.at.localeCompare(a.at)).map((x) => x.row)
  const { rows, pager } = usePage(blocked, PAGE)

  const client = col.accessor('client', {
    header: t.columns.client,
    // The button makes the row's detail reachable by keyboard; the whole row opens it by pointer.
    cell: (c) => <Button type="button" variant="link" className="h-auto whitespace-normal break-all text-left font-mono text-sm no-underline hover:underline">{c.getValue()}</Button>,
  })
  const recentColumns = [client,
    col.accessor('level', { header: t.columns.level, cell: (c) => <LevelBadge d={c.row.original} /> }),
    col.accessor('signals', {
      header: t.columns.reason,
      cell: (c) => {
        const d = c.row.original, { top, rest } = topSignals(d.signals)
        return <span className="whitespace-nowrap text-sm text-body">{d.foreign ? t.foreign : <>{signalSummary(top, t.signals, t.signalJoin)}{rest > 0 && <span className="text-description"> {t.more(rest)}</span>}</>}</span>
      },
    }),
    col.accessor('environment_id', {
      header: t.columns.where,
      cell: (c) => <span className="block max-w-[220px] truncate font-desc text-sm text-description">{c.row.original.foreign ? t.wide.organization : `${envName(c.getValue())} · ${c.row.original.host}`}</span>,
    }),
    col.accessor('updated_at', { header: t.columns.at, cell: (c) => <Tooltip content={fmtDateTime(lang, c.getValue())}><time dateTime={c.getValue()} className="whitespace-nowrap font-desc text-sm text-description">{relTime(lang, c.getValue(), now)}</time></Tooltip> }),
  ]
  const meta = { signals: { hideOnMobile: true }, environment_id: { className: 'max-lg:hidden' } }

  const block = (d: WAFDetection) => {
    setOpenId(null)
    const known = visibleEnvs(envs.data?.items ?? []).some((e) => e.id === d.environment_id)
    setAdding({
      address: d.client, scope: known ? 'environment' : 'project', environmentId: known ? d.environment_id : '',
      reason: d.foreign ? '' : blockReason(signalSummary(d.signals, t.signals, t.signalJoin)),
    })
  }

  return <section className="flex flex-col gap-2" aria-label={t.list}>
    <div className="flex flex-wrap items-center gap-2">
      <Segmented size="sm" aria-label={t.list} value={view} onChange={setChosen} options={[
        { value: 'bans', label: <>{t.bans} <TabCount>{pending ? '—' : `${total}${active.hasNextPage || blocks.data?.next_before ? '+' : ''}`}</TabCount></> },
        { value: 'recent', label: t.recent },
      ]} />
      {view === 'recent' && <div className="flex gap-2 max-sm:order-last max-sm:w-full sm:ml-auto">
        <NativeSelect aria-label={t.level} inputSize="sm" className="min-w-0 sm:w-32" value={level} onChange={(e) => setLevel(e.target.value as WAFDetectionLevel | '')}>
          <option value="">{t.allLevels}</option>{LEVELS.map((l) => <option key={l} value={l}>{t.levels[l]}</option>)}
        </NativeSelect>
        <NativeSelect aria-label={t.environment} inputSize="sm" className="min-w-0 sm:w-40" value={env} onChange={(e) => setEnv(e.target.value)}>
          <option value="">{t.allEnvironments}</option>{visibleEnvs(envs.data?.items ?? []).map((e) => <option key={e.id} value={e.id}>{e.name}</option>)}
        </NativeSelect>
      </div>}
      {writable && <Button type="button" size="sm" variant="primary" className={view === 'recent' ? 'max-sm:ml-auto' : 'ml-auto'} onClick={() => setAdding({})}><Plus />{t.blocks.add}</Button>}
    </div>
    {view === 'bans'
      ? <>
        {ended ? <EndedBlocks owner={{ org, project }} row={manual.row} now={now} size={PAGE} />
          : pending ? <Skeleton className="h-40 w-full rounded" />
            : active.isError && !active.data ? <ErrorState error={active.error} onRetry={() => active.refetch()} />
              : <>
                {blocks.isError && !blocks.data && <ErrorState error={blocks.error} onRetry={() => blocks.refetch()} />}
                {total === 0 ? <EmptyList>{t.bansEmpty}</EmptyList> : <div data-testid="waf-bans"><BlockTable rows={rows} actions={writable} />{pager}</div>}
                {blocks.data?.next_before && <p className="font-desc text-xs text-description">{t.blocks.truncated(manualLoaded.length)}</p>}
              </>}
        <EndedToggle ended={ended} onChange={setEnded} />
      </>
      : <>
        <ScanGroups groups={active.data?.pages[0]?.groups} />
        {recent.isPending ? <Skeleton className="h-40 w-full rounded" />
        : recent.isError && !recent.data ? <ErrorState error={recent.error} onRetry={() => recent.refetch()} />
          : history.items.length === 0 && !history.hasPrevious ? <EmptyList>{env || level ? t.recentFiltered : t.recentEmpty}</EmptyList>
            : <div data-testid="waf-detections"><DataTable columns={recentColumns} data={history.items} getRowId={(d) => d.id} onRowClick={(d) => setOpenId(d.id)} meta={meta} />
              {(history.hasNext || history.hasPrevious) && <Pagination {...history} loading={recent.isFetchingNextPage} onPrevious={history.previous} onNext={history.next} />}</div>}
      </>}

    <Dialog open={!!opened} onOpenChange={(v) => { if (!v) setOpenId(null) }}>
      {opened && <DialogContent title={<span className="break-all font-mono">{opened.client}</span>}
        footer={writable && <>
          {canRelease(opened) && <Button type="button" onClick={() => { setOpenId(null); setReleasing(opened) }}>{t.release}</Button>}
          <Button type="button" onClick={() => block(opened)}><Ban />{t.blocks.thisIP}</Button>
        </>}>
        <Detail d={opened} state={banState(opened, now)} left={timeLeftText(opened.expires_at)} env={envName(opened.environment_id)} service={serviceName(opened.service_id)} nodes={nodeList(opened.nodes)} />
      </DialogContent>}
    </Dialog>
    <ConfirmDialog open={!!releasing} onOpenChange={(v) => { if (!v) setReleasing(null) }} title={t.releaseTitle}
      body={releasing ? `${t.releaseBody(releasing.client)}${releasing.scope === 'organization' ? ` ${t.releaseOrg}` : ''}` : null}
      confirmLabel={t.release} loading={release.isPending} onConfirm={() => releasing && release.mutate(releasing)} />
    {manual.dialogs}
    <BlockDialog open={!!adding} onOpenChange={(v) => { if (!v) setAdding(null) }} owner={{ org, project }} prefill={adding ?? undefined}
      project={{ environments: visibleEnvs(envs.data?.items ?? []) }} isOwner={owner} />
  </section>
}

/** One line, not a list: who is in a group is not told, and being in one blocks nobody. */
function ScanGroups({ groups }: { groups?: WAFScanGroup[] }) {
  const t = useT().extensions.waf.detection.groups
  if (!groups?.length) return null
  const count = (n: number) => n >= WAF_MAX_GROUP_CLIENTS ? `${n}+` : String(n)
  return <p className="font-desc text-xs text-description" data-testid="waf-groups">
    {t.lead}<span className="text-body">{groups.map((g) => t.classes[g.class]?.(count(g.clients))).filter(Boolean).join(' · ')}</span>
    <span className="ml-2">{t.note}</span>
  </p>
}

function LevelBadge({ d }: { d: WAFDetection }) {
  const t = useT().extensions.waf.detection
  return <span className="flex items-center gap-1.5 whitespace-nowrap">
    <Badge tone={d.shadow || d.level === 'observe' ? 'outline' : d.level === 'ban' ? 'danger' : 'warn'}>{t.levels[d.level]}</Badge>
    {d.shadow && <Chip>{t.shadow}</Chip>}
  </span>
}

/** Everything one row leaves out: each signal with its points, and when, where and how far the ban reaches. */
function Detail({ d, state, left, env, service, nodes }: { d: WAFDetection; state: ReturnType<typeof banState>; left: string; env: string; service: string; nodes: string }) {
  const t = useT().extensions.waf.detection, lang = useLang()
  const ban = d.level === 'ban'
  const signalColumns = [
    signalCol.accessor('kind', { header: t.columns.reason, cell: (c) => <span className="text-sm text-body">{t.signals[c.getValue()] ?? c.getValue()}{c.row.original.types?.length ? <span className="block font-desc text-xs text-description">{c.row.original.types.map((x) => t.events.type[x] ?? x).join(t.signalJoin)}</span> : null}</span> }),
    signalCol.accessor('count', { header: t.detail.requests, cell: (c) => <span className="text-sm tabular-nums text-body">{c.getValue().toLocaleString()}</span> }),
    signalCol.accessor('points', { header: t.detail.points, cell: (c) => <span className="text-sm tabular-nums text-title">{c.getValue()}</span> }),
  ]
  const facts: [string, React.ReactNode][] = [
    [t.blocks.source, t.blocks.automatic],
    ...(d.foreign ? [] : [[t.detail.score, d.score], [t.detail.requests, t.inMinutes(d.requests, d.window_minutes)]] as [string, React.ReactNode][]),
    ...(ban && !d.shadow ? [[t.detail.blocked, d.blocked.toLocaleString()], [t.detail.scope, t.scopes[d.scope]]] as [string, React.ReactNode][] : []),
    [t.detail.started, fmtDateTime(lang, d.started_at)],
    ...(ban && !d.shadow && d.expires_at ? [[t.detail.expires, state === 'released' ? t.released(relTime(lang, d.released_at)) : state === 'expired' ? t.expired : left]] as [string, React.ReactNode][] : []),
    ...(d.foreign ? [] : [[t.environment, env], [t.detail.service, service], [t.detail.host, d.host], [t.detail.nodes, nodes]] as [string, React.ReactNode][]),
  ]
  return <div className="flex flex-col gap-4">
    <LevelBadge d={d} />
    {d.foreign ? <p className="text-sm text-body">{t.foreign}</p> : <DataTable columns={signalColumns} data={topSignals(d.signals, d.signals.length).top} getRowId={(x) => x.kind} className="[&_td]:h-9 [&_td]:py-1"
      meta={{ count: { className: 'text-right' }, points: { className: 'text-right' } }} />}
    <div className="border-t border-border-light pt-3"><Facts facts={facts} /></div>
  </div>
}

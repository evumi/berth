import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Check, Pencil, Plus, Star, Trash2, X } from 'lucide-react'
import { useT } from '@/i18n'
import { wafAPI, type WAFCondition, type WAFConditionField, type WAFConditionOp, type WAFPreset, type WAFProjectView, type WAFRule, type WAFRuleInput } from '@/lib/waf'
import { WAF_LIMITS, WAF_METHODS, WAF_FIELDS, FIELD_OPS, applyBody, blankCondition, blankRule, cleanInput, conditionError, defaultParams, groupPresets, paramErrors, parseValues, presetApplied, recommendedToAdd, ruleErrors, ruleToInput, ruleUpdate, ruleValid, summarizeCondition, unavailable, type SummaryLabels } from '@/lib/waf-rules'
import { ErrorState, Segmented } from './common'
import { ConfirmDialog } from './confirm'
import { toastError } from './toast-error'
import { SwitchRow } from './project-settings'
import { Badge, Chip } from './ui/badge'
import { Button } from './ui/button'
import { Dialog, DialogContent } from './ui/dialog'
import { Checkbox, Field, Input, NativeSelect, Textarea } from './ui/input'
import { Skeleton, Callout, toast } from './ui/feedback'
import { Switch } from './ui/menu'

type Sub = 'mine' | 'presets'
const viewKey = (org: string, project: string) => ['project-waf', org, project]
const OP_NOT = '!'

function useLabels(): SummaryLabels {
  const e = useT().extensions.waf.rules.editor
  return React.useMemo(() => ({ field: e.fields, op: e.ops, opNot: e.opsNot, more: (n: number) => `+${n}` }), [e])
}

/** The Rules tab of the project firewall: the project's own rules, and the preset catalogue to copy from. */
export function WAFRules({ org, project, view, writable, focusCode, onFocused, onApiCompat }: {
  org: string; project: string; view: WAFProjectView; writable: boolean
  focusCode?: number; onFocused: () => void; onApiCompat: (on: boolean) => void
}) {
  const T = useT(), t = T.extensions.waf.rules, qc = useQueryClient()
  const rules = view.settings.rules ?? []
  const [sub, setSub] = React.useState<Sub>('mine')
  const [editing, setEditing] = React.useState<WAFRule | 'new' | null>(null)
  const [removing, setRemoving] = React.useState<WAFRule | null>(null)
  const [pick, setPick] = React.useState<{ id: string; again: number } | null>(null)
  const [flash, setFlash] = React.useState<number>()
  const presets = useQuery({ queryKey: ['waf-presets', org, project], queryFn: () => wafAPI.presets(org, project), staleTime: 5 * 60_000 })
  const refresh = () => qc.invalidateQueries({ queryKey: viewKey(org, project) })

  React.useEffect(() => {
    if (!focusCode) return
    setSub('mine'); setFlash(focusCode); onFocused()
    const frame = requestAnimationFrame(() => document.getElementById(`waf-rule-${focusCode}`)?.scrollIntoView({ block: 'center', behavior: 'smooth' }))
    const timer = setTimeout(() => setFlash(undefined), 2400)
    return () => { cancelAnimationFrame(frame); clearTimeout(timer) }
  }, [focusCode, onFocused])

  const toggle = useMutation({
    mutationFn: ({ rule, enabled }: { rule: WAFRule; enabled: boolean }) => wafAPI.patchRule(org, project, rule.id, { enabled }),
    onSuccess: () => { void refresh() }, onError: e => toastError(T, e),
  })
  const remove = useMutation({
    mutationFn: (rule: WAFRule) => wafAPI.deleteRule(org, project, rule.id),
    onSuccess: () => { setRemoving(null); toast(t.removed); void refresh() }, onError: e => toastError(T, e),
  })
  const titleOf = (id: string) => t.presets.items[id]?.title ?? id

  return <div className="flex flex-col gap-4">
    <div className="-mx-1 overflow-x-auto px-1 scrollbar-none">
      <Segmented size="sm" aria-label={t.views.label} value={sub} onChange={setSub} options={[
        { value: 'mine', label: <>{t.views.mine} <span className="font-normal text-description tabular-nums">{rules.length}</span></> },
        { value: 'presets', label: t.views.presets },
      ]} />
    </div>

    {sub === 'mine' && <section className="flex flex-col gap-3">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <p className="min-w-0 max-w-[70ch] flex-1 font-desc text-sm text-description">{t.intro} {t.noteIP}</p>
        {writable && <Button type="button" size="sm" className="shrink-0" disabled={rules.length >= WAF_LIMITS.rules} onClick={() => setEditing('new')}><Plus />{t.add}</Button>}
      </div>
      {rules.length === 0
        ? <div className="flex flex-col items-start gap-2 rounded-lg border border-border-light px-4 py-6">
          <p className="text-sm font-medium text-title">{t.empty}</p>
          <p className="font-desc text-sm text-description">{t.emptyHint}</p>
          <Button type="button" size="sm" onClick={() => setSub('presets')}>{t.browse}</Button>
        </div>
        : <ul className="divide-y divide-border-light rounded-lg border border-border-light">{rules.map(r => <RuleRow key={r.id} rule={r} writable={writable} flash={flash === r.code}
          updateTo={ruleUpdate(r, view.rule_updates)} titleOf={titleOf}
          pending={toggle.isPending && toggle.variables?.rule.id === r.id}
          onToggle={enabled => toggle.mutate({ rule: r, enabled })} onEdit={() => setEditing(r)} onRemove={() => setRemoving(r)}
          onReview={() => { if (r.preset) { setPick({ id: r.preset.id, again: Date.now() }); setSub('presets') } }} />)}</ul>}
      <p className="font-desc text-xs text-description tabular-nums">{t.rulesCount(rules.length, WAF_LIMITS.rules)}</p>
    </section>}

    {sub === 'presets' && (presets.isPending
      ? <div className="flex flex-col gap-3" aria-hidden><Skeleton className="w-2/3" /><Skeleton className="h-40" /></div>
      : presets.isError ? <ErrorState error={presets.error} onRetry={() => presets.refetch()} />
        : <PresetsView org={org} project={project} view={view} items={presets.data.items} writable={writable} pick={pick} onApiCompat={onApiCompat} onMine={() => setSub('mine')} />)}

    {editing && <RuleDialog key={editing === 'new' ? 'new' : editing.id} org={org} project={project} rule={editing === 'new' ? null : editing} onClose={() => setEditing(null)} />}
    <ConfirmDialog open={!!removing} onOpenChange={v => { if (!v) setRemoving(null) }} danger title={removing ? t.removeTitle(removing.code) : ''} body={removing ? <><span className="font-medium text-title">{removing.name}</span>. {t.removeBody}</> : null}
      confirmLabel={t.remove} loading={remove.isPending} onConfirm={() => removing && remove.mutate(removing)} />
  </div>
}

export function RuleRow({ rule, writable, flash, updateTo, titleOf, pending, onToggle, onEdit, onRemove, onReview }: {
  rule: WAFRule; writable: boolean; flash: boolean; updateTo?: number; titleOf: (id: string) => string; pending: boolean
  onToggle: (on: boolean) => void; onEdit: () => void; onRemove: () => void; onReview: () => void
}) {
  const T = useT(), t = T.extensions.waf.rules, L = useLabels()
  return <li id={`waf-rule-${rule.code}`} className={`flex flex-col gap-2 px-3.5 py-3 transition-colors duration-300 ${flash ? 'bg-fill-weak' : ''}`}>
    <div className="flex items-start justify-between gap-3">
      <div className={`flex min-w-0 flex-1 flex-col gap-1 ${rule.enabled ? '' : 'opacity-70'}`}>
        <p className="flex flex-wrap items-center gap-x-2 gap-y-1">
          <span className="font-mono text-xs tabular-nums text-description">{rule.code}</span>
          <span className="min-w-0 break-words text-sm font-medium text-title">{rule.name}</span>
          <Badge tone={rule.action === 'block' ? 'danger' : 'outline'}>{t.action[rule.action]}</Badge>
          {rule.scope !== 'all' && <Chip>{t.scope[rule.scope]}</Chip>}
        </p>
        <ul className="font-desc text-sm text-description">{rule.conditions.map((c, i) => <li key={i} className="break-words">{summarizeCondition(c, L)}</li>)}</ul>
        {rule.rate && <p className="font-desc text-sm text-description">{t.rate(rule.rate.requests, rule.rate.window_seconds)}</p>}
      </div>
      <div className="flex shrink-0 items-center gap-1">
        <Switch checked={rule.enabled} disabled={!writable || pending} onCheckedChange={onToggle} aria-label={t.enableRule(rule.name)} className="mr-1" />
        {writable && <>
          <Button type="button" variant="ghost" size="icon-sm" aria-label={t.editRule(rule.name)} onClick={onEdit}><Pencil /></Button>
          <Button type="button" variant="ghost" size="icon-sm" aria-label={t.removeRule(rule.name)} className="hover:text-danger-fg" onClick={onRemove}><Trash2 /></Button>
        </>}
      </div>
    </div>
    {rule.preset && <p className="flex flex-wrap items-center gap-x-2 gap-y-1">
      <Chip dashed>{t.fromPreset(titleOf(rule.preset.id))}</Chip>
      {updateTo !== undefined && <>
        <Badge tone="warn">{t.updateAvailable}</Badge>
        {writable && <Button type="button" variant="link" size="xs" className="text-xs" onClick={onReview} title={t.updateHint(titleOf(rule.preset.id))}>{t.review}</Button>}
      </>}
    </p>}
  </li>
}

// ---------- Presets ----------

function PresetsView({ org, project, view, items, writable, pick, onApiCompat, onMine }: {
  org: string; project: string; view: WAFProjectView; items: WAFPreset[]; writable: boolean
  pick: { id: string; again: number } | null; onApiCompat: (on: boolean) => void; onMine: () => void
}) {
  const T = useT(), t = T.extensions.waf.rules, p = t.presets, qc = useQueryClient()
  const rules = view.settings.rules ?? [], apiCompat = view.settings.api_compat
  const groups = React.useMemo(() => groupPresets(items), [items])
  const [id, setId] = React.useState(pick?.id ?? items[0]?.id ?? '')
  React.useEffect(() => { if (pick) setId(pick.id) }, [pick])
  const shown = items.find(x => x.id === id) ?? items[0]
  const todo = recommendedToAdd(items, rules, apiCompat, view.geo_available)
  const [bulk, setBulk] = React.useState(false)
  const refresh = () => qc.invalidateQueries({ queryKey: viewKey(org, project) })
  const addAll = useMutation({
    mutationFn: async () => {
      let added = 0
      for (const x of todo) {
        if (x.kind === 'setting') await wafAPI.putProject(org, project, { api_compat: true })
        else added += (await wafAPI.applyPreset(org, project, x.id, {})).rules.length
        if (x.kind === 'setting') onApiCompat(true)
      }
      return added
    },
    onSuccess: n => { setBulk(false); toast(p.recommendedDone + (n ? ` · ${t.added(n)}` : '')); void refresh() },
    onError: e => { setBulk(false); toastError(T, e); void refresh() },
  })
  const mark = (x: WAFPreset) => presetApplied(x, rules, apiCompat)
    ? <Check aria-label={p.applied} className="size-3.5 shrink-0 text-description" />
    : x.recommended ? <Star aria-label={p.recommendedMark} className="size-3 shrink-0 fill-current text-description" /> : null
  if (!shown) return null

  return <div className="flex flex-col gap-4">
    <div className="flex flex-wrap items-start justify-between gap-3">
      <p className="min-w-0 max-w-[70ch] flex-1 font-desc text-sm text-description">{p.intro}</p>
      {writable && <Button type="button" size="sm" className="shrink-0" disabled={todo.length === 0} onClick={() => setBulk(true)}><Star className="fill-current" />{todo.length ? p.addRecommended(todo.length) : p.recommendedDone}</Button>}
    </div>
    <div className="grid gap-4 md:grid-cols-[minmax(0,15rem)_minmax(0,1fr)]">
      <div className="md:hidden">
        <NativeSelect aria-label={p.list} value={shown.id} onChange={e => setId(e.target.value)}>
          {groups.map(g => <optgroup key={g.category} label={p.categories[g.category]}>{g.items.map(x => <option key={x.id} value={x.id}>{p.items[x.id]?.title ?? x.id}{x.recommended ? ' ★' : ''}{mark(x) && presetApplied(x, rules, apiCompat) ? ` · ${p.applied}` : ''}</option>)}</optgroup>)}
        </NativeSelect>
      </div>
      <div role="listbox" aria-label={p.list} className="flex flex-col gap-3 max-md:hidden">
        {groups.map(g => <div key={g.category} role="group" aria-label={p.categories[g.category]} className="flex flex-col gap-0.5">
          <p className="px-2.5 pb-0.5 font-desc text-xs text-description">{p.categories[g.category]}</p>
          {g.items.map(x => <button key={x.id} type="button" role="option" aria-selected={x.id === shown.id} onClick={() => setId(x.id)}
            className={`flex w-full items-center justify-between gap-2 rounded-md px-2.5 py-2 text-left text-sm transition-colors hover:bg-fill-weak ${x.id === shown.id ? 'bg-fill-weak font-medium text-title' : 'text-subtitle'} ${unavailable(x, view.geo_available) ? 'opacity-60' : ''}`}>
            <span className="min-w-0 break-words">{p.items[x.id]?.title ?? x.id}</span>{mark(x)}
          </button>)}
        </div>)}
      </div>
      <PresetDetail key={`${shown.id}:${pick?.id === shown.id ? pick.again : 0}`} org={org} project={project} view={view} preset={shown} writable={writable} reapply={pick?.id === shown.id} onApiCompat={onApiCompat} onMine={onMine} />
    </div>
    <ConfirmDialog open={bulk} onOpenChange={setBulk} title={p.bulkTitle} body={p.bulkBody(todo.length)} confirmLabel={p.bulkConfirm} loading={addAll.isPending} onConfirm={() => addAll.mutate()}>
      <ul className="flex flex-col gap-1 text-sm text-body">{todo.map(x => <li key={x.id} className="flex items-baseline gap-2"><span className="size-1 shrink-0 translate-y-[-2px] rounded-full bg-description" />{p.items[x.id]?.title ?? x.id}</li>)}</ul>
      <p className="mt-3 font-desc text-sm text-description">{p.bulkNote}</p>
    </ConfirmDialog>
  </div>
}

const paramText = (vs: string[]) => vs.join('\n')

function PresetDetail({ org, project, view, preset, writable, reapply, onApiCompat, onMine }: {
  org: string; project: string; view: WAFProjectView; preset: WAFPreset; writable: boolean; reapply: boolean
  onApiCompat: (on: boolean) => void; onMine: () => void
}) {
  const T = useT(), t = T.extensions.waf.rules, p = t.presets, qc = useQueryClient(), L = useLabels()
  const rules = view.settings.rules ?? []
  const text = p.items[preset.id] ?? { title: preset.id, body: '' }
  const [raw, setRaw] = React.useState<Record<string, string>>(() => Object.fromEntries(Object.entries(defaultParams(preset)).map(([k, v]) => [k, paramText(v)])))
  const [action, setAction] = React.useState<'log' | 'block'>(preset.action ?? 'block')
  const [shownErrors, setShownErrors] = React.useState(false)
  const values = React.useMemo(() => Object.fromEntries(Object.entries(raw).map(([k, v]) => [k, parseValues(v)])), [raw])
  const errors = paramErrors(preset, values)
  const blocked = unavailable(preset, view.geo_available)
  const applied = presetApplied(preset, rules, view.settings.api_compat)
  const refresh = () => qc.invalidateQueries({ queryKey: viewKey(org, project) })
  const add = useMutation({
    mutationFn: () => wafAPI.applyPreset(org, project, preset.id, applyBody(preset, values, action)),
    onSuccess: r => { toast(t.added(r.rules.length)); void refresh(); onMine() }, onError: e => toastError(T, e),
  })
  const setting = useMutation({
    mutationFn: (on: boolean) => wafAPI.putProject(org, project, { api_compat: on }),
    onSuccess: (v, on) => { onApiCompat(v.settings.api_compat); toast(on ? t.apiCompatOn : T.extensions.waf.project.saved); void refresh() }, onError: e => toastError(T, e),
  })
  const defaulted = preset.params.some(d => (d.default?.length ?? 0) > 0)

  return <div className="flex min-w-0 flex-col gap-4">
    <div className="flex flex-col gap-2">
      <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
        <h4 className="text-lg font-medium text-title">{text.title}</h4>
        {preset.recommended && <Chip><Star className="fill-current" />{p.recommended}</Chip>}
        {applied && <Badge tone="ok"><Check />{preset.kind === 'setting' ? p.turnedOn : p.applied}</Badge>}
      </div>
      <p className="max-w-[60ch] font-desc text-sm text-description">{text.body}</p>
      <p className="font-desc text-xs text-description">{p.riskLabel}: <span className={preset.risk === 'high' ? 'text-warning-fg' : 'text-body'}>{p.riskShort[preset.risk]}</span></p>
    </div>
    {blocked && <Callout tone="warn">{blocked === 'other' && preset.unavailable_reason ? preset.unavailable_reason : p.unavailable[blocked]}</Callout>}
    {reapply && <Callout>{p.reapply}</Callout>}

    {preset.kind === 'setting'
      ? <div className="flex flex-col gap-3">
        <p className="max-w-[60ch] font-desc text-sm text-description">{p.settingNote}</p>
        {writable && <Button type="button" size="sm" className="self-start" disabled={!!blocked} variant={applied ? 'secondary' : 'primary'} loading={setting.isPending} onClick={() => setting.mutate(!applied)}>{applied ? p.turnOff : p.turnOn}</Button>}
      </div>
      : <>
        {preset.params.length > 0 && <div className="flex flex-col gap-3">
          {preset.params.map(d => {
            const pt = p.params[d.name] ?? { label: d.name, hint: '' }, err = shownErrors ? errors[d.name] : undefined, id = `waf-param-${preset.id}-${d.name}`
            return <Field key={d.name} label={pt.label} htmlFor={id} optional={d.required ? undefined : T.extensions.waf.project.optional.trim()} hint={pt.hint + (d.default?.length ? ` ${p.paramDefaultNote}` : '')} error={err ? p.errors[err] : undefined}>
              <Textarea id={id} rows={Math.min(8, Math.max(3, (values[d.name]?.length ?? 0) + 1))} spellCheck={false} className="font-mono text-sm" aria-invalid={!!err || undefined} disabled={!writable || !!blocked}
                value={raw[d.name] ?? ''} onChange={e => setRaw(r => ({ ...r, [d.name]: e.target.value }))} />
            </Field>
          })}
        </div>}
        <div className="flex flex-col gap-2">
          <p className="text-sm font-medium text-subtitle">{p.rulesAdded}</p>
          {preset.rules.length === 0 ? <p className="font-desc text-sm text-description">{p.rulesNone}</p>
            : <ul className="flex flex-col gap-2 rounded-lg border border-border-light px-3.5 py-3">{preset.rules.map((r, i) => <li key={i} className="flex flex-col gap-0.5">
              <span className="text-sm font-medium text-title">{r.name}</span>
              {r.conditions.map((c, j) => <span key={j} className="break-words font-desc text-sm text-description">{summarizeCondition(c, L, 4)}</span>)}
              {r.rate && <span className="font-desc text-sm text-description">{t.rate(r.rate.requests, r.rate.window_seconds)}</span>}
            </li>)}</ul>}
          {defaulted && preset.rules.length > 0 && <p className="font-desc text-xs text-description">{p.previewDefaults}</p>}
        </div>
        {writable && <div className="flex flex-col gap-3">
          <div className="flex flex-wrap items-center gap-x-3 gap-y-2">
            <span className="text-sm font-medium text-subtitle">{p.startsAs}</span>
            <Segmented size="sm" aria-label={p.startsAs} value={action} onChange={setAction} options={[{ value: 'log', label: t.action.log }, { value: 'block', label: t.action.block }]} />
          </div>
          {action === 'block' && <p className="font-desc text-sm text-description">{p.blockNote}</p>}
          <Button type="button" variant="primary" className="self-start" disabled={!!blocked || rules.length >= WAF_LIMITS.rules} loading={add.isPending}
            onClick={() => { if (Object.keys(errors).length) { setShownErrors(true); document.getElementById(`waf-param-${preset.id}-${Object.keys(errors)[0]}`)?.focus(); return } add.mutate() }}>{p.add}</Button>
        </div>}
      </>}
  </div>
}

// ---------- Rule editor ----------

type Row = { field: WAFConditionField; op: WAFConditionOp; not: boolean; text: string; methods: string[] }
const toRow = (c: WAFCondition): Row => ({ field: c.field, op: c.op, not: !!c.not, text: (c.values ?? []).join('\n'), methods: c.field === 'method' ? (c.values ?? []) : [] })
const fromRow = (r: Row): WAFCondition => ({ field: r.field, op: r.op, not: r.not, values: r.op === 'empty' ? [] : r.field === 'method' ? r.methods : parseValues(r.text) })

function RuleDialog({ org, project, rule, onClose }: { org: string; project: string; rule: WAFRule | null; onClose: () => void }) {
  const T = useT(), t = T.extensions.waf.rules, e = t.editor, qc = useQueryClient()
  const [form, setForm] = React.useState<WAFRuleInput>(() => rule ? ruleToInput(rule) : blankRule())
  const [rows, setRows] = React.useState<Row[]>(() => (rule ? rule.conditions : [blankCondition()]).map(toRow))
  const [rate, setRate] = React.useState<{ requests: string; window: string } | null>(() => rule?.rate ? { requests: String(rule.rate.requests), window: String(rule.rate.window_seconds) } : null)
  const [show, setShow] = React.useState(false)
  const input: WAFRuleInput = { ...form, conditions: rows.map(fromRow), rate: rate ? { requests: Number(rate.requests), window_seconds: Number(rate.window) } : null }
  const errors = ruleErrors(input)
  const save = useMutation({
    mutationFn: () => { const body = cleanInput(input); return rule ? wafAPI.patchRule(org, project, rule.id, body) : wafAPI.createRule(org, project, body) },
    onSuccess: () => { toast(rule ? t.saved : t.added(1)); void qc.invalidateQueries({ queryKey: viewKey(org, project) }); onClose() },
    onError: err => toastError(T, err),
  })
  const patchRow = (i: number, p: Partial<Row>) => setRows(rs => rs.map((r, n) => n === i ? { ...r, ...p } : r))
  const submit = () => { if (!ruleValid(errors)) { setShow(true); toast(e.fixErrors, 'info'); return } save.mutate() }
  const idp = React.useId()
  const err = (k?: string) => (show && k ? e.errors[k] : undefined)

  return <Dialog open onOpenChange={v => { if (!v && !save.isPending) onClose() }}>
    <DialogContent className="sm:max-w-[640px]" title={rule ? e.titleEdit(rule.code) : e.titleNew} description={e.description}
      footer={<><Button type="button" disabled={save.isPending} onClick={onClose}>{T.common.cancel}</Button><Button type="button" variant="primary" loading={save.isPending} onClick={submit}>{e.save}</Button></>}>
      <div className="flex flex-col gap-4">
        <Field label={e.name} htmlFor={`${idp}-name`} error={err(errors.name)}>
          <Input id={`${idp}-name`} value={form.name} maxLength={100} placeholder={e.namePlaceholder} aria-invalid={(show && !!errors.name) || undefined} onChange={ev => setForm(f => ({ ...f, name: ev.target.value }))} />
        </Field>
        <div className="grid gap-3 sm:grid-cols-2">
          <Field label={e.action} htmlFor={`${idp}-action`}>
            <NativeSelect id={`${idp}-action`} value={form.action} onChange={ev => setForm(f => ({ ...f, action: ev.target.value as 'log' | 'block' }))}><option value="log">{t.action.log}</option><option value="block">{t.action.block}</option></NativeSelect>
          </Field>
          <Field label={e.scope} htmlFor={`${idp}-scope`}>
            <NativeSelect id={`${idp}-scope`} value={form.scope ?? 'all'} onChange={ev => setForm(f => ({ ...f, scope: ev.target.value as 'all' | 'production' | 'previews' }))}>{(['all', 'production', 'previews'] as const).map(s => <option key={s} value={s}>{t.scope[s]}</option>)}</NativeSelect>
          </Field>
        </div>
        {form.action === 'block' && <p className="-mt-2 font-desc text-sm text-description">{T.extensions.waf.rules.presets.blockNote}</p>}

        <div className="flex flex-col gap-2">
          <div><p className="text-base font-medium text-title">{e.conditions}</p><p className="font-desc text-xs text-description">{e.conditionsHint}</p></div>
          {err(errors.conditions) && <p role="alert" className="font-desc text-xs text-danger-fg">{err(errors.conditions)}</p>}
          <ul className="flex flex-col gap-2">{rows.map((r, i) => {
            const ce = show ? conditionError(fromRow(r)) : null
            const ops = FIELD_OPS[r.field], vid = `${idp}-v${i}`
            return <li key={i} className="flex flex-col gap-2 rounded-lg border border-border-light p-3">
              <div className="flex items-end gap-2">
                <div className="grid min-w-0 flex-1 gap-2 sm:grid-cols-2">
                  <Field label={e.field} htmlFor={`${vid}-f`}>
                    <NativeSelect id={`${vid}-f`} value={r.field} onChange={ev => { const f = ev.target.value as WAFConditionField; patchRow(i, { field: f, op: FIELD_OPS[f][0]!, text: '', methods: [] }) }}>{WAF_FIELDS.map(f => <option key={f} value={f}>{e.fields[f]}</option>)}</NativeSelect>
                  </Field>
                  <Field label={e.operator} htmlFor={`${vid}-o`}>
                    <NativeSelect id={`${vid}-o`} value={(r.not ? OP_NOT : '') + r.op} onChange={ev => { const v = ev.target.value, not = v.startsWith(OP_NOT); patchRow(i, { op: (not ? v.slice(1) : v) as WAFConditionOp, not }) }}>
                      {ops.flatMap(o => [<option key={o} value={o}>{e.ops[o]}</option>, <option key={OP_NOT + o} value={OP_NOT + o}>{e.opsNot[o]}</option>])}
                    </NativeSelect>
                  </Field>
                </div>
                <Button type="button" variant="ghost" size="icon-sm" className="mb-1 shrink-0" disabled={rows.length === 1} aria-label={e.removeCondition(i + 1)} onClick={() => setRows(rs => rs.filter((_, n) => n !== i))}><X /></Button>
              </div>
              {r.op === 'empty' ? <p className="font-desc text-xs text-description">{e.noValues}</p>
                : r.field === 'method'
                  ? <fieldset className="flex flex-col gap-1.5"><legend className="mb-1.5 text-base font-medium text-title">{e.values}</legend>
                    <div className="flex flex-wrap gap-x-4 gap-y-2">{WAF_METHODS.map(m => <label key={m} className="flex items-center gap-2 font-mono text-sm text-body"><Checkbox checked={r.methods.includes(m)} onChange={ev => patchRow(i, { methods: ev.target.checked ? [...r.methods, m] : r.methods.filter(x => x !== m) })} />{m}</label>)}</div>
                    {ce && <p role="alert" className="font-desc text-xs text-danger-fg">{e.errors[ce]}</p>}</fieldset>
                  : <Field label={e.values} htmlFor={vid} hint={e.valuesHint[r.field]} error={ce ? e.errors[ce] : undefined}>
                    <Textarea id={vid} rows={Math.min(6, Math.max(2, parseValues(r.text).length + 1))} spellCheck={false} className="min-h-14 font-mono text-sm" aria-invalid={!!ce || undefined} placeholder={e.valuesPlaceholder[r.field]} value={r.text} onChange={ev => patchRow(i, { text: ev.target.value })} />
                  </Field>}
              {r.field === 'client_ip' && <p className="font-desc text-xs text-description">{t.noteIP}</p>}
            </li>
          })}</ul>
          <Button type="button" size="sm" className="self-start" disabled={rows.length >= WAF_LIMITS.conditions} onClick={() => setRows(rs => [...rs, toRow(blankCondition())])}><Plus />{e.addCondition}</Button>
          {rows.length >= WAF_LIMITS.conditions && <p className="font-desc text-xs text-description">{e.conditionLimit}</p>}
        </div>

        {rate && <div className="flex flex-col gap-2 rounded-lg border border-border-light p-3">
          <p className="text-base font-medium text-title">{e.rate}</p>
          <div className="grid gap-3 sm:grid-cols-2">
            <Field label={e.rateRequests} htmlFor={`${idp}-rr`}><Input id={`${idp}-rr`} type="number" inputMode="numeric" min={1} max={WAF_LIMITS.rateRequests} value={rate.requests} aria-invalid={(show && !!errors.rate) || undefined} onChange={ev => setRate(r => r && { ...r, requests: ev.target.value })} /></Field>
            <Field label={e.rateWindow} htmlFor={`${idp}-rw`}><Input id={`${idp}-rw`} type="number" inputMode="numeric" min={1} max={WAF_LIMITS.rateWindow} value={rate.window} aria-invalid={(show && !!errors.rate) || undefined} onChange={ev => setRate(r => r && { ...r, window: ev.target.value })} /></Field>
          </div>
          {err(errors.rate) && <p role="alert" className="font-desc text-xs text-danger-fg">{err(errors.rate)}</p>}
          <Button type="button" variant="link" size="xs" className="self-start text-xs" onClick={() => setRate(null)}>{e.rateRemove}</Button>
        </div>}
        <SwitchRow id={`${idp}-on`} label={e.enabled} checked={form.enabled ?? true} onChange={enabled => setForm(f => ({ ...f, enabled }))} />
      </div>
    </DialogContent>
  </Dialog>
}

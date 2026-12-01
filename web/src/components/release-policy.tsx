// The release controls page body, shared by the project and the organization pages. It is
// built from the same parts as the other settings pages: underline tabs, fields, switch rows,
// divider-separated rows and one save bar. Everything shares the page title's left edge.
import * as React from 'react'
import { Plus, Trash2 } from 'lucide-react'
import {
  RELEASE_ROLES,
  browserZone,
  freezeProblem,
  freezeSummary,
  fromLocalInput,
  newFreeze,
  normalizePolicy,
  normalizeReleaseRoles,
  policyBody,
  policyProblem,
  samePolicy,
  toLocalInput,
  weekdayName,
  withKind,
} from '@/lib/release'
import { timezoneList, tzWithOffset } from '@/lib/backup-schedule'
import type { FreezeWindow, FrozenState, ReleasePolicy, ReleasePolicyBody, ReleaseRole } from '@/lib/types'
import { fmtDateTime, useLang, useT } from '@/i18n'
import { useReleaseText } from '@/i18n/release'
import { Segmented } from '@/components/common'
import { SwitchRow } from '@/components/project-settings'
import { PendingApprovals, usePendingApprovals } from '@/components/release'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Callout } from '@/components/ui/feedback'
import { DatePicker, splitLocal } from '@/components/ui/date-picker'
import { Checkbox, Field, Input, NativeSelect } from '@/components/ui/input'
import { TabCount, tabCls, tabListCls, useActiveTabScroll } from '@/components/ui/tabs'
import { TimeSelect } from '@/components/ui/time-select'

const DAYS = [1, 2, 3, 4, 5, 6, 0]

/** Shown at the top of a release controls page only while a freeze is open. */
export function FrozenStatus({ frozen }: { frozen: FrozenState | null }) {
  const r = useReleaseText()
  const lang = useLang()
  if (!frozen) return null
  return (
    <Callout tone="warn" title={r.gate.frozenTitle}>
      {r.gate.frozenBody(frozen.name, fmtDateTime(lang, frozen.until))}
    </Callout>
  )
}

function FreezeRow({ w, disabled, showProblem, onChange, onRemove }: { w: FreezeWindow; disabled: boolean; showProblem: boolean; onChange: (w: FreezeWindow) => void; onRemove: () => void }) {
  const t = useT()
  const r = useReleaseText()
  const lang = useLang()
  // A window being filled in is not wrong yet: its problem shows once a save was tried.
  const problem = showProblem ? freezeProblem(w) : undefined
  const id = React.useId()
  const zones = React.useMemo(() => timezoneList(w.timezone ?? '', browserZone()), [w.timezone])
  const dayPick = (field: 'start_day' | 'end_day', label: string) => (
    <Field label={label} htmlFor={`${id}-${field}`}>
      <NativeSelect id={`${id}-${field}`} disabled={disabled} value={String(w[field] ?? 0)} onChange={(e) => onChange({ ...w, [field]: Number(e.target.value) })}>
        {DAYS.map((d) => (
          <option key={d} value={d}>
            {weekdayName(lang, d)}
          </option>
        ))}
      </NativeSelect>
    </Field>
  )
  // One end of a one-off window: a date and a time in the browser's zone, stored as an instant.
  const moment = (field: 'start' | 'end', label: string, extra?: { hint?: string; error?: string }) => {
    const [date, time] = splitLocal(toLocalInput(w[field]))
    const set = (d: string, tm: string) => onChange({ ...w, [field]: d ? fromLocalInput(`${d}T${tm || '00:00'}`) : '' })
    return (
      <Field label={label} htmlFor={`${id}-${field}`} hint={extra?.hint} error={extra?.error}>
        <div className="flex gap-2">
          <DatePicker id={`${id}-${field}`} className="min-w-0 flex-1" lang={lang} labels={t.common.datePicker} disabled={disabled} value={date} onChange={(d) => set(d, time)} aria-invalid={!!extra?.error} />
          <TimeSelect className="w-28 shrink-0" aria-label={`${label} ${r.policy.time}`} disabled={disabled || !date} value={time || '00:00'} onChange={(tm) => set(date, tm)} aria-invalid={!!extra?.error || undefined} />
        </div>
      </Field>
    )
  }
  return (
    <li className="flex flex-col gap-4 py-5 first:pt-0 last:pb-0" data-testid="freeze-row">
      <div className="flex flex-wrap items-end gap-3">
        <Field label={r.policy.freezeName} htmlFor={`${id}-name`} className="min-w-48 flex-1" error={problem === 'name' ? r.policy.problems.name : undefined}>
          <Input id={`${id}-name`} value={w.name} maxLength={80} disabled={disabled} onChange={(e) => onChange({ ...w, name: e.target.value })} aria-invalid={problem === 'name'} />
        </Field>
        <Segmented
          aria-label={r.policy.freezeKind}
          value={w.kind}
          onChange={(k) => !disabled && onChange(withKind(w, k))}
          options={[
            { value: 'weekly', label: r.policy.kinds.weekly },
            { value: 'once', label: r.policy.kinds.once },
          ]}
        />
        {!disabled && (
          <Button type="button" size="icon-lg" variant="danger-ghost" aria-label={r.policy.removeFreeze(w.name)} title={r.policy.removeFreeze(w.name)} onClick={onRemove}>
            <Trash2 />
          </Button>
        )}
      </div>
      {w.kind === 'once' ? (
        <div className="grid gap-4 sm:grid-cols-2">
          {moment('start', r.policy.from)}
          {moment('end', r.policy.until, { hint: r.policy.onceZone(browserZone()), error: problem === 'range' ? r.policy.problems.range : undefined })}
        </div>
      ) : (
        <>
          <div className="grid gap-4 sm:grid-cols-2 lg:grid-cols-4">
            {dayPick('start_day', r.policy.startDay)}
            <Field label={r.policy.startTime} htmlFor={`${id}-st`} error={problem === 'time' ? r.policy.problems.time : undefined}>
              <TimeSelect id={`${id}-st`} disabled={disabled} value={w.start_time ?? '00:00'} onChange={(v) => onChange({ ...w, start_time: v })} aria-invalid={problem === 'time' || undefined} />
            </Field>
            {dayPick('end_day', r.policy.endDay)}
            <Field label={r.policy.endTime} htmlFor={`${id}-et`}>
              <TimeSelect id={`${id}-et`} disabled={disabled} value={w.end_time ?? '00:00'} onChange={(v) => onChange({ ...w, end_time: v })} aria-invalid={problem === 'time' || undefined} />
            </Field>
          </div>
          <Field label={r.policy.timezone} htmlFor={`${id}-tz`} error={problem === 'zone' ? r.policy.problems.zone : undefined} hint={!freezeProblem(w) ? freezeSummary(w, lang) : undefined}>
            <NativeSelect id={`${id}-tz`} className="sm:w-96" disabled={disabled} value={w.timezone ?? ''} onChange={(e) => onChange({ ...w, timezone: e.target.value })}>
              {zones.map((z) => (
                <option key={z} value={z}>
                  {tzWithOffset(z)}
                </option>
              ))}
            </NativeSelect>
          </Field>
        </>
      )}
    </li>
  )
}

export const RELEASE_SECTIONS = ['rules', 'freezes', 'pending'] as const
export type ReleaseSection = (typeof RELEASE_SECTIONS)[number]

/**
 * A release controls page below its header: three tabs over one policy draft. Rules and
 * freeze windows edit the same draft, so the save bar under either saves both; the third tab
 * lists what waits for approval. `value` is the saved policy (null: none yet, the draft starts
 * from `initial`). Only owners edit. Remount it (key) when the saved policy changes.
 */
export function ReleaseControls({
  org,
  project,
  section,
  onSection,
  value,
  initial,
  canEdit,
  saving,
  removing,
  onSave,
  onRemove,
  removeLabel,
  source,
}: {
  org: string
  project?: string
  section: ReleaseSection
  onSection: (s: ReleaseSection) => void
  value: ReleasePolicy | null
  initial: ReleasePolicy
  canEdit: boolean
  saving?: boolean
  removing?: boolean
  onSave: (p: ReleasePolicyBody) => void
  /** Removes the saved policy (not offered when there is none). */
  onRemove?: () => void
  removeLabel?: string
  /** Which rules these are: the project's own, the organization default, or none yet. */
  source: string
}) {
  const t = useT()
  const r = useReleaseText()
  const waiting = usePendingApprovals(org, project).length
  const tabs = useActiveTabScroll(section)
  const base = React.useMemo(() => normalizePolicy(value ?? initial), [value, initial])
  const [draft, setDraft] = React.useState<ReleasePolicy>(base)
  const [tried, setTried] = React.useState(false)
  const dirty = !samePolicy(draft, base) || !value
  const bad = policyProblem(draft)
  const set = (patch: Partial<ReleasePolicy>) => setDraft((d) => ({ ...d, ...patch }))
  const approvals = Math.min(3, Math.max(0, Math.trunc(Number(draft.required_approvals)) || 0))
  const setFreeze = (i: number, w: FreezeWindow) => set({ freezes: draft.freezes.map((x, j) => (j === i ? w : x)) })
  const label: Record<ReleaseSection, React.ReactNode> = {
    rules: r.tabs.rules,
    freezes: (
      <>
        {r.tabs.freezes}
        {draft.freezes.length > 0 && <TabCount>{draft.freezes.length}</TabCount>}
      </>
    ),
    pending: (
      <>
        {r.tabs.pending}
        {waiting > 0 && <TabCount>{waiting}</TabCount>}
      </>
    ),
  }
  return (
    <form
      className="flex min-w-0 flex-col gap-5"
      onSubmit={(e) => {
        e.preventDefault()
        setTried(true)
        if (bad) onSection('freezes')
        else if (dirty) onSave(policyBody(draft))
      }}
    >
      <div ref={tabs as React.RefObject<HTMLDivElement>} role="tablist" aria-label={r.nav} className={tabListCls}>
        {RELEASE_SECTIONS.map((s) => (
          <button type="button" role="tab" key={s} id={`release-tab-${s}`} aria-selected={section === s} className={tabCls(section === s)} onClick={() => onSection(s)}>
            {label[s]}
          </button>
        ))}
      </div>
      <div role="tabpanel" aria-labelledby={`release-tab-${section}`} className="flex min-w-0 flex-col gap-5">
        {section === 'rules' && (
          <>
            <p className="font-desc text-sm text-description">{source}</p>
            {!canEdit && <Callout>{r.policy.ownersOnly}</Callout>}
            <div className="grid gap-5 sm:grid-cols-2">
              <RoleSetField
                label={r.policy.deployers}
                hint={r.policy.deployersHint}
                roles={normalizeReleaseRoles(draft.deployer_roles, draft.deployers, ['owner', 'eng'])}
                disabled={!canEdit}
                onChange={(next) => set({ deployer_roles: next, deployers: next.includes('eng') ? 'eng' : next.includes('qa') ? 'qa' : 'owner' })}
              />
              <Field label={r.policy.required} hint={approvals === 0 ? r.policy.noApprovals : r.policy.approvalsHint} htmlFor="rp-required">
                <NativeSelect id="rp-required" disabled={!canEdit} value={String(approvals)} onChange={(e) => set({ required_approvals: Number(e.target.value) })}>
                  {[0, 1, 2, 3].map((n) => (
                    <option key={n} value={n}>
                      {r.policy.requiredOptions(n)}
                    </option>
                  ))}
                </NativeSelect>
              </Field>
            </div>
            {approvals > 0 && (
              <>
                <div className="grid gap-5 sm:grid-cols-2">
                  <RoleSetField
                    label={r.policy.approvers}
                    hint={r.policy.approversHint}
                    roles={normalizeReleaseRoles(draft.approver_roles, draft.approvers, ['owner'])}
                    disabled={!canEdit}
                    onChange={(next) => set({ approver_roles: next, approvers: next.includes('eng') ? 'eng' : next.includes('qa') ? 'qa' : 'owner' })}
                  />
                  <Field label={r.policy.timeout} hint={r.policy.timeoutHint} htmlFor="rp-timeout">
                    <Input id="rp-timeout" type="number" min={1} max={168} step={1} className="w-28" disabled={!canEdit} value={draft.approval_timeout_hours} onChange={(e) => set({ approval_timeout_hours: e.target.value === '' ? 1 : Number(e.target.value) })} />
                  </Field>
                </div>
                <SwitchRow id="rp-self" label={r.policy.selfApproval} hint={r.policy.selfApprovalHint} checked={draft.forbid_self_approval} disabled={!canEdit} onChange={(v) => set({ forbid_self_approval: v })} />
                <SwitchRow id="rp-rollback" label={r.policy.rollbackApproval} hint={r.policy.rollbackApprovalHint} checked={draft.rollback_needs_approval} disabled={!canEdit} onChange={(v) => set({ rollback_needs_approval: v })} />
              </>
            )}
          </>
        )}
        {section === 'freezes' && (
          <>
            <p className="font-desc text-sm text-description">{r.policy.freezesHint}</p>
            {!canEdit && <Callout>{r.policy.ownersOnly}</Callout>}
            {draft.freezes.length === 0 ? (
              <p className="font-desc text-sm text-description">{r.policy.noFreezes}</p>
            ) : (
              <ul className="divide-y divide-border-light">
                {draft.freezes.map((w, i) => (
                  <FreezeRow key={i} w={w} disabled={!canEdit} showProblem={tried} onChange={(x) => setFreeze(i, x)} onRemove={() => set({ freezes: draft.freezes.filter((_, j) => j !== i) })} />
                ))}
              </ul>
            )}
            {canEdit && (
              <div className="flex flex-wrap gap-2">
                <Button type="button" size="sm" variant="secondary" onClick={() => set({ freezes: [...draft.freezes, newFreeze('weekly')] })}>
                  <Plus />
                  {r.policy.addWeekly}
                </Button>
                <Button type="button" size="sm" variant="ghost" onClick={() => set({ freezes: [...draft.freezes, newFreeze('once')] })}>
                  <Plus />
                  {r.policy.addOnce}
                </Button>
              </div>
            )}
          </>
        )}
        {section === 'pending' && (
          <>
            <p className="font-desc text-sm text-description">{r.pending.hint}</p>
            <PendingApprovals org={org} project={project} />
          </>
        )}
      </div>
      {canEdit && section !== 'pending' && (
        <div className="flex flex-col gap-3 border-t border-border-light pt-4 sm:flex-row sm:items-center sm:justify-between">
          <span className="min-w-0 font-desc text-sm text-description" role={tried && bad ? 'alert' : undefined}>
            {tried && bad ? r.policy.problems.fix : r.policy.saveHint}
          </span>
          <div className="flex shrink-0 flex-wrap justify-end gap-2">
            {value && onRemove && removeLabel && (
              <Button type="button" size="sm" variant="danger-ghost" loading={removing} disabled={saving} onClick={onRemove}>
                {removeLabel}
              </Button>
            )}
            <Button type="button" size="sm" variant="ghost" disabled={!dirty || !value} onClick={() => setDraft(base)}>
              {t.common.cancel}
            </Button>
            <Button type="submit" size="sm" variant="primary" disabled={!dirty} loading={saving}>
              {t.common.save}
            </Button>
          </div>
        </div>
      )}
    </form>
  )
}

function RoleSetField({
  label,
  hint,
  roles,
  disabled,
  onChange,
}: {
  label: string
  hint: string
  roles: ReleaseRole[]
  disabled: boolean
  onChange: (next: ReleaseRole[]) => void
}) {
  const r = useReleaseText()
  const toggle = (role: ReleaseRole, checked: boolean) => {
    if (role === 'owner') return
    const next = checked ? [...roles, role] : roles.filter((x) => x !== role)
    onChange(normalizeReleaseRoles(next, undefined, ['owner']))
  }
  return (
    <Field label={label} hint={hint}>
      <div className="flex flex-col gap-1 rounded-lg bg-fill-weak p-1.5">
        {RELEASE_ROLES.map((role) => {
          const locked = role === 'owner'
          const checked = locked || roles.includes(role)
          return (
            <label key={role} className="flex min-h-8 cursor-pointer items-center justify-between gap-2 rounded-md px-2 py-1 text-sm text-body hover:bg-fill">
              <span className="flex items-center gap-2.5">
                <Checkbox
                  checked={checked}
                  disabled={disabled || locked}
                  onChange={(e) => toggle(role, e.target.checked)}
                />
                <span className="font-medium text-title">{r.policy.who[role]}</span>
              </span>
              {locked && <Badge tone="neutral">{r.policy.alwaysIncluded}</Badge>}
            </label>
          )
        })}
      </div>
    </Field>
  )
}

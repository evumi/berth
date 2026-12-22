import * as React from 'react'
import { createFileRoute, useNavigate } from '@tanstack/react-router'
import { useInfiniteQuery, useMutation, useQuery, useQueryClient, useSuspenseQuery } from '@tanstack/react-query'
import {
  ChevronRight,
  Eye,
  Flag,
  Globe,
  History,
  Pencil,
  Play,
  Plus,
  RefreshCw,
  RotateCcw,
  Search,
  ShieldCheck,
  Trash2,
  X,
} from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type {
  ConfigWarning,
  Environment,
  FeatureFlag,
  FlagCondition,
  FlagOperator,
  FlagRule,
  FlagStatus,
  ProjectFlagsDocument,
  ProjectFlagsEvalResponse,
  ProjectFlagVersion,
} from '@/lib/types'
import { cn, fmtBytes } from '@/lib/utils'
import { errorText, fmtDateTime, relTime, useLang, useT } from '@/i18n'
import { useFeatureFlagsText } from '@/i18n/feature-flags'
import { toastError } from '@/components/toast-error'
import { canWriteEnv, useEffectiveProjectRole } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { CopyButton, ErrorState, Mono, PageHeader } from '@/components/common'
import { CodeBlock } from '@/components/code-block'
import { EnvTabs } from '@/components/env-tabs'
import { CapabilityViews } from '@/components/capability-views'
import { visibleEnvs } from '@/components/preview'
import { ConfirmDialog } from '@/components/confirm'
import { Badge, Chip, StatusPill, type StatusTone } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardHeader, Panel } from '@/components/ui/card'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Callout, EmptyState, toast } from '@/components/ui/feedback'
import { Checkbox, Field, IconInput, Input, NativeSelect, Textarea } from '@/components/ui/input'
import { Switch } from '@/components/ui/menu'
import { ConfigEditorSkeleton, ListSkeleton } from '@/components/loading-skeleton'

export const Route = createFileRoute('/o/$org/projects/$project/flags')({
  validateSearch: (s: Record<string, unknown>): { env?: string } => (typeof s.env === 'string' ? { env: s.env } : {}),
  loader: ({ context: { queryClient: qc }, params: { org, project } }) =>
    Promise.all([qc.ensureQueryData(q.project(org, project)), qc.ensureQueryData(q.environments(org, project))]),
  ...pageDefaults,
  component: ProjectFlagsPage,
})

const OPERATORS: FlagOperator[] = ['eq', 'neq', 'in', 'not_in', 'contains', 'prefix', 'suffix']

const STATUS_TONE: Record<FlagStatus, StatusTone> = {
  off: 'idle',
  running: 'building',
  completed: 'live',
}

function fmtPct(v: number): string {
  if (!Number.isFinite(v)) return '0%'
  const rounded = Math.round(v * 100) / 100
  return Number.isInteger(rounded) ? `${rounded}%` : `${rounded.toFixed(2).replace(/0$/, '')}%`
}

function clampPct(v: number): number {
  if (!Number.isFinite(v)) return 0
  return Math.max(0, Math.min(100, Math.round(v * 100) / 100))
}

function ProjectFlagsPage() {
  const f = useFeatureFlagsText()
  const { org, project: projectId } = Route.useParams()
  const search = Route.useSearch()
  const navigate = useNavigate({ from: Route.fullPath })
  const { data: envs } = useSuspenseQuery(q.environments(org, projectId))
  const shown = visibleEnvs(envs.items)
  const prod = shown.find((e) => e.kind === 'production')
  const env = shown.find((e) => e.id === search.env) ?? prod
  const select = (id: string) => navigate({ search: id === prod?.id ? {} : { env: id }, replace: true })
  const role = useEffectiveProjectRole(org, projectId)
  const canWrite = env ? canWriteEnv(role, env.kind) : false

  return (
    <>
      <PageHeader title={f.title} description={f.description} />
      <EnvTabs envs={shown} current={env?.id} onSelect={select} />
      {env && <ProjectFlagsWorkspace key={env.id} org={org} project={projectId} env={env} canWrite={canWrite} />}
    </>
  )
}

function ProjectFlagsWorkspace({
  org,
  project,
  env,
  canWrite,
}: {
  org: string
  project: string
  env: Environment
  canWrite: boolean
}) {
  const t = useT()
  const f = useFeatureFlagsText()
  const lang = useLang()
  const qc = useQueryClient()
  const docQuery = useQuery(q.projectFlags(org, project, env.id))

  const [view, setView] = React.useState<'flags' | 'simulator' | 'history' | 'docs'>('flags')
  const [search, setSearch] = React.useState('')
  const [conflict, setConflict] = React.useState(false)
  const [serverError, setServerError] = React.useState('')
  const [editing, setEditing] = React.useState<{ mode: 'create' | 'edit'; flag?: FeatureFlag } | null>(null)
  const [deleting, setDeleting] = React.useState<FeatureFlag | null>(null)
  const [rotating, setRotating] = React.useState<FeatureFlag | null>(null)

  const applySaved = (d: ProjectFlagsDocument, msg: string) => {
    qc.setQueryData(qk.projectFlags(org, project, env.id), d)
    void qc.invalidateQueries({ queryKey: qk.projectFlagVersions(org, project, env.id) })
    setConflict(false)
    setServerError('')
    toast(msg)
  }

  const onWriteError = (e: unknown) => {
    if (e instanceof ApiError && e.code === 'conflict') {
      setConflict(true)
      return
    }
    if (e instanceof ApiError && e.code === 'quota_exceeded') {
      setServerError(f.quotaExceeded)
      return
    }
    if (e instanceof ApiError && e.code === 'invalid') {
      setServerError(errorText(t, e) + (e.field ? ` (${e.field})` : ''))
      return
    }
    toastError(t, e)
  }

  const upsertMut = useMutation({
    mutationFn: (flag: FeatureFlag) =>
      api.upsertProjectFlag(org, project, env.id, flag.key, {
        flag,
        base_version: docQuery.data?.version ?? 0,
      }),
    onSuccess: (d) => {
      setEditing(null)
      applySaved(d, f.saved(d.version))
    },
    onError: onWriteError,
  })

  const deleteMut = useMutation({
    mutationFn: (key: string) => api.deleteProjectFlag(org, project, env.id, key, docQuery.data?.version),
    onSuccess: (d, key) => {
      setDeleting(null)
      applySaved(d, f.deleted(key, d.version))
    },
    onError: (e) => {
      setDeleting(null)
      onWriteError(e)
    },
  })

  const rotateMut = useMutation({
    mutationFn: (key: string) => api.rotateProjectFlagSalt(org, project, env.id, key, docQuery.data?.version),
    onSuccess: (d, key) => {
      setRotating(null)
      applySaved(d, f.saltRotated(key, d.version))
    },
    onError: (e) => {
      setRotating(null)
      onWriteError(e)
    },
  })

  const reload = async () => {
    await qc.fetchQuery({ ...q.projectFlags(org, project, env.id), staleTime: 0 })
    void qc.invalidateQueries({ queryKey: qk.projectFlagVersions(org, project, env.id) })
    setConflict(false)
    setServerError('')
  }

  if (docQuery.isError) return <ErrorState error={docQuery.error} onRetry={() => void docQuery.refetch()} />
  if (!docQuery.data) return <ConfigEditorSkeleton />

  const doc = docQuery.data
  const flags = doc.flags ?? []
  const query = search.trim().toLowerCase()
  const filtered = query
    ? flags.filter(
        (fl) =>
          fl.key.toLowerCase().includes(query) ||
          (fl.name ?? '').toLowerCase().includes(query) ||
          (fl.description ?? '').toLowerCase().includes(query),
      )
    : flags

  const statusLabel = (st: FlagStatus) =>
    st === 'running' ? f.statusRunning : st === 'completed' ? f.statusCompleted : f.statusOff

  const quickStatusChange = (fl: FeatureFlag, nextStatus: FlagStatus) => {
    const nextPct = nextStatus === 'completed' ? 100 : nextStatus === 'running' && fl.percentage === 0 ? 10 : fl.percentage
    upsertMut.mutate({ ...fl, status: nextStatus, percentage: nextPct })
  }

  return (
    <CapabilityViews
      value={view}
      onChange={setView}
      label={f.title}
      options={[
        { value: 'flags', label: f.tabFlags },
        { value: 'simulator', label: f.tabSimulator },
        { value: 'history', label: f.tabHistory },
        { value: 'docs', label: f.tabDocs },
      ]}
    >
      {conflict && !editing && (
        <Callout
          tone="warn"
          title={f.conflictTitle}
          action={
            <Button size="sm" variant="primary" onClick={() => void reload()}>
              {f.reload}
            </Button>
          }
        >
          {f.conflictBody}
        </Callout>
      )}
      {serverError && !editing && (
        <Callout tone="danger" action={<Button size="xs" variant="ghost" onClick={() => setServerError('')}><X className="size-3.5" /></Button>}>
          {serverError}
        </Callout>
      )}

      {view === 'docs' && <FlagsIntegrationDocs />}

      {view === 'simulator' && <FlagsSimulator org={org} project={project} env={env} flags={flags} />}

      {view === 'history' && (
        <FlagsHistorySection
          org={org}
          project={project}
          env={env}
          current={doc.version}
          canWrite={canWrite}
          onRolledBack={(d) => {
            applySaved(d, f.rolledBack(d.version))
            setView('flags')
          }}
          onError={onWriteError}
        />
      )}

      {view === 'flags' && (
        <div className="flex flex-col gap-4">
          <Callout>{f.notSecrets}</Callout>
          {!canWrite && <Callout>{f.readonly}</Callout>}
          {doc.warnings && doc.warnings.length > 0 && <FlagsWarningBanner warnings={doc.warnings} />}

          <div className="flex flex-wrap items-center justify-between gap-3">
            <div className="flex min-w-0 flex-1 flex-wrap items-center gap-2">
              <IconInput
                icon={<Search />}
                value={search}
                onChange={(e) => setSearch(e.target.value)}
                placeholder={f.searchPlaceholder}
                wrapperClassName="w-full max-w-xs"
              />
              {doc.version > 0 && (
                <span className="font-desc text-xs text-description">
                  {f.versionMeta(doc.version, fmtBytes(doc.size))}
                  {doc.updated_at ? ` · ${relTime(lang, doc.updated_at)}` : ''}
                </span>
              )}
            </div>
            {canWrite && (
              <Button
                variant="primary"
                size="sm"
                onClick={() => {
                  setServerError('')
                  setEditing({ mode: 'create' })
                }}
              >
                <Plus />
                {f.createFlag}
              </Button>
            )}
          </div>

          {flags.length === 0 ? (
            <Card>
              <EmptyState
                icon={Flag}
                title={f.emptyTitle}
                body={f.emptyBody}
                action={
                  canWrite ? (
                    <Button variant="primary" onClick={() => setEditing({ mode: 'create' })}>
                      <Plus />
                      {f.createFlag}
                    </Button>
                  ) : undefined
                }
              />
            </Card>
          ) : filtered.length === 0 ? (
            <Panel className="py-8 text-center font-desc text-sm text-description">{f.noMatches}</Panel>
          ) : (
            <div className="divide-y divide-border-light rounded-lg border border-border-light bg-surface">
              {filtered.map((fl) => {
                const variantCount = fl.variants ? Object.keys(fl.variants).length : 0
                const overrideCount = fl.overrides ? Object.keys(fl.overrides).length : 0
                const ruleCount = fl.rules?.length ?? 0
                const pct = fl.status === 'completed' ? 100 : fl.status === 'off' ? 0 : fl.percentage
                const canGoOff = !(fl.holdout_required && fl.status === 'running')
                const canComplete = !fl.holdout_required

                return (
                  <div key={fl.key} className="flex flex-col gap-3 p-4 sm:flex-row sm:items-center sm:justify-between">
                    <div className="min-w-0 flex-1 space-y-1.5">
                      <div className="flex flex-wrap items-center gap-2">
                        <Mono className="text-base font-semibold text-title">{fl.key}</Mono>
                        {fl.name && <span className="text-sm text-subtitle">{fl.name}</span>}
                        <StatusPill tone={STATUS_TONE[fl.status]}>{statusLabel(fl.status)}</StatusPill>
                        {fl.client_exposed && (
                          <Badge tone="progress">
                            <Globe />
                            {f.clientExposedBadge}
                          </Badge>
                        )}
                        {fl.holdout_required && (
                          <Badge tone="warn">
                            <ShieldCheck />
                            {f.holdoutBadge}
                          </Badge>
                        )}
                      </div>
                      {fl.description && <p className="font-desc text-sm text-description">{fl.description}</p>}
                      <div className="flex flex-wrap items-center gap-2 pt-0.5">
                        <div className="flex items-center gap-2">
                          <div className="h-1.5 w-24 overflow-hidden rounded-full bg-fill-strong">
                            <div
                              className={cn(
                                'h-full rounded-full transition-all',
                                fl.status === 'off' ? 'bg-border' : fl.status === 'completed' ? 'bg-success-fg' : 'bg-primary',
                              )}
                              style={{ width: `${Math.min(100, Math.max(0, pct))}%` }}
                            />
                          </div>
                          <span className="font-mono text-xs text-subtitle">{fmtPct(pct)}</span>
                        </div>
                        {variantCount > 0 && <Chip>{f.variantsBadge(variantCount)}</Chip>}
                        {overrideCount > 0 && <Chip>{f.overridesBadge(overrideCount)}</Chip>}
                        {ruleCount > 0 && <Chip>{f.rulesBadge(ruleCount)}</Chip>}
                      </div>
                    </div>

                    {canWrite && (
                      <div className="flex shrink-0 flex-wrap items-center gap-1.5">
                        <NativeSelect
                          aria-label={`${f.quickStatus} ${fl.key}`}
                          inputSize="sm"
                          appearance="chip"
                          value={fl.status}
                          disabled={upsertMut.isPending}
                          onChange={(e) => quickStatusChange(fl, e.target.value as FlagStatus)}
                        >
                          <option value="off" disabled={!canGoOff}>{f.statusOff}</option>
                          <option value="running">{f.statusRunning}</option>
                          <option value="completed" disabled={!canComplete}>{f.statusCompleted}</option>
                        </NativeSelect>
                        <Button
                          size="xs"
                          variant="outline"
                          onClick={() => {
                            setServerError('')
                            setEditing({ mode: 'edit', flag: fl })
                          }}
                        >
                          <Pencil />
                          {t.common.edit}
                        </Button>
                        {!(fl.holdout_required && fl.status === 'running') && (
                          <>
                            <Button size="xs" variant="ghost" title={f.rotateSalt} onClick={() => setRotating(fl)}>
                              <RefreshCw />
                            </Button>
                            <Button size="xs" variant="danger-ghost" title={f.deleteFlag} onClick={() => setDeleting(fl)}>
                              <Trash2 />
                            </Button>
                          </>
                        )}
                      </div>
                    )}
                  </div>
                )
              })}
            </div>
          )}

          {editing && (
            <FlagEditorDialog
              mode={editing.mode}
              initial={editing.flag}
              saving={upsertMut.isPending}
              conflict={conflict}
              error={serverError}
              onReload={() => {
                setEditing(null)
                void reload()
              }}
              onClose={() => {
                setEditing(null)
                setServerError('')
                setConflict(false)
              }}
              onSave={(flag) => {
                setServerError('')
                setConflict(false)
                upsertMut.mutate(flag)
              }}
            />
          )}

          <ConfirmDialog
            open={!!deleting}
            onOpenChange={(v) => { if (!v) setDeleting(null) }}
            title={f.deleteFlag}
            body={deleting ? f.deleteFlagBody(deleting.key) : undefined}
            confirmLabel={t.common.delete}
            danger
            loading={deleteMut.isPending}
            onConfirm={() => { if (deleting) deleteMut.mutate(deleting.key) }}
          />

          <ConfirmDialog
            open={!!rotating}
            onOpenChange={(v) => { if (!v) setRotating(null) }}
            title={f.rotateSaltTitle}
            body={rotating ? f.rotateSaltBody(rotating.key) : undefined}
            confirmLabel={f.rotateSalt}
            loading={rotateMut.isPending}
            onConfirm={() => { if (rotating) rotateMut.mutate(rotating.key) }}
          />
        </div>
      )}
    </CapabilityViews>
  )
}

function FlagsWarningBanner({ warnings }: { warnings: ConfigWarning[] }) {
  const f = useFeatureFlagsText()
  return (
    <Callout tone="warn" title={f.warningsTitle}>
      <p className="mb-1.5">{f.warningsBody}</p>
      <ul className="list-disc space-y-0.5 pl-4 font-mono text-xs">
        {warnings.map((w, i) => (
          <li key={i}>
            {w.path}: {w.code}
          </li>
        ))}
      </ul>
    </Callout>
  )
}

interface VariantRow {
  name: string
  weight: string
}

interface OverrideRow {
  subject: string
  variant: string
}

interface RuleDraft {
  id: string
  description: string
  variant: string
  percentage: string
  conditions: { attribute: string; op: FlagOperator; valuesText: string }[]
}

function FlagEditorDialog({
  mode,
  initial,
  saving,
  conflict,
  error,
  onReload,
  onClose,
  onSave,
}: {
  mode: 'create' | 'edit'
  initial?: FeatureFlag
  saving: boolean
  conflict: boolean
  error: string
  onReload: () => void
  onClose: () => void
  onSave: (flag: FeatureFlag) => void
}) {
  const t = useT()
  const f = useFeatureFlagsText()

  const lockedHoldout = mode === 'edit' && !!initial?.holdout_required
  const lockedRunningHoldout = lockedHoldout && initial?.status === 'running'

  const [key, setKey] = React.useState(initial?.key ?? '')
  const [name, setName] = React.useState(initial?.name ?? '')
  const [description, setDescription] = React.useState(initial?.description ?? '')
  const [status, setStatus] = React.useState<FlagStatus>(initial?.status ?? 'off')
  const [percentage, setPercentage] = React.useState<number>(initial?.percentage ?? 0)
  const [pctText, setPctText] = React.useState<string>(String(initial?.percentage ?? 0))
  const [multiArm, setMultiArm] = React.useState<boolean>(() => !!(initial?.variants && Object.keys(initial.variants).length > 0))
  const [variants, setVariants] = React.useState<VariantRow[]>(() =>
    initial?.variants && Object.keys(initial.variants).length > 0
      ? Object.entries(initial.variants).map(([k, w]) => ({ name: k, weight: String(w) }))
      : [
          { name: 'variant_a', weight: '50' },
          { name: 'variant_b', weight: '50' },
        ],
  )
  const [payloadTexts, setPayloadTexts] = React.useState<Record<string, string>>(() => {
    const out: Record<string, string> = {}
    if (initial?.payloads) {
      for (const [k, v] of Object.entries(initial.payloads)) {
        out[k] = typeof v === 'string' ? JSON.stringify(v) : JSON.stringify(v, null, 2)
      }
    }
    return out
  })
  const [overrides, setOverrides] = React.useState<OverrideRow[]>(() =>
    initial?.overrides ? Object.entries(initial.overrides).map(([s, v]) => ({ subject: s, variant: v })) : [],
  )
  const [internalVariant, setInternalVariant] = React.useState(initial?.internal_variant ?? '')
  const [rules, setRules] = React.useState<RuleDraft[]>(() =>
    (initial?.rules ?? []).map((r) => ({
      id: r.id,
      description: r.description ?? '',
      variant: r.variant ?? '',
      percentage: r.percentage === undefined || r.percentage === null ? '' : String(r.percentage),
      conditions: (r.conditions ?? []).map((c) => ({
        attribute: c.attribute,
        op: c.op,
        valuesText: (c.values ?? []).join(', '),
      })),
    })),
  )
  const [holdoutRequired, setHoldoutRequired] = React.useState(!!initial?.holdout_required)
  const [clientExposed, setClientExposed] = React.useState(!!initial?.client_exposed)
  const [localError, setLocalError] = React.useState('')

  const activeVariantNames = React.useMemo(() => {
    if (!multiArm) return ['control', 'treatment']
    const names = variants.map((v) => v.name.trim()).filter(Boolean)
    return ['control', ...Array.from(new Set(names))]
  }, [multiArm, variants])

  // Keep variant references in sync whenever the user switches binary <-> multi-arm or edits variant names.
  React.useEffect(() => {
    const allowed = new Set(activeVariantNames)
    const fallbackTreatment = activeVariantNames[1] ?? 'control'
    setOverrides((prev) =>
      prev.some((o) => o.variant && !allowed.has(o.variant))
        ? prev.map((o) => (o.variant && !allowed.has(o.variant) ? { ...o, variant: fallbackTreatment } : o))
        : prev,
    )
    setInternalVariant((prev) => (prev && !allowed.has(prev) ? '' : prev))
    setRules((prev) =>
      prev.some((r) => r.variant && !allowed.has(r.variant))
        ? prev.map((r) => (r.variant && !allowed.has(r.variant) ? { ...r, variant: '' } : r))
        : prev,
    )
  }, [activeVariantNames])

  const minPct = lockedRunningHoldout ? initial?.percentage ?? 0 : 0
  const maxPct = holdoutRequired ? 99.99 : 100

  const setPctBounded = (n: number) => {
    const bounded = Math.max(minPct, Math.min(maxPct, clampPct(n)))
    setPercentage(bounded)
    setPctText(String(bounded))
  }

  const submit = (e: React.FormEvent) => {
    e.preventDefault()
    setLocalError('')

    const trimKey = key.trim()
    if (!trimKey) {
      setLocalError(`${f.fieldKey} is required`)
      return
    }

    const parsedPct = Number(pctText.trim())
    if (pctText.trim() === '' || !Number.isFinite(parsedPct) || parsedPct < minPct || parsedPct > maxPct) {
      setLocalError(`${f.fieldPercentage}: ${minPct}–${maxPct}`)
      return
    }
    const finalPct = clampPct(parsedPct)

    let variantsMap: Record<string, number> | undefined
    if (multiArm) {
      variantsMap = {}
      for (const row of variants) {
        const vn = row.name.trim()
        if (!vn) continue
        const w = Number.parseInt(row.weight, 10)
        if (!Number.isInteger(w) || w < 1 || w > 100) {
          setLocalError(`${vn}: ${f.fieldVariantWeight}`)
          return
        }
        variantsMap[vn] = w
      }
      if (Object.keys(variantsMap).length === 0) {
        variantsMap = undefined
      }
    }

    const payloads: Record<string, unknown> = {}
    for (const vn of activeVariantNames) {
      const raw = (payloadTexts[vn] ?? '').trim()
      if (!raw) continue
      try {
        payloads[vn] = JSON.parse(raw)
      } catch {
        setLocalError(f.payloadInvalidJson(vn))
        return
      }
    }

    const allowedSet = new Set(activeVariantNames)
    const overridesMap: Record<string, string> = {}
    for (const row of overrides) {
      const s = row.subject.trim()
      const v = row.variant.trim()
      if (s && v && allowedSet.has(v)) overridesMap[s] = v
    }

    const parsedRules: FlagRule[] = []
    for (const r of rules) {
      const rid = r.id.trim()
      const conds: FlagCondition[] = r.conditions
        .map((c) => ({
          attribute: c.attribute.trim(),
          op: c.op,
          values: c.valuesText
            .split(',')
            .map((x) => x.trim())
            .filter(Boolean),
        }))
        .filter((c) => c.attribute && c.values.length > 0)
      if (!rid && conds.length === 0) continue
      if (conds.length === 0) {
        setLocalError(`${rid || f.fieldRules}: ${f.addCondition}`)
        return
      }
      const rule: FlagRule = {
        id: rid || `rule_${parsedRules.length + 1}`,
        ...(r.description.trim() ? { description: r.description.trim() } : {}),
        conditions: conds,
        ...(r.variant.trim() && allowedSet.has(r.variant.trim()) ? { variant: r.variant.trim() } : {}),
      }
      if (r.percentage.trim() !== '') {
        const rp = Number(r.percentage.trim())
        if (!Number.isFinite(rp) || rp < 0 || rp > maxPct) {
          setLocalError(`${rule.id}: ${f.rulePercentage} (0–${maxPct})`)
          return
        }
        rule.percentage = clampPct(rp)
      } else if (holdoutRequired) {
        setLocalError(`${rule.id}: ${f.rulePercentage} (< 100)`)
        return
      }
      parsedRules.push(rule)
    }

    const out: FeatureFlag = {
      key: trimKey,
      name: name.trim() || undefined,
      description: description.trim() || undefined,
      status,
      percentage: finalPct,
      ...(variantsMap ? { variants: variantsMap } : {}),
      ...(Object.keys(payloads).length > 0 ? { payloads } : {}),
      ...(initial?.salt ? { salt: initial.salt } : {}),
      ...(Object.keys(overridesMap).length > 0 ? { overrides: overridesMap } : {}),
      ...(!holdoutRequired && internalVariant.trim() && allowedSet.has(internalVariant.trim()) ? { internal_variant: internalVariant.trim() } : {}),
      ...(parsedRules.length > 0 ? { rules: parsedRules } : {}),
      ...(holdoutRequired ? { holdout_required: true } : {}),
      ...(clientExposed ? { client_exposed: true } : {}),
    }
    onSave(out)
  }

  return (
    <Dialog open onOpenChange={(v) => { if (!v && !saving) onClose() }}>
      <DialogContent
        title={mode === 'create' ? f.createFlag : f.editFlag}
        divided
        className="sm:top-[8vh] sm:max-h-[84vh] sm:max-w-2xl"
        dismissible={!saving}
        footer={
          <>
            <Button disabled={saving} onClick={onClose}>{t.common.cancel}</Button>
            <Button variant="primary" form="flag-editor-form" type="submit" loading={saving}>
              {f.saveFlag}
            </Button>
          </>
        }
      >
        <form id="flag-editor-form" onSubmit={submit} className="space-y-6">
          {conflict && (
            <Callout
              tone="warn"
              title={f.conflictTitle}
              action={
                <Button size="sm" variant="primary" onClick={onReload}>
                  {f.reload}
                </Button>
              }
            >
              {f.conflictBody}
            </Callout>
          )}
          {(localError || error) && <Callout tone="danger">{localError || error}</Callout>}

          {/* Core metadata & rollout */}
          <div className="space-y-4">
            <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
              <Field label={f.fieldKey} hint={f.fieldKeyHint} htmlFor="ff-key">
                <Input
                  id="ff-key"
                  inputSize="md"
                  value={key}
                  disabled={mode === 'edit'}
                  placeholder="checkout.new_ui"
                  autoCapitalize="none"
                  spellCheck={false}
                  onChange={(e) => setKey(e.target.value)}
                />
              </Field>
              <Field label={f.fieldName} htmlFor="ff-name">
                <Input id="ff-name" inputSize="md" value={name} onChange={(e) => setName(e.target.value)} />
              </Field>
            </div>

            <Field label={f.fieldDescription} htmlFor="ff-desc">
              <Input id="ff-desc" inputSize="md" value={description} onChange={(e) => setDescription(e.target.value)} />
            </Field>

            <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
              <Field label={f.fieldStatus} htmlFor="ff-status">
                <NativeSelect
                  id="ff-status"
                  inputSize="md"
                  value={status}
                  onChange={(e) => {
                    const next = e.target.value as FlagStatus
                    setStatus(next)
                    if (next === 'completed') setPctBounded(100)
                  }}
                >
                  <option value="off" disabled={lockedRunningHoldout}>{f.statusOff}</option>
                  <option value="running">{f.statusRunning}</option>
                  <option value="completed" disabled={holdoutRequired}>{f.statusCompleted}</option>
                </NativeSelect>
              </Field>

              <Field label={f.fieldPercentage} hint={f.fieldPercentageHint} htmlFor="ff-pct">
                <div className="flex items-center gap-2.5">
                  <input
                    type="range"
                    min={minPct}
                    max={maxPct}
                    step={0.01}
                    value={percentage}
                    onChange={(e) => setPctBounded(Number(e.target.value))}
                    className="h-2 flex-1 accent-primary"
                  />
                  <Input
                    id="ff-pct"
                    inputSize="md"
                    type="number"
                    min={minPct}
                    max={maxPct}
                    step="0.01"
                    value={pctText}
                    onChange={(e) => {
                      setPctText(e.target.value)
                      const parsed = Number(e.target.value)
                      if (e.target.value.trim() !== '' && Number.isFinite(parsed)) {
                        setPercentage(Math.max(minPct, Math.min(maxPct, clampPct(parsed))))
                      }
                    }}
                    className="w-24 font-mono"
                  />
                </div>
              </Field>
            </div>
          </div>

          {/* Mode & Variants */}
          <section className="space-y-3 border-t border-border-light pt-5">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <span className="text-sm font-medium text-title">{f.fieldMode}</span>
              <div className="inline-flex rounded-md border border-border-light bg-fill-weak p-0.5">
                <button
                  type="button"
                  disabled={lockedRunningHoldout}
                  onClick={() => setMultiArm(false)}
                  className={cn(
                    'rounded px-2.5 py-1 text-xs font-medium transition-colors disabled:opacity-50',
                    !multiArm ? 'bg-surface text-title shadow-xs' : 'text-subtitle hover:text-title',
                  )}
                >
                  {f.modeBinary}
                </button>
                <button
                  type="button"
                  disabled={lockedRunningHoldout}
                  onClick={() => setMultiArm(true)}
                  className={cn(
                    'rounded px-2.5 py-1 text-xs font-medium transition-colors disabled:opacity-50',
                    multiArm ? 'bg-surface text-title shadow-xs' : 'text-subtitle hover:text-title',
                  )}
                >
                  {f.modeMultiArm}
                </button>
              </div>
            </div>

            {multiArm && (
              <div className="space-y-2">
                {variants.map((row, idx) => (
                  <div key={idx} className="flex items-center gap-2">
                    <Input
                      inputSize="sm"
                      placeholder={f.fieldVariantName}
                      value={row.name}
                      disabled={lockedRunningHoldout}
                      onChange={(e) =>
                        setVariants((prev) => prev.map((it, i) => (i === idx ? { ...it, name: e.target.value } : it)))
                      }
                    />
                    <Input
                      inputSize="sm"
                      type="number"
                      min={1}
                      max={100}
                      placeholder={f.fieldVariantWeight}
                      value={row.weight}
                      disabled={lockedRunningHoldout}
                      className="w-28 font-mono"
                      onChange={(e) =>
                        setVariants((prev) => prev.map((it, i) => (i === idx ? { ...it, weight: e.target.value } : it)))
                      }
                    />
                    {!lockedRunningHoldout && variants.length > 1 && (
                      <Button
                        type="button"
                        size="icon-xs"
                        variant="ghost"
                        onClick={() => setVariants((prev) => prev.filter((_, i) => i !== idx))}
                      >
                        <X />
                      </Button>
                    )}
                  </div>
                ))}
                {!lockedRunningHoldout && (
                  <Button
                    type="button"
                    size="xs"
                    variant="outline"
                    onClick={() => setVariants((prev) => [...prev, { name: `variant_${prev.length + 1}`, weight: '50' }])}
                  >
                    <Plus />
                    {f.addVariant}
                  </Button>
                )}
              </div>
            )}
          </section>

          {/* Variant JSON Payloads */}
          <section className="border-t border-border-light pt-5">
            <details className="group">
              <summary className="flex cursor-pointer list-none items-center gap-1.5 text-sm font-medium text-title [&::-webkit-details-marker]:hidden">
                <ChevronRight className="size-4 text-subtitle transition-transform group-open:rotate-90" />
                <span>{f.fieldPayloads}</span>
              </summary>
              <p className="mt-1 pl-[22px] font-desc text-xs text-description">{f.fieldPayloadsHint}</p>
              <div className="mt-3 space-y-3 pl-[22px]">
                {activeVariantNames.map((vn) => (
                  <Field key={vn} label={<Mono className="text-xs">{vn}</Mono>}>
                    <Textarea
                      rows={2}
                      className="min-h-14 font-mono text-xs"
                      placeholder='{"button_color": "emerald"}'
                      value={payloadTexts[vn] ?? ''}
                      onChange={(e) => setPayloadTexts((prev) => ({ ...prev, [vn]: e.target.value }))}
                    />
                  </Field>
                ))}
              </div>
            </details>
          </section>

          {/* Overrides & Internal variant */}
          <section className="space-y-4 border-t border-border-light pt-5">
            <div className="flex items-start justify-between gap-3">
              <div className="min-w-0">
                <div className="text-sm font-medium text-title">{f.fieldOverrides}</div>
                <p className="mt-0.5 font-desc text-xs text-description">{f.fieldOverridesHint}</p>
              </div>
              <Button
                type="button"
                size="xs"
                variant="outline"
                className="shrink-0"
                onClick={() => setOverrides((prev) => [...prev, { subject: '', variant: activeVariantNames[1] ?? 'treatment' }])}
              >
                <Plus />
                {f.addOverride}
              </Button>
            </div>
            {overrides.length > 0 && (
              <div className="space-y-2">
                {overrides.map((row, idx) => (
                  <div key={idx} className="flex items-center gap-2">
                    <Input
                      inputSize="sm"
                      placeholder={f.fieldSubjectId}
                      value={row.subject}
                      onChange={(e) =>
                        setOverrides((prev) => prev.map((it, i) => (i === idx ? { ...it, subject: e.target.value } : it)))
                      }
                    />
                    <NativeSelect
                      inputSize="sm"
                      value={row.variant}
                      className="w-40"
                      onChange={(e) =>
                        setOverrides((prev) => prev.map((it, i) => (i === idx ? { ...it, variant: e.target.value } : it)))
                      }
                    >
                      {activeVariantNames.map((vn) => (
                        <option key={vn} value={vn}>{vn}</option>
                      ))}
                    </NativeSelect>
                    <Button
                      type="button"
                      size="icon-xs"
                      variant="ghost"
                      onClick={() => setOverrides((prev) => prev.filter((_, i) => i !== idx))}
                    >
                      <X />
                    </Button>
                  </div>
                ))}
              </div>
            )}

            <Field label={f.fieldInternalVariant} hint={f.fieldInternalVariantHint} htmlFor="ff-internal-var">
              <NativeSelect
                id="ff-internal-var"
                inputSize="sm"
                disabled={holdoutRequired}
                value={holdoutRequired ? '' : internalVariant}
                onChange={(e) => setInternalVariant(e.target.value)}
              >
                <option value="">—</option>
                {activeVariantNames.map((vn) => (
                  <option key={vn} value={vn}>{vn}</option>
                ))}
              </NativeSelect>
            </Field>
          </section>

          {/* Targeting rules */}
          <section className="space-y-3 border-t border-border-light pt-5">
            <div className="flex items-start justify-between gap-3">
              <div className="min-w-0">
                <div className="text-sm font-medium text-title">{f.fieldRules}</div>
                <p className="mt-0.5 font-desc text-xs text-description">{f.fieldRulesHint}</p>
              </div>
              <Button
                type="button"
                size="xs"
                variant="outline"
                className="shrink-0"
                onClick={() =>
                  setRules((prev) => [
                    ...prev,
                    {
                      id: `rule_${prev.length + 1}`,
                      description: '',
                      variant: '',
                      percentage: '',
                      conditions: [{ attribute: 'plan', op: 'in', valuesText: 'pro, enterprise' }],
                    },
                  ])
                }
              >
                <Plus />
                {f.addRule}
              </Button>
            </div>

            {rules.length > 0 && (
              <div className="space-y-3">
                {rules.map((rule, rIdx) => (
                  <div key={rIdx} className="space-y-2.5 rounded-lg border border-border-light bg-fill-weak p-3.5">
                    <div className="flex flex-wrap items-center gap-2">
                      <Input
                        inputSize="sm"
                        placeholder={f.ruleId}
                        value={rule.id}
                        className="w-32 bg-surface font-mono"
                        onChange={(e) =>
                          setRules((prev) => prev.map((it, i) => (i === rIdx ? { ...it, id: e.target.value } : it)))
                        }
                      />
                      <Input
                        inputSize="sm"
                        placeholder={f.ruleDesc}
                        value={rule.description}
                        className="flex-1 bg-surface"
                        onChange={(e) =>
                          setRules((prev) => prev.map((it, i) => (i === rIdx ? { ...it, description: e.target.value } : it)))
                        }
                      />
                      <Button
                        type="button"
                        size="icon-xs"
                        variant="danger-ghost"
                        onClick={() => setRules((prev) => prev.filter((_, i) => i !== rIdx))}
                      >
                        <Trash2 />
                      </Button>
                    </div>

                    <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
                      <NativeSelect
                        inputSize="sm"
                        value={rule.variant}
                        className="bg-surface"
                        onChange={(e) =>
                          setRules((prev) => prev.map((it, i) => (i === rIdx ? { ...it, variant: e.target.value } : it)))
                        }
                      >
                        <option value="">{f.ruleVariant}</option>
                        {activeVariantNames.map((vn) => (
                          <option key={vn} value={vn}>{vn}</option>
                        ))}
                      </NativeSelect>
                      <Input
                        inputSize="sm"
                        type="number"
                        min={0}
                        max={100}
                        step="0.01"
                        placeholder={f.rulePercentage}
                        value={rule.percentage}
                        className="bg-surface font-mono"
                        onChange={(e) =>
                          setRules((prev) => prev.map((it, i) => (i === rIdx ? { ...it, percentage: e.target.value } : it)))
                        }
                      />
                    </div>

                    <div className="space-y-2 border-t border-border-light pt-2.5">
                      {rule.conditions.map((cond, cIdx) => (
                        <div key={cIdx} className="flex flex-wrap items-center gap-2 sm:flex-nowrap">
                          <Input
                            inputSize="sm"
                            placeholder={f.condAttr}
                            value={cond.attribute}
                            className="w-32 bg-surface font-mono"
                            onChange={(e) =>
                              setRules((prev) =>
                                prev.map((it, i) =>
                                  i === rIdx
                                    ? {
                                        ...it,
                                        conditions: it.conditions.map((c, j) =>
                                          j === cIdx ? { ...c, attribute: e.target.value } : c,
                                        ),
                                      }
                                    : it,
                                ),
                              )
                            }
                          />
                          <NativeSelect
                            inputSize="sm"
                            value={cond.op}
                            className="w-28 bg-surface"
                            onChange={(e) =>
                              setRules((prev) =>
                                prev.map((it, i) =>
                                  i === rIdx
                                    ? {
                                        ...it,
                                        conditions: it.conditions.map((c, j) =>
                                          j === cIdx ? { ...c, op: e.target.value as FlagOperator } : c,
                                        ),
                                      }
                                    : it,
                                ),
                              )
                            }
                          >
                            {OPERATORS.map((op) => (
                              <option key={op} value={op}>{op}</option>
                            ))}
                          </NativeSelect>
                          <Input
                            inputSize="sm"
                            placeholder={f.condValues}
                            value={cond.valuesText}
                            className="flex-1 bg-surface"
                            onChange={(e) =>
                              setRules((prev) =>
                                prev.map((it, i) =>
                                  i === rIdx
                                    ? {
                                        ...it,
                                        conditions: it.conditions.map((c, j) =>
                                          j === cIdx ? { ...c, valuesText: e.target.value } : c,
                                        ),
                                      }
                                    : it,
                                ),
                              )
                            }
                          />
                          {rule.conditions.length > 1 && (
                            <Button
                              type="button"
                              size="icon-xs"
                              variant="ghost"
                              onClick={() =>
                                setRules((prev) =>
                                  prev.map((it, i) =>
                                    i === rIdx ? { ...it, conditions: it.conditions.filter((_, j) => j !== cIdx) } : it,
                                  ),
                                )
                              }
                            >
                              <X />
                            </Button>
                          )}
                        </div>
                      ))}
                      <Button
                        type="button"
                        size="xs"
                        variant="ghost"
                        onClick={() =>
                          setRules((prev) =>
                            prev.map((it, i) =>
                              i === rIdx
                                ? { ...it, conditions: [...it.conditions, { attribute: '', op: 'eq', valuesText: '' }] }
                                : it,
                            ),
                          )
                        }
                      >
                        <Plus />
                        {f.addCondition}
                      </Button>
                    </div>
                  </div>
                ))}
              </div>
            )}
          </section>

          {/* Guardrails & Browser Exposure */}
          <section className="divide-y divide-border-light border-t border-border-light pt-1">
            <div className="flex items-start justify-between gap-4 py-4">
              <div className="min-w-0">
                <div className="text-sm font-medium text-title">{f.fieldClientExposed}</div>
                <p className="mt-0.5 font-desc text-xs text-description">{f.fieldClientExposedHint}</p>
              </div>
              <Switch checked={clientExposed} onCheckedChange={setClientExposed} />
            </div>

            <div className="flex items-start justify-between gap-4 pt-4">
              <div className="min-w-0">
                <div className="text-sm font-medium text-title">{f.fieldHoldout}</div>
                <p className="mt-0.5 font-desc text-xs text-description">{f.fieldHoldoutHint}</p>
              </div>
              <Switch
                checked={holdoutRequired}
                disabled={lockedHoldout}
                onCheckedChange={(checked) => {
                  setHoldoutRequired(checked)
                  if (checked) {
                    setInternalVariant('')
                    if (status === 'completed') setStatus('running')
                    if (percentage >= 100) {
                      setPercentage(95)
                      setPctText('95')
                    }
                  }
                }}
              />
            </div>
          </section>
        </form>
      </DialogContent>
    </Dialog>
  )
}

function FlagsSimulator({
  org,
  project,
  env,
  flags,
}: {
  org: string
  project: string
  env: Environment
  flags: FeatureFlag[]
}) {
  const t = useT()
  const f = useFeatureFlagsText()
  const [subject, setSubject] = React.useState('user_42')
  const [extraSubjects, setExtraSubjects] = React.useState('')
  const [internal, setInternal] = React.useState(false)
  const [attrs, setAttrs] = React.useState<{ key: string; value: string }[]>([
    { key: 'plan', value: 'pro' },
  ])
  const [result, setResult] = React.useState<ProjectFlagsEvalResponse | null>(null)

  const evalMut = useMutation({
    mutationFn: () => {
      const attributes: Record<string, string> = {}
      for (const a of attrs) {
        if (a.key.trim()) attributes[a.key.trim()] = a.value
      }
      const subjects = extraSubjects
        .split(',')
        .map((s) => s.trim())
        .filter(Boolean)
      return api.evaluateProjectFlags(org, project, env.id, {
        subject: subject.trim(),
        ...(subjects.length > 0 ? { subjects } : {}),
        internal,
        ...(Object.keys(attributes).length > 0 ? { attributes } : {}),
      })
    },
    onSuccess: setResult,
    onError: (e) => toastError(t, e),
  })

  return (
    <div className="flex flex-col gap-4">
      <Card>
        <CardHeader title={f.simTitle} description={f.simDesc} />
        <CardBody className="space-y-4">
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <Field label={f.simSubject} htmlFor="sim-subject">
              <Input
                id="sim-subject"
                inputSize="md"
                value={subject}
                placeholder={f.simSubjectPlaceholder}
                onChange={(e) => setSubject(e.target.value)}
              />
            </Field>
            <Field label={f.simExtraSubjects} htmlFor="sim-extra">
              <Input
                id="sim-extra"
                inputSize="md"
                value={extraSubjects}
                placeholder={f.simExtraPlaceholder}
                onChange={(e) => setExtraSubjects(e.target.value)}
              />
            </Field>
          </div>

          <label className="flex items-center gap-2 text-sm text-title">
            <Checkbox checked={internal} onChange={(e) => setInternal(e.target.checked)} />
            <span>{f.simInternal}</span>
          </label>

          <div className="space-y-2">
            <div className="flex items-center justify-between">
              <span className="text-sm font-medium text-title">{f.simAttrs}</span>
              <Button
                type="button"
                size="xs"
                variant="outline"
                onClick={() => setAttrs((prev) => [...prev, { key: '', value: '' }])}
              >
                <Plus />
                {f.addAttr}
              </Button>
            </div>
            {attrs.map((row, idx) => (
              <div key={idx} className="flex items-center gap-2">
                <Input
                  inputSize="sm"
                  placeholder={f.attrKey}
                  value={row.key}
                  className="w-44 font-mono"
                  onChange={(e) =>
                    setAttrs((prev) => prev.map((it, i) => (i === idx ? { ...it, key: e.target.value } : it)))
                  }
                />
                <Input
                  inputSize="sm"
                  placeholder={f.attrValue}
                  value={row.value}
                  className="flex-1"
                  onChange={(e) =>
                    setAttrs((prev) => prev.map((it, i) => (i === idx ? { ...it, value: e.target.value } : it)))
                  }
                />
                <Button
                  type="button"
                  size="icon-xs"
                  variant="ghost"
                  onClick={() => setAttrs((prev) => prev.filter((_, i) => i !== idx))}
                >
                  <X />
                </Button>
              </div>
            ))}
          </div>

          <div>
            <Button variant="primary" size="sm" loading={evalMut.isPending} onClick={() => evalMut.mutate()}>
              <Play />
              {f.runEval}
            </Button>
          </div>
        </CardBody>
      </Card>

      {!result ? (
        <Panel className="py-8 text-center font-desc text-sm text-description">{f.evalEmpty}</Panel>
      ) : Object.keys(result.flags).length === 0 && flags.length === 0 ? (
        <Panel className="py-8 text-center font-desc text-sm text-description">{f.emptyTitle}</Panel>
      ) : (
        <div className="overflow-x-auto rounded-lg border border-border-light bg-surface">
          <table className="w-full border-collapse text-left text-sm">
            <thead>
              <tr className="border-b border-border-light bg-fill-weak text-xs font-medium text-description">
                <th className="px-4 py-2.5">{f.colFlag}</th>
                <th className="px-4 py-2.5">{f.colEnabled}</th>
                <th className="px-4 py-2.5">{f.colVariant}</th>
                <th className="px-4 py-2.5">{f.colReason}</th>
                <th className="px-4 py-2.5">{f.colPayload}</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-border-light">
              {Object.values(result.flags)
                .sort((a, b) => a.key.localeCompare(b.key))
                .map((r) => (
                  <tr key={r.key}>
                    <td className="px-4 py-2.5">
                      <Mono className="font-medium text-title">{r.key}</Mono>
                    </td>
                    <td className="px-4 py-2.5">
                      <Badge tone={r.enabled ? 'ok' : 'neutral'}>{r.enabled ? f.enabledYes : f.enabledNo}</Badge>
                    </td>
                    <td className="px-4 py-2.5">
                      <Chip mono>{r.variant}</Chip>
                    </td>
                    <td className="px-4 py-2.5 font-desc text-xs text-subtitle">
                      {f.reasonLabels[r.reason] ?? r.reason}
                      {r.rule_id ? <Mono className="ml-1.5 text-description">({r.rule_id})</Mono> : null}
                    </td>
                    <td className="px-4 py-2.5">
                      {r.value !== undefined ? (
                        <Mono className="text-xs text-subtitle">{JSON.stringify(r.value)}</Mono>
                      ) : (
                        <span className="text-xs text-description">—</span>
                      )}
                    </td>
                  </tr>
                ))}
            </tbody>
          </table>
        </div>
      )}
    </div>
  )
}

function FlagsHistorySection({
  org,
  project,
  env,
  current,
  canWrite,
  onRolledBack,
  onError,
}: {
  org: string
  project: string
  env: Environment
  current: number
  canWrite: boolean
  onRolledBack: (d: ProjectFlagsDocument) => void
  onError: (e: unknown) => void
}) {
  const f = useFeatureFlagsText()
  const lang = useLang()
  const [inspecting, setInspecting] = React.useState<number | null>(null)
  const [rolling, setRolling] = React.useState<ProjectFlagVersion | null>(null)

  const versions = useInfiniteQuery({
    queryKey: qk.projectFlagVersions(org, project, env.id),
    queryFn: ({ pageParam }) => api.projectFlagVersions(org, project, env.id, pageParam),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.next || undefined,
  })

  const inspectQuery = useQuery({
    queryKey: [...qk.projectFlagVersions(org, project, env.id), 'item', inspecting],
    queryFn: () => api.projectFlagVersion(org, project, env.id, inspecting!),
    enabled: inspecting !== null,
  })

  const rollbackMut = useMutation({
    mutationFn: (version: number) =>
      api.rollbackProjectFlags(org, project, env.id, { version, base_version: current }),
    onSuccess: (d) => {
      setRolling(null)
      onRolledBack(d)
    },
    onError: (e) => {
      setRolling(null)
      onError(e)
    },
  })

  if (versions.isPending) return <ListSkeleton rows={4} />
  if (versions.isError) return <ErrorState error={versions.error} onRetry={() => void versions.refetch()} />

  const items = versions.data.pages.flatMap((p) => p.items)
  if (items.length === 0) {
    return (
      <Card>
        <EmptyState icon={History} title={f.historyEmpty} body={f.historyEmptyBody} />
      </Card>
    )
  }

  return (
    <div className="space-y-3">
      <div className="divide-y divide-border-light rounded-lg border border-border-light bg-surface">
        {items.map((v) => (
          <div key={v.version} className="flex flex-wrap items-center justify-between gap-3 px-4 py-3">
            <div className="min-w-0 space-y-0.5">
              <div className="flex items-center gap-2">
                <Mono className="font-semibold text-title">v{v.version}</Mono>
                {v.version === current && <Badge tone="ok">{f.versionCurrent}</Badge>}
                <span className="font-desc text-xs text-description">{fmtBytes(v.size)}</span>
              </div>
              <div className="font-desc text-xs text-description">
                {fmtDateTime(lang, v.created_at)}
                {v.created_by_email ? ` · ${v.created_by_email}` : ''}
              </div>
            </div>
            <div className="flex items-center gap-1.5">
              <Button size="xs" variant="outline" onClick={() => setInspecting(v.version)}>
                <Eye />
                {f.inspectVersion}
              </Button>
              {canWrite && v.version !== current && (
                <Button size="xs" variant="secondary" onClick={() => setRolling(v)}>
                  <RotateCcw />
                  {f.rollback}
                </Button>
              )}
            </div>
          </div>
        ))}
      </div>

      {versions.hasNextPage && (
        <div className="flex justify-center">
          <Button size="sm" variant="outline" loading={versions.isFetchingNextPage} onClick={() => void versions.fetchNextPage()}>
            {f.loadMore}
          </Button>
        </div>
      )}

      <Dialog open={inspecting !== null} onOpenChange={(v) => { if (!v) setInspecting(null) }}>
        <DialogContent title={inspecting ? `v${inspecting}` : ''} className="sm:max-w-2xl">
          {inspectQuery.isPending ? (
            <ListSkeleton rows={3} />
          ) : inspectQuery.isError ? (
            <ErrorState error={inspectQuery.error} onRetry={() => void inspectQuery.refetch()} />
          ) : (
            <CodeBlock
              language="json"
              code={JSON.stringify(inspectQuery.data?.flags ?? [], null, 2)}
              preClassName="max-h-[55vh]"
            />
          )}
        </DialogContent>
      </Dialog>

      <ConfirmDialog
        open={!!rolling}
        onOpenChange={(v) => { if (!v) setRolling(null) }}
        title={rolling ? f.rollbackTitle(rolling.version) : ''}
        body={rolling ? f.rollbackBody(rolling.version) : undefined}
        confirmLabel={f.rollback}
        loading={rollbackMut.isPending}
        onConfirm={() => { if (rolling) rollbackMut.mutate(rolling.version) }}
      />
    </div>
  )
}

const SNIPPET_JS = `import { flags } from '@evumi/berth-config'

// Local deterministic evaluation (zero per-request network hop)
const enabled = await flags.isEnabled('checkout.new_ui', {
  subject: user.id,
  attributes: { plan: org.plan },
})

const res = await flags.evaluate('pricing.banner', {
  subject: user.id,
  internal: user.isStaff,
})
// res => { key, enabled, variant, value, reason }`

const SNIPPET_GO = `import berth "github.com/evumi/berth/sdk/go"

client, err := berth.NewFlags(berth.FlagsOptions{})
if err != nil {
    return err
}
defer client.Close()

enabled, err := client.IsEnabled(ctx, "checkout.new_ui", berth.EvalContext{
    Subject:    user.ID,
    Attributes: map[string]string{"plan": org.Plan},
})`

const SNIPPET_HTTP = `curl -sS -X POST "$BERTH_CONFIG_URL/v1/flags/evaluate" \\
  -H "Authorization: Bearer $BERTH_CONFIG_TOKEN" \\
  -H "Content-Type: application/json" \\
  -d '{"subject":"user_42","attributes":{"plan":"pro"}}'`

const SNIPPET_BROWSER = `// Same-origin call to Berth Edge; only flags with client_exposed=true are returned.
const res = await fetch('/_berth/flags', { credentials: 'same-origin' })
const { flags } = await res.json()
if (flags['checkout.new_ui']?.enabled) {
  renderNewCheckout(flags['checkout.new_ui'].value)
}`

function FlagsIntegrationDocs() {
  const f = useFeatureFlagsText()
  return (
    <div className="space-y-4">
      <Card>
        <CardHeader title={f.docsTitle} description={f.docsDesc} />
        <CardBody className="space-y-4">
          <CodeBlock label={f.docsJsLabel} language="typescript" code={SNIPPET_JS} />
          <CodeBlock label={f.docsGoLabel} language="go" code={SNIPPET_GO} />
          <CodeBlock label={f.docsHttpLabel} language="bash" code={SNIPPET_HTTP} />
          <CodeBlock
            label={f.docsBrowserLabel}
            language="typescript"
            note={f.docsBrowserNote}
            code={SNIPPET_BROWSER}
          />
          <div className="flex items-center gap-2 rounded-md border border-border-light bg-surface-medium px-3 py-2 text-xs text-subtitle">
            <Mono className="flex-1">$BERTH_CONFIG_URL/v1/flags</Mono>
            <CopyButton value="$BERTH_CONFIG_URL/v1/flags" />
          </div>
        </CardBody>
      </Card>
    </div>
  )
}

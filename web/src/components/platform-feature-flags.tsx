import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Building2, Flag, Pencil, Play, Plus, ShieldCheck, Trash2, Users, X } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type {
  FlagEvalResult,
  FlagStatus,
  OrgFlagAssignment,
  PlatformFeatureFlag,
  PlatformFeatureFlagInput,
  PlatformOrg,
} from '@/lib/types'
import { cn } from '@/lib/utils'
import { useT } from '@/i18n'
import { useFeatureFlagsText } from '@/i18n/feature-flags'
import { toastError } from '@/components/toast-error'
import { ErrorState, Mono } from '@/components/common'
import { ConfirmDialog } from '@/components/confirm'
import { SettingsSkeleton } from '@/components/settings-skeleton'
import { SEC_BODY, SEC_FOOT, SEC_HEAD } from '@/components/project-settings'
import { Badge, Chip, StatusPill, type StatusTone } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardFooter, CardHeader, Panel } from '@/components/ui/card'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Callout, EmptyState, toast } from '@/components/ui/feedback'
import { Checkbox, Field, Input, NativeSelect } from '@/components/ui/input'
import { Switch } from '@/components/ui/menu'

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

function defaultVariantFor(flag?: PlatformFeatureFlag): string {
  if (flag?.variants) {
    const names = Object.keys(flag.variants).sort()
    if (names.length > 0) return names[0]!
  }
  return 'treatment'
}

function variantChoicesFor(flag?: PlatformFeatureFlag): string[] {
  if (flag?.variants) {
    const names = Object.keys(flag.variants).sort()
    if (names.length > 0) return [...names, 'control']
  }
  return ['treatment', 'control']
}

export function PlatformFeatureFlagsSection() {
  const t = useT()
  const f = useFeatureFlagsText()
  const qc = useQueryClient()

  const flagsQuery = useQuery(q.platformFeatureFlags())
  const orgsQuery = useQuery(q.platformOrgs())

  const [selectedKey, setSelectedKey] = React.useState<string | null>(null)
  const [editing, setEditing] = React.useState<{ mode: 'create' | 'edit'; flag?: PlatformFeatureFlag } | null>(null)
  const [deleting, setDeleting] = React.useState<PlatformFeatureFlag | null>(null)

  const refreshAll = (key?: string) => {
    void qc.invalidateQueries({ queryKey: qk.platformFeatureFlags })
    void qc.invalidateQueries({ queryKey: qk.me })
    void qc.invalidateQueries({ queryKey: ['platform', 'orgs'] })
    void qc.invalidateQueries({
      predicate: (query) => Array.isArray(query.queryKey) && query.queryKey[0] === 'org' && query.queryKey[2] === 'feature-flags',
    })
    if (key) void qc.invalidateQueries({ queryKey: qk.platformFeatureFlag(key) })
  }

  const toggleInternalMut = useMutation({
    mutationFn: ({ key, enabled }: { key: string; enabled: boolean }) =>
      api.setPlatformFeatureFlagInternalAccess(key, enabled),
    onSuccess: (updated) => {
      refreshAll(updated.key)
      toast(f.platInternalSaved(updated.key, !!updated.internal_access))
    },
    onError: (e) => toastError(t, e),
  })

  const createMut = useMutation({
    mutationFn: (body: PlatformFeatureFlagInput) => api.createPlatformFeatureFlag(body),
    onSuccess: (created) => {
      setEditing(null)
      setSelectedKey(created.key)
      refreshAll(created.key)
      toast(f.platFlagCreated(created.key))
    },
    onError: (e) => toastError(t, e),
  })

  const updateMut = useMutation({
    mutationFn: ({ key, body }: { key: string; body: PlatformFeatureFlagInput }) =>
      api.updatePlatformFeatureFlag(key, body),
    onSuccess: (updated) => {
      setEditing(null)
      refreshAll(updated.key)
      toast(f.platFlagUpdated(updated.key))
    },
    onError: (e) => toastError(t, e),
  })

  const deleteMut = useMutation({
    mutationFn: (key: string) => api.deletePlatformFeatureFlag(key),
    onSuccess: (_, key) => {
      setDeleting(null)
      if (selectedKey === key) setSelectedKey(null)
      refreshAll(key)
      toast(f.platFlagDeleted(key))
    },
    onError: (e) => {
      setDeleting(null)
      toastError(t, e)
    },
  })

  if (flagsQuery.isPending) return <SettingsSkeleton variant="list" />
  if (flagsQuery.isError) return <ErrorState error={flagsQuery.error} onRetry={() => void flagsQuery.refetch()} />

  const items = flagsQuery.data.items
  const orgs = orgsQuery.data?.items ?? []
  const statusLabel = (st: FlagStatus) =>
    st === 'running' ? f.statusRunning : st === 'completed' ? f.statusCompleted : f.statusOff

  return (
    <div className="flex flex-col gap-6">
      {/* Card 1: Platform rollout flags */}
      <Card>
        <CardHeader
          className={SEC_HEAD}
          icon={<Flag />}
          title={f.platTitle}
          description={f.platDesc}
          actions={
            <Button variant="primary" size="sm" onClick={() => setEditing({ mode: 'create' })}>
              <Plus />
              {f.platCreateFlag}
            </Button>
          }
        />
        <CardBody className={SEC_BODY}>
          {items.length === 0 ? (
            <EmptyState icon={Flag} title={f.emptyTitle} body={f.platDesc} />
          ) : (
            <div className="divide-y divide-border-light rounded-lg border border-border-light bg-surface">
              {items.map((fl) => {
                const isSelected = selectedKey === fl.key
                const pct = fl.status === 'completed' ? 100 : fl.status === 'off' ? 0 : fl.percentage
                const internalAllowed = fl.allow_internal && !fl.holdout_required

                return (
                  <div
                    key={fl.key}
                    className={cn(
                      'flex flex-col gap-3 p-4 transition-colors sm:flex-row sm:items-center sm:justify-between',
                      isSelected && 'bg-fill-weak/60',
                    )}
                  >
                    <button
                      type="button"
                      onClick={() => setSelectedKey(isSelected ? null : fl.key)}
                      className="min-w-0 flex-1 space-y-1.5 text-left"
                    >
                      <div className="flex flex-wrap items-center gap-2">
                        <Mono className="text-base font-semibold text-title">{fl.key}</Mono>
                        {fl.name && <span className="text-sm text-subtitle">{fl.name}</span>}
                        <Badge tone={fl.is_catalog ? 'accent' : 'outline'}>
                          {fl.is_catalog ? f.catalogBadge : f.customBadge}
                        </Badge>
                        <StatusPill tone={STATUS_TONE[fl.status]}>{statusLabel(fl.status)}</StatusPill>
                        {!fl.allow_internal && <Badge tone="neutral">{f.orgOnlyBadge}</Badge>}
                        {fl.holdout_required && (
                          <Badge tone="warn">
                            <ShieldCheck />
                            {f.holdoutBadge}
                          </Badge>
                        )}
                      </div>
                      {fl.description && <p className="font-desc text-sm text-description">{fl.description}</p>}
                      <div className="flex flex-wrap items-center gap-3 pt-0.5">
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
                        <Chip>
                          <Users />
                          {f.orgsCount(fl.org_count)}
                        </Chip>
                        {fl.variants && Object.keys(fl.variants).length > 0 && (
                          <Chip>{f.variantsBadge(Object.keys(fl.variants).length)}</Chip>
                        )}
                      </div>
                    </button>

                    <div className="flex shrink-0 flex-wrap items-center gap-3">
                      <div className="flex items-center gap-2" title={!fl.allow_internal ? f.platInternalOnlyNote : undefined}>
                        <span className="font-desc text-xs text-description">{f.platInternalAccess}</span>
                        <Switch
                          checked={!!fl.internal_access}
                          disabled={!internalAllowed || toggleInternalMut.isPending}
                          onCheckedChange={(checked) => toggleInternalMut.mutate({ key: fl.key, enabled: checked })}
                        />
                      </div>

                      <div className="flex items-center gap-1">
                        <Button size="xs" variant="outline" onClick={() => setEditing({ mode: 'edit', flag: fl })}>
                          <Pencil />
                          {t.common.edit}
                        </Button>
                        {!fl.is_catalog && !(fl.holdout_required && fl.status === 'running') && (
                          <Button size="xs" variant="danger-ghost" title={t.common.delete} onClick={() => setDeleting(fl)}>
                            <Trash2 />
                          </Button>
                        )}
                      </div>
                    </div>
                  </div>
                )
              })}
            </div>
          )}

          {selectedKey && (
            <PlatformFlagDetailPanel
              key={selectedKey}
              flagKey={selectedKey}
              orgs={orgs}
              onClose={() => setSelectedKey(null)}
              onChanged={() => refreshAll(selectedKey)}
            />
          )}
        </CardBody>
      </Card>

      {/* Card 2: Per-organization flag & custom slug editor */}
      <PlatformOrgFlagsManager definedFlags={items} orgs={orgs} onChanged={() => refreshAll(selectedKey ?? undefined)} />

      {editing && (
        <PlatformFlagDialog
          mode={editing.mode}
          initial={editing.flag}
          saving={createMut.isPending || updateMut.isPending}
          onClose={() => setEditing(null)}
          onSave={(body) => {
            if (editing.mode === 'create') {
              createMut.mutate(body)
            } else if (editing.flag) {
              updateMut.mutate({ key: editing.flag.key, body })
            }
          }}
        />
      )}

      <ConfirmDialog
        open={!!deleting}
        onOpenChange={(v) => { if (!v) setDeleting(null) }}
        title={deleting ? f.platDeleteTitle(deleting.key) : ''}
        body={deleting ? f.platDeleteBody(deleting.key) : undefined}
        confirmLabel={t.common.delete}
        danger
        loading={deleteMut.isPending}
        onConfirm={() => { if (deleting) deleteMut.mutate(deleting.key) }}
      />
    </div>
  )
}

function PlatformFlagDetailPanel({
  flagKey,
  orgs,
  onClose,
  onChanged,
}: {
  flagKey: string
  orgs: PlatformOrg[]
  onClose: () => void
  onChanged: () => void
}) {
  const t = useT()
  const f = useFeatureFlagsText()
  const qc = useQueryClient()
  const detailQuery = useQuery(q.platformFeatureFlag(flagKey))

  const [addOrgId, setAddOrgId] = React.useState('')
  const [addVariant, setAddVariant] = React.useState('treatment')
  const [simOrgId, setSimOrgId] = React.useState('')
  const [simInternal, setSimInternal] = React.useState(false)
  const [simResult, setSimResult] = React.useState<FlagEvalResult | null>(null)

  const flagData = detailQuery.data?.flag
  const variantChoices = React.useMemo(() => variantChoicesFor(flagData), [flagData])

  React.useEffect(() => {
    if (!flagData) return
    if (!variantChoices.includes(addVariant)) {
      setAddVariant(defaultVariantFor(flagData))
    }
  }, [flagData, variantChoices, addVariant])

  const assignOrgMut = useMutation({
    mutationFn: async ({ targetKey, orgId, variant }: { targetKey: string; orgId: string; variant: string }) => {
      const current = await api.platformOrgFeatureFlags(orgId)
      const next: OrgFlagAssignment[] = current.explicit_flags.filter((x) => x.key !== targetKey)
      next.push({ key: targetKey, variant })
      return api.updatePlatformOrgFeatureFlags(orgId, { flags: next })
    },
    onSuccess: (_, { targetKey, orgId }) => {
      setAddOrgId('')
      void qc.invalidateQueries({ queryKey: qk.platformFeatureFlag(targetKey) })
      void qc.invalidateQueries({ queryKey: qk.platformOrgFeatureFlags(orgId) })
      onChanged()
      toast(f.platOrgAdded)
    },
    onError: (e) => toastError(t, e),
  })

  const removeOrgMut = useMutation({
    mutationFn: async ({ targetKey, orgId }: { targetKey: string; orgId: string }) => {
      const current = await api.platformOrgFeatureFlags(orgId)
      const next = current.explicit_flags.filter((x) => x.key !== targetKey)
      return api.updatePlatformOrgFeatureFlags(orgId, { flags: next })
    },
    onSuccess: (_, { targetKey, orgId }) => {
      void qc.invalidateQueries({ queryKey: qk.platformFeatureFlag(targetKey) })
      void qc.invalidateQueries({ queryKey: qk.platformOrgFeatureFlags(orgId) })
      onChanged()
      toast(f.platOrgRemoved)
    },
    onError: (e) => toastError(t, e),
  })

  const evalMut = useMutation({
    mutationFn: () =>
      api.evaluatePlatformFeatureFlag(flagKey, {
        org_id: simOrgId.trim(),
        internal: simInternal,
      }),
    onSuccess: setSimResult,
    onError: (e) => toastError(t, e),
  })

  if (detailQuery.isPending) return <Panel className="mt-4"><SettingsSkeleton variant="list" /></Panel>
  if (detailQuery.isError) return <ErrorState error={detailQuery.error} onRetry={() => void detailQuery.refetch()} />

  const { flag, orgs: assigned } = detailQuery.data
  const assignedIds = new Set(assigned.map((a) => a.org_id))
  const availableOrgs = orgs.filter((o) => !assignedIds.has(o.id))
  const effectiveVariant = variantChoices.includes(addVariant) ? addVariant : defaultVariantFor(flag)

  return (
    <Panel className="mt-4 space-y-4">
      <div className="flex items-center justify-between gap-2">
        <div className="flex items-center gap-2">
          <Mono className="text-sm font-semibold text-title">{f.platDetailTitle(flag.key)}</Mono>
          {!flag.allow_internal && <Badge tone="neutral">{f.orgOnlyBadge}</Badge>}
        </div>
        <Button size="icon-xs" variant="ghost" onClick={onClose}>
          <X />
        </Button>
      </div>

      {!flag.allow_internal && <Callout>{f.platInternalOnlyNote}</Callout>}

      <div className="grid grid-cols-1 gap-6 border-t border-border-light pt-4 lg:grid-cols-2 lg:divide-x lg:divide-border-light">
        {/* Explicit Orgs */}
        <div className="space-y-3">
          <div className="text-sm font-medium text-title">{f.platExplicitOrgs}</div>
          <div className="flex flex-wrap items-center gap-2">
            <NativeSelect
              inputSize="sm"
              className="min-w-0 flex-1 bg-surface"
              value={addOrgId}
              onChange={(e) => setAddOrgId(e.target.value)}
            >
              <option value="">{f.platAddOrgPlaceholder}</option>
              {availableOrgs.map((o) => (
                <option key={o.id} value={o.id}>
                  {o.name} ({o.slug})
                </option>
              ))}
            </NativeSelect>
            <NativeSelect
              inputSize="sm"
              className="w-32 bg-surface"
              value={effectiveVariant}
              onChange={(e) => setAddVariant(e.target.value)}
            >
              {variantChoices.map((v) => (
                <option key={v} value={v}>{v}</option>
              ))}
            </NativeSelect>
            <Button
              size="sm"
              variant="primary"
              disabled={!addOrgId || (flag.holdout_required && flag.status === 'running')}
              loading={assignOrgMut.isPending}
              onClick={() => assignOrgMut.mutate({ targetKey: flag.key, orgId: addOrgId, variant: effectiveVariant })}
            >
              <Plus />
              {f.platAddOrg}
            </Button>
          </div>

          {assigned.length === 0 ? (
            <p className="font-desc text-xs text-description">{f.platNoExplicitOrgs}</p>
          ) : (
            <div className="divide-y divide-border-light rounded-md border border-border-light bg-surface">
              {assigned.map((row) => (
                <div key={row.org_id} className="flex items-center justify-between gap-2 px-3 py-2 text-sm">
                  <div className="min-w-0">
                    <span className="font-medium text-title">{row.org_name || row.org_id}</span>
                    {row.org_slug && <Mono className="ml-1.5 text-xs text-description">{row.org_slug}</Mono>}
                  </div>
                  <div className="flex items-center gap-2">
                    <Chip mono>{row.variant}</Chip>
                    {!(flag.holdout_required && flag.status === 'running') && (
                      <Button
                        size="xs"
                        variant="danger-ghost"
                        disabled={removeOrgMut.isPending}
                        onClick={() => removeOrgMut.mutate({ targetKey: flag.key, orgId: row.org_id })}
                      >
                        {f.platRemoveOrg}
                      </Button>
                    )}
                  </div>
                </div>
              ))}
            </div>
          )}
        </div>

        {/* Org Simulator */}
        <div className="space-y-3 lg:pl-6">
          <div className="text-sm font-medium text-title">{f.platSimTitle}</div>
          <Field label={f.platSimOrg}>
            <NativeSelect inputSize="sm" className="bg-surface" value={simOrgId} onChange={(e) => setSimOrgId(e.target.value)}>
              <option value="">{f.platSelectOrg}</option>
              {orgs.map((o) => (
                <option key={o.id} value={o.id}>
                  {o.name} ({o.slug})
                </option>
              ))}
            </NativeSelect>
          </Field>
          <label className="flex items-center gap-2 text-xs text-title">
            <Checkbox checked={simInternal} onChange={(e) => setSimInternal(e.target.checked)} />
            <span>{f.platSimInternal}</span>
          </label>
          <Button
            size="sm"
            variant="secondary"
            disabled={!simOrgId}
            loading={evalMut.isPending}
            onClick={() => evalMut.mutate()}
          >
            <Play />
            {f.platSimRun}
          </Button>
          {simResult && (
            <div className="flex flex-wrap items-center gap-2 rounded-md border border-border-light bg-surface px-3 py-2 text-xs">
              <Badge tone={simResult.enabled ? 'ok' : 'neutral'}>
                {simResult.enabled ? f.enabledYes : f.enabledNo}
              </Badge>
              <Chip mono>{simResult.variant}</Chip>
              <span className="font-desc text-subtitle">{f.reasonLabels[simResult.reason] ?? simResult.reason}</span>
            </div>
          )}
        </div>
      </div>
    </Panel>
  )
}

function PlatformFlagDialog({
  mode,
  initial,
  saving,
  onClose,
  onSave,
}: {
  mode: 'create' | 'edit'
  initial?: PlatformFeatureFlag
  saving: boolean
  onClose: () => void
  onSave: (body: PlatformFeatureFlagInput) => void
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
  const [allowInternal, setAllowInternal] = React.useState<boolean>(initial?.allow_internal ?? true)
  const [internalAccess, setInternalAccess] = React.useState<boolean>(!!initial?.internal_access)
  const [holdoutRequired, setHoldoutRequired] = React.useState<boolean>(!!initial?.holdout_required)
  const [rotateSalt, setRotateSalt] = React.useState(false)
  const [multiArm, setMultiArm] = React.useState<boolean>(() => !!(initial?.variants && Object.keys(initial.variants).length > 0))
  const [variants, setVariants] = React.useState<{ name: string; weight: string }[]>(() =>
    initial?.variants && Object.keys(initial.variants).length > 0
      ? Object.entries(initial.variants).map(([k, w]) => ({ name: k, weight: String(w) }))
      : [
          { name: 'variant_a', weight: '50' },
          { name: 'variant_b', weight: '50' },
        ],
  )
  const [localError, setLocalError] = React.useState('')

  const submit = (e: React.FormEvent) => {
    e.preventDefault()
    setLocalError('')
    if (mode === 'create' && !key.trim()) {
      setLocalError(`${f.fieldKey} is required`)
      return
    }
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
    }

    const body: PlatformFeatureFlagInput = {
      ...(mode === 'create' ? { key: key.trim() } : {}),
      name: name.trim(),
      description: description.trim(),
      status,
      percentage: clampPct(percentage),
      variants: multiArm ? variantsMap : {},
      ...(!initial?.is_catalog ? { allow_internal: allowInternal } : {}),
      internal_access: allowInternal && !holdoutRequired ? internalAccess : false,
      holdout_required: holdoutRequired,
      ...(mode === 'edit' && rotateSalt ? { rotate_salt: true } : {}),
    }
    onSave(body)
  }

  return (
    <Dialog open onOpenChange={(v) => { if (!v && !saving) onClose() }}>
      <DialogContent
        title={mode === 'create' ? f.platCreateFlag : f.platEditFlag}
        divided
        className="sm:top-[8vh] sm:max-h-[84vh] sm:max-w-xl"
        dismissible={!saving}
        footer={
          <>
            <Button disabled={saving} onClick={onClose}>{t.common.cancel}</Button>
            <Button variant="primary" form="plat-flag-form" type="submit" loading={saving}>
              {f.saveFlag}
            </Button>
          </>
        }
      >
        <form id="plat-flag-form" onSubmit={submit} className="space-y-6">
          {localError && <Callout tone="danger">{localError}</Callout>}

          <div className="space-y-4">
            <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
              <Field label={f.fieldKey} htmlFor="pf-key">
                <Input
                  id="pf-key"
                  inputSize="md"
                  value={key}
                  disabled={mode === 'edit'}
                  placeholder="new-scheduler-v2"
                  autoCapitalize="none"
                  spellCheck={false}
                  onChange={(e) => setKey(e.target.value)}
                />
              </Field>
              <Field label={f.fieldName} htmlFor="pf-name">
                <Input id="pf-name" inputSize="md" value={name} onChange={(e) => setName(e.target.value)} />
              </Field>
            </div>

            <Field label={f.fieldDescription} htmlFor="pf-desc">
              <Input id="pf-desc" inputSize="md" value={description} onChange={(e) => setDescription(e.target.value)} />
            </Field>

            <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
              <Field label={f.fieldStatus} htmlFor="pf-status">
                <NativeSelect
                  id="pf-status"
                  inputSize="md"
                  value={status}
                  onChange={(e) => {
                    const next = e.target.value as FlagStatus
                    setStatus(next)
                    if (next === 'completed') setPercentage(100)
                  }}
                >
                  <option value="off" disabled={lockedRunningHoldout}>{f.statusOff}</option>
                  <option value="running">{f.statusRunning}</option>
                  <option value="completed" disabled={holdoutRequired}>{f.statusCompleted}</option>
                </NativeSelect>
              </Field>

              <Field label={f.fieldPercentage} hint={f.fieldPercentageHint} htmlFor="pf-pct">
                <div className="flex items-center gap-2.5">
                  <input
                    type="range"
                    min={lockedRunningHoldout ? initial?.percentage ?? 0 : 0}
                    max={holdoutRequired ? 99.99 : 100}
                    step={0.01}
                    value={percentage}
                    onChange={(e) => setPercentage(clampPct(Number(e.target.value)))}
                    className="h-2 flex-1 accent-primary"
                  />
                  <Input
                    id="pf-pct"
                    inputSize="md"
                    type="number"
                    min={lockedRunningHoldout ? initial?.percentage ?? 0 : 0}
                    max={holdoutRequired ? 99.99 : 100}
                    step="0.01"
                    value={percentage}
                    onChange={(e) => setPercentage(clampPct(Number(e.target.value)))}
                    className="w-24 font-mono"
                  />
                </div>
              </Field>
            </div>
          </div>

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
                      onChange={(e) => setVariants((prev) => prev.map((it, i) => (i === idx ? { ...it, name: e.target.value } : it)))}
                    />
                    <Input
                      inputSize="sm"
                      type="number"
                      min={1}
                      max={100}
                      value={row.weight}
                      disabled={lockedRunningHoldout}
                      className="w-28 font-mono"
                      onChange={(e) => setVariants((prev) => prev.map((it, i) => (i === idx ? { ...it, weight: e.target.value } : it)))}
                    />
                    {!lockedRunningHoldout && variants.length > 1 && (
                      <Button type="button" size="icon-xs" variant="ghost" onClick={() => setVariants((prev) => prev.filter((_, i) => i !== idx))}>
                        <X />
                      </Button>
                    )}
                  </div>
                ))}
                {!lockedRunningHoldout && (
                  <Button type="button" size="xs" variant="outline" onClick={() => setVariants((prev) => [...prev, { name: `variant_${prev.length + 1}`, weight: '50' }])}>
                    <Plus />
                    {f.addVariant}
                  </Button>
                )}
              </div>
            )}
          </section>

          <section className="divide-y divide-border-light border-t border-border-light pt-1 [&>*:last-child]:pb-0">
            <div className="flex items-start justify-between gap-4 py-4">
              <div className="min-w-0">
                <div className="text-sm font-medium text-title">{f.platAllowInternal}</div>
                <p className="mt-0.5 font-desc text-xs text-description">{f.platAllowInternalHint}</p>
              </div>
              <Switch
                checked={allowInternal}
                disabled={!!initial?.is_catalog}
                onCheckedChange={(checked) => {
                  setAllowInternal(checked)
                  if (!checked) setInternalAccess(false)
                }}
              />
            </div>

            {allowInternal && (
              <div className="flex items-start justify-between gap-4 py-4">
                <div className="min-w-0">
                  <div className="text-sm font-medium text-title">{f.platInternalAccess}</div>
                </div>
                <Switch
                  checked={internalAccess && !holdoutRequired}
                  disabled={holdoutRequired}
                  onCheckedChange={setInternalAccess}
                />
              </div>
            )}

            <div className="flex items-start justify-between gap-4 py-4">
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
                    setInternalAccess(false)
                    if (status === 'completed') setStatus('running')
                    if (percentage >= 100) setPercentage(95)
                  }
                }}
              />
            </div>

            {mode === 'edit' && !lockedRunningHoldout && (
              <div className="flex items-start justify-between gap-4 pt-4">
                <div className="min-w-0">
                  <div className="text-sm font-medium text-title">{f.platRotateSalt}</div>
                  <p className="mt-0.5 font-desc text-xs text-description">{f.platRotateSaltHint}</p>
                </div>
                <Switch checked={rotateSalt} onCheckedChange={setRotateSalt} />
              </div>
            )}
          </section>
        </form>
      </DialogContent>
    </Dialog>
  )
}

function PlatformOrgFlagsManager({
  definedFlags,
  orgs,
  onChanged,
}: {
  definedFlags: PlatformFeatureFlag[]
  orgs: PlatformOrg[]
  onChanged: () => void
}) {
  const t = useT()
  const f = useFeatureFlagsText()
  const qc = useQueryClient()

  const [orgId, setOrgId] = React.useState('')
  const orgIdRef = React.useRef(orgId)
  orgIdRef.current = orgId
  const [explicitMap, setExplicitMap] = React.useState<Record<string, string>>({})
  const [customSlugs, setCustomSlugs] = React.useState<Record<string, string>>({})
  const [newSlug, setNewSlug] = React.useState('')
  const [dirty, setDirty] = React.useState(false)
  const hydratedOrgRef = React.useRef('')

  const definedByKey = React.useMemo(() => {
    const m = new Map<string, PlatformFeatureFlag>()
    for (const fl of definedFlags) m.set(fl.key, fl)
    return m
  }, [definedFlags])

  const orgFlagsQuery = useQuery({
    ...q.platformOrgFeatureFlags(orgId),
    enabled: !!orgId,
  })

  React.useEffect(() => {
    if (!orgFlagsQuery.data || !orgId) return
    // Do not wipe unsaved user edits during background refetches of the same org.
    if (dirty && hydratedOrgRef.current === orgId) return
    const nextDefined: Record<string, string> = {}
    const nextCustom: Record<string, string> = {}
    for (const a of orgFlagsQuery.data.explicit_flags) {
      const def = definedByKey.get(a.key)
      if (def) {
        nextDefined[a.key] = a.variant || defaultVariantFor(def)
      } else {
        nextCustom[a.key] = a.variant || 'treatment'
      }
    }
    hydratedOrgRef.current = orgId
    setExplicitMap(nextDefined)
    setCustomSlugs(nextCustom)
    setDirty(false)
  }, [orgFlagsQuery.data, orgId, definedByKey, dirty])

  const saveMut = useMutation({
    mutationFn: ({ targetOrgId, flags }: { targetOrgId: string; flags: OrgFlagAssignment[] }) =>
      api.updatePlatformOrgFeatureFlags(targetOrgId, { flags }),
    onSuccess: (updated, { targetOrgId }) => {
      qc.setQueryData(qk.platformOrgFeatureFlags(targetOrgId), updated)
      if (orgIdRef.current === targetOrgId) {
        setDirty(false)
      }
      onChanged()
      toast(f.platOrgFlagsSaved)
    },
    onError: (e) => toastError(t, e),
  })

  const addCustomSlug = () => {
    const slug = newSlug.trim()
    if (!slug) return
    const def = definedByKey.get(slug)
    if (def) {
      setExplicitMap((prev) => ({ ...prev, [slug]: prev[slug] ?? defaultVariantFor(def) }))
    } else if (!(slug in customSlugs)) {
      setCustomSlugs((prev) => ({ ...prev, [slug]: 'treatment' }))
    }
    setNewSlug('')
    setDirty(true)
  }

  return (
    <Card>
      <CardHeader className={SEC_HEAD} icon={<Building2 />} title={f.platOrgManagerTitle} description={f.platOrgManagerDesc} />
      <CardBody className={cn(SEC_BODY, 'space-y-4')}>
        <Field label={f.platSelectOrg} htmlFor="plat-org-select" className="max-w-md">
          <NativeSelect
            id="plat-org-select"
            inputSize="md"
            value={orgId}
            onChange={(e) => {
              setOrgId(e.target.value)
              setDirty(false)
            }}
          >
            <option value="">{f.platSelectOrg}</option>
            {orgs.map((o) => (
              <option key={o.id} value={o.id}>
                {o.name} ({o.slug})
              </option>
            ))}
          </NativeSelect>
        </Field>

        {!orgId ? (
          <p className="font-desc text-sm text-description">{f.platSelectOrgHint}</p>
        ) : orgFlagsQuery.isPending ? (
          <SettingsSkeleton variant="list" />
        ) : orgFlagsQuery.isError ? (
          <ErrorState error={orgFlagsQuery.error} onRetry={() => void orgFlagsQuery.refetch()} />
        ) : (
          <div className="space-y-4">
            {/* Effective flags summary */}
            <Panel className="space-y-2">
              <div className="text-xs font-medium text-description">{f.platEffectiveNow}</div>
              {orgFlagsQuery.data.feature_flags.length === 0 ? (
                <div className="font-desc text-xs text-description">{f.platNoEffective}</div>
              ) : (
                <div className="flex flex-wrap gap-1.5">
                  {orgFlagsQuery.data.feature_flags.map((k) => {
                    const eff = orgFlagsQuery.data.effective_flags[k]
                    return (
                      <Badge key={k} tone="ok">
                        <Mono className="text-xs">{k}</Mono>
                        {eff && eff.variant && eff.variant !== 'treatment' ? `:${eff.variant}` : ''}
                      </Badge>
                    )
                  })}
                </div>
              )}
            </Panel>

            {/* Defined platform flags */}
            <div className="space-y-2">
              <div className="text-sm font-medium text-title">{f.platDefinedFlags}</div>
              <div className="divide-y divide-border-light rounded-lg border border-border-light bg-surface">
                {definedFlags.map((fl) => {
                  const checked = fl.key in explicitMap
                  const variantChoices = variantChoicesFor(fl)
                  const lockedHoldout = fl.holdout_required && fl.status === 'running'
                  return (
                    <div key={fl.key} className="flex flex-wrap items-center justify-between gap-2 px-3 py-2.5">
                      <label className="flex min-w-0 flex-1 items-center gap-2.5">
                        <Checkbox
                          checked={checked}
                          disabled={lockedHoldout}
                          onChange={(e) => {
                            const on = e.target.checked
                            setExplicitMap((prev) => {
                              const next = { ...prev }
                              if (on) next[fl.key] = defaultVariantFor(fl)
                              else delete next[fl.key]
                              return next
                            })
                            setDirty(true)
                          }}
                        />
                        <div className="min-w-0">
                          <div className="flex flex-wrap items-center gap-1.5">
                            <Mono className="text-sm font-medium text-title">{fl.key}</Mono>
                            {fl.name && <span className="font-desc text-xs text-description">{fl.name}</span>}
                          </div>
                        </div>
                      </label>
                      {checked && (
                        <NativeSelect
                          inputSize="sm"
                          className="w-36"
                          disabled={lockedHoldout}
                          value={explicitMap[fl.key]}
                          onChange={(e) => {
                            setExplicitMap((prev) => ({ ...prev, [fl.key]: e.target.value }))
                            setDirty(true)
                          }}
                        >
                          {variantChoices.map((vn) => (
                            <option key={vn} value={vn}>{vn}</option>
                          ))}
                        </NativeSelect>
                      )}
                    </div>
                  )
                })}
              </div>
            </div>

            {/* Custom backend slugs */}
            <div className="space-y-2">
              <div className="text-sm font-medium text-title">{f.platCustomSlugs}</div>
              <div className="flex flex-wrap items-center gap-2">
                <Input
                  inputSize="sm"
                  value={newSlug}
                  placeholder={f.platCustomSlugPlaceholder}
                  className="max-w-xs font-mono"
                  onChange={(e) => setNewSlug(e.target.value)}
                  onKeyDown={(e) => {
                    if (e.key === 'Enter') {
                      e.preventDefault()
                      addCustomSlug()
                    }
                  }}
                />
                <Button type="button" size="sm" variant="outline" disabled={!newSlug.trim()} onClick={addCustomSlug}>
                  <Plus />
                  {f.platAddSlug}
                </Button>
              </div>
              {Object.keys(customSlugs).length === 0 ? (
                <p className="font-desc text-xs text-description">{f.platNoCustomSlugs}</p>
              ) : (
                <div className="flex flex-wrap gap-1.5">
                  {Object.entries(customSlugs).map(([slug, variant]) => (
                    <Chip key={slug} mono>
                      {variant && variant !== 'treatment' ? `${slug}:${variant}` : slug}
                      <button
                        type="button"
                        className="ml-0.5 text-description hover:text-title"
                        onClick={() => {
                          setCustomSlugs((prev) => {
                            const next = { ...prev }
                            delete next[slug]
                            return next
                          })
                          setDirty(true)
                        }}
                      >
                        <X className="size-3" />
                      </button>
                    </Chip>
                  ))}
                </div>
              )}
            </div>
          </div>
        )}
      </CardBody>
      {orgId && (
        <CardFooter className={SEC_FOOT}>
          <Button
            variant="primary"
            size="sm"
            disabled={!dirty}
            loading={saveMut.isPending}
            onClick={() =>
              saveMut.mutate({
                targetOrgId: orgId,
                flags: [
                  ...Object.entries(explicitMap).map(([key, variant]) => ({ key, variant })),
                  ...Object.entries(customSlugs).map(([key, variant]) => ({ key, variant })),
                ],
              })
            }
          >
            {f.platSaveOrgFlags}
          </Button>
        </CardFooter>
      )}
    </Card>
  )
}

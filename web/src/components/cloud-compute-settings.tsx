import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  CheckCircle2,
  Cloud,
  Cpu,
  Layers,
  PauseCircle,
  PenLine,
  Play,
  PlayCircle,
  Plus,
  RefreshCw,
  Server,
  ShieldAlert,
  Shuffle,
  Trash2,
  Zap,
} from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import {
  CLOUD_PROVIDER_KINDS,
  CLOUD_PROVIDER_META,
  defaultBillingForProvider,
  defaultReuseForPool,
  formatHourlyCost,
  machineStatusTone,
} from '@/lib/cloud-compute'
import type {
  BillingUnit,
  BootstrapMode,
  CloudProvider,
  CloudProviderInput,
  CloudProviderKind,
  CloudProviderPatch,
  MachineInstance,
  MachinePool,
  MachinePoolInput,
  ReusePolicy,
} from '@/lib/types'
import { fmtDateTime, relTime, useLang, useT } from '@/i18n'
import { useCloudComputeText } from '@/i18n/cloud-compute'
import { toastError } from '@/components/toast-error'
import { ErrorState, Mono } from '@/components/common'
import { ConfirmDialog } from '@/components/confirm'
import { Badge, StatusPill } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardHeader } from '@/components/ui/card'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Checkbox, Field, Input, NativeSelect, Textarea } from '@/components/ui/input'
import { Callout, EmptyState, Skeleton, toast } from '@/components/ui/feedback'
import { Switch } from '@/components/ui/menu'
import { SEC_BODY, SEC_HEAD } from '@/components/project-settings'

export function CloudKillSwitchBanner({ org }: { org: string }) {
  const ct = useCloudComputeText()
  const ks = useQuery(q.cloudKillSwitch())
  if (!ks.data?.paused) return null
  return (
    <Callout
      tone="danger"
      title={ct.platform.killSwitch.pausedBadge}
      action={
        <Link
          to="/o/$org/settings/cloud"
          params={{ org }}
          search={{ section: 'killSwitch' }}
          className="text-sm font-medium text-title underline decoration-border underline-offset-4 hover:decoration-current"
        >
          {ct.platform.killSwitch.pausedBannerLink}
        </Link>
      }
    >
      {ct.platform.killSwitch.pausedBanner}
      {ks.data.reason ? ` (${ks.data.reason})` : ''}
    </Callout>
  )
}

export function CloudKillSwitchCard() {
  const t = useT()
  const ct = useCloudComputeText()
  const lang = useLang()
  const qc = useQueryClient()
  const ks = useQuery(q.cloudKillSwitch())
  const [reason, setReason] = React.useState('')
  const [confirmTerminate, setConfirmTerminate] = React.useState(false)

  React.useEffect(() => {
    if (ks.data) setReason(ks.data.reason ?? '')
  }, [ks.data])

  const update = useMutation({
    mutationFn: (body: { paused: boolean; reason?: string; terminate_all?: boolean }) => api.putCloudKillSwitch(body),
    onSuccess: (res, vars) => {
      qc.setQueryData(qk.cloudKillSwitch, res.kill_switch)
      void qc.invalidateQueries({ queryKey: ['platform', 'machines'] })
      setConfirmTerminate(false)
      if (vars.terminate_all) {
        toast(ct.platform.killSwitch.terminated(res.terminated_machines))
      } else {
        toast(res.kill_switch.paused ? ct.platform.killSwitch.savedPaused : ct.platform.killSwitch.savedResumed)
      }
    },
    onError: (e) => {
      setConfirmTerminate(false)
      toastError(t, e)
    },
  })

  if (ks.isPending) {
    return (
      <Card>
        <CardHeader className={SEC_HEAD} icon={<ShieldAlert />} title={ct.platform.killSwitch.title} />
        <CardBody className={SEC_BODY}><Skeleton className="h-14 w-full" /></CardBody>
      </Card>
    )
  }
  if (ks.isError) return <ErrorState error={ks.error} onRetry={() => void ks.refetch()} />

  const paused = !!ks.data?.paused

  return (
    <Card data-testid="cloud-kill-switch">
      <CardHeader
        className={SEC_HEAD}
        icon={<ShieldAlert />}
        title={ct.platform.killSwitch.title}
        description={ct.platform.killSwitch.description}
        actions={
          <StatusPill tone={paused ? 'failed' : 'live'}>
            {paused ? ct.platform.killSwitch.pausedBadge : ct.platform.killSwitch.activeBadge}
          </StatusPill>
        }
      />
      <CardBody className={`${SEC_BODY} flex flex-col gap-4`}>
        <div className="flex flex-col gap-3 rounded-lg border border-border-light bg-fill-weak p-4 sm:flex-row sm:items-end">
          <Field label={ct.platform.killSwitch.reasonLabel} htmlFor="ks-reason" className="flex-1">
            <Input
              id="ks-reason"
              inputSize="md"
              value={reason}
              onChange={(e) => setReason(e.target.value)}
              placeholder={ct.platform.killSwitch.reasonPlaceholder}
            />
          </Field>
          <div className="flex flex-wrap gap-2">
            {paused ? (
              <Button
                variant="primary"
                size="md"
                loading={update.isPending}
                onClick={() => update.mutate({ paused: false, reason: '' })}
              >
                <PlayCircle />
                {ct.platform.killSwitch.resumeBtn}
              </Button>
            ) : (
              <Button
                variant="secondary"
                size="md"
                loading={update.isPending}
                onClick={() => update.mutate({ paused: true, reason: reason.trim() })}
              >
                <PauseCircle />
                {ct.platform.killSwitch.pauseBtn}
              </Button>
            )}
            <Button
              variant="danger-ghost"
              size="md"
              disabled={update.isPending}
              onClick={() => setConfirmTerminate(true)}
            >
              <Trash2 />
              {ct.platform.killSwitch.terminateBtn}
            </Button>
          </div>
        </div>
        {ks.data?.updated_at && (
          <p className="font-desc text-xs text-description">
            {fmtDateTime(lang, ks.data.updated_at)}
            {ks.data.reason ? ` · ${ks.data.reason}` : ''}
          </p>
        )}
      </CardBody>

      <ConfirmDialog
        open={confirmTerminate}
        onOpenChange={setConfirmTerminate}
        title={ct.platform.killSwitch.terminateTitle}
        body={ct.platform.killSwitch.terminateBody}
        danger
        confirmLabel={ct.platform.killSwitch.terminateBtn}
        loading={update.isPending}
        onConfirm={() => update.mutate({ paused: true, reason: reason.trim() || 'emergency terminate_all', terminate_all: true })}
      />
    </Card>
  )
}

export function CloudProvidersCard() {
  const t = useT()
  const ct = useCloudComputeText()
  const lang = useLang()
  const qc = useQueryClient()
  const providers = useQuery(q.cloudProviders())
  const [dialogOpen, setDialogOpen] = React.useState(false)
  const [editing, setEditing] = React.useState<CloudProvider | null>(null)
  const [deleting, setDeleting] = React.useState<CloudProvider | null>(null)
  const [validatingId, setValidatingId] = React.useState<string | null>(null)

  const validate = useMutation({
    mutationFn: (id: string) => api.validateCloudProvider(id),
    onMutate: (id) => setValidatingId(id),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: qk.cloudProviders })
      toast(ct.platform.providers.validated)
    },
    onError: (e) => {
      void qc.invalidateQueries({ queryKey: qk.cloudProviders })
      toastError(t, e)
    },
    onSettled: () => setValidatingId(null),
  })

  const del = useMutation({
    mutationFn: (id: string) => api.deleteCloudProvider(id),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: qk.cloudProviders })
      toast(ct.platform.providers.deleted)
      setDeleting(null)
    },
    onError: (e) => {
      setDeleting(null)
      toastError(t, e)
    },
  })

  const list = providers.data ?? []

  return (
    <Card data-testid="cloud-providers-card">
      <CardHeader
        className={SEC_HEAD}
        icon={<Cloud />}
        title={ct.platform.providers.title}
        description={ct.platform.providers.description}
        actions={
          <Button
            size="sm"
            variant="primary"
            onClick={() => {
              setEditing(null)
              setDialogOpen(true)
            }}
          >
            <Plus />
            {ct.platform.providers.add}
          </Button>
        }
      />
      <CardBody className={SEC_BODY}>
        {providers.isPending ? (
          <Skeleton className="h-24 w-full" />
        ) : providers.isError ? (
          <ErrorState error={providers.error} onRetry={() => void providers.refetch()} />
        ) : list.length === 0 ? (
          <EmptyState
            icon={Cloud}
            title={ct.platform.providers.emptyTitle}
            body={ct.platform.providers.emptyBody}
            action={
              <Button
                variant="primary"
                size="sm"
                onClick={() => {
                  setEditing(null)
                  setDialogOpen(true)
                }}
              >
                <Plus />
                {ct.platform.providers.add}
              </Button>
            }
          />
        ) : (
          <div className="flex flex-col divide-y divide-border-light rounded-lg border border-border-light">
            {list.map((p) => {
              const meta = CLOUD_PROVIDER_META[p.kind]
              return (
                <div key={p.id} className="flex flex-col gap-3 p-4 sm:flex-row sm:items-center sm:justify-between">
                  <div className="min-w-0 flex-1 space-y-1">
                    <div className="flex flex-wrap items-center gap-2">
                      <span className="font-medium text-title">{p.name}</span>
                      <Badge tone="accent">{meta?.label ?? p.kind}</Badge>
                      <Badge tone={p.enabled ? 'ok' : 'neutral'}>
                        {p.enabled ? ct.platform.providers.activeBadge : ct.platform.providers.disabledBadge}
                      </Badge>
                      {p.credentials_last4 && (
                        <Mono className="text-xs text-description">••••{p.credentials_last4}</Mono>
                      )}
                    </div>
                    <p className="font-desc text-xs text-description">
                      {ct.platform.providers.maxInstances}: {p.max_instances} · {ct.platform.providers.maxCreatesPerHour}: {p.max_creates_per_hour} · {ct.platform.providers.lastValidated}:{' '}
                      {p.last_validated_at ? relTime(lang, p.last_validated_at) : ct.platform.providers.neverValidated}
                    </p>
                    {p.last_error && (
                      <p className="font-mono text-xs text-danger-fg [overflow-wrap:anywhere]">{p.last_error}</p>
                    )}
                  </div>
                  <div className="flex shrink-0 flex-wrap items-center gap-1.5">
                    <Button
                      size="sm"
                      variant="outline"
                      loading={validatingId === p.id}
                      onClick={() => validate.mutate(p.id)}
                    >
                      <CheckCircle2 />
                      {validatingId === p.id ? ct.platform.providers.validating : ct.platform.providers.validate}
                    </Button>
                    <Button
                      size="icon-sm"
                      variant="ghost"
                      aria-label={`${ct.platform.providers.edit} ${p.name}`}
                      onClick={() => {
                        setEditing(p)
                        setDialogOpen(true)
                      }}
                    >
                      <PenLine />
                    </Button>
                    <Button
                      size="icon-sm"
                      variant="danger-ghost"
                      aria-label={`${t.common.remove} ${p.name}`}
                      onClick={() => setDeleting(p)}
                    >
                      <Trash2 />
                    </Button>
                  </div>
                </div>
              )
            })}
          </div>
        )}
      </CardBody>

      <CloudProviderDialog
        open={dialogOpen}
        provider={editing}
        onOpenChange={(open) => {
          setDialogOpen(open)
          if (!open) setEditing(null)
        }}
      />

      <ConfirmDialog
        open={!!deleting}
        onOpenChange={(o) => !o && setDeleting(null)}
        title={deleting ? ct.platform.providers.deleteTitle(deleting.name) : ''}
        body={ct.platform.providers.deleteBody}
        danger
        confirmLabel={t.common.remove}
        loading={del.isPending}
        onConfirm={() => deleting && del.mutate(deleting.id)}
      />
    </Card>
  )
}

function CloudProviderDialog({
  open,
  provider,
  onOpenChange,
}: {
  open: boolean
  provider: CloudProvider | null
  onOpenChange: (open: boolean) => void
}) {
  const t = useT()
  const ct = useCloudComputeText()
  const qc = useQueryClient()
  const isEdit = !!provider

  const [name, setName] = React.useState('')
  const [kind, setKind] = React.useState<CloudProviderKind>('gcp')
  const [credentials, setCredentials] = React.useState('')
  const [configJson, setConfigJson] = React.useState('')
  const [maxInstances, setMaxInstances] = React.useState('10')
  const [maxCreatesPerHour, setMaxCreatesPerHour] = React.useState('30')
  const [enabled, setEnabled] = React.useState(true)

  React.useEffect(() => {
    if (!open) return
    if (provider) {
      setName(provider.name)
      setKind(provider.kind)
      setCredentials('')
      setConfigJson(provider.config_json ?? '')
      setMaxInstances(String(provider.max_instances || 10))
      setMaxCreatesPerHour(String(provider.max_creates_per_hour || 30))
      setEnabled(provider.enabled)
    } else {
      setName('')
      setKind('gcp')
      setCredentials('')
      setConfigJson('')
      setMaxInstances('10')
      setMaxCreatesPerHour('30')
      setEnabled(true)
    }
  }, [open, provider])

  const save = useMutation({
    mutationFn: () => {
      const mi = Math.max(1, Number(maxInstances) || 10)
      const mc = Math.max(1, Number(maxCreatesPerHour) || 30)
      if (isEdit && provider) {
        const patch: CloudProviderPatch = {
          name: name.trim(),
          config_json: configJson.trim(),
          max_instances: mi,
          max_creates_per_hour: mc,
          enabled,
          ...(credentials.trim() ? { credentials: credentials.trim() } : {}),
        }
        return api.updateCloudProvider(provider.id, patch)
      }
      const input: CloudProviderInput = {
        name: name.trim(),
        kind,
        credentials: credentials.trim(),
        config_json: configJson.trim() || undefined,
        max_instances: mi,
        max_creates_per_hour: mc,
        enabled,
      }
      return api.createCloudProvider(input)
    },
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: qk.cloudProviders })
      toast(isEdit ? ct.platform.providers.updated : ct.platform.providers.created)
      onOpenChange(false)
    },
    onError: (e) => toastError(t, e),
  })

  const meta = CLOUD_PROVIDER_META[kind]
  const canSubmit = !!name.trim() && (isEdit || !!credentials.trim())

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        title={isEdit ? `${ct.platform.providers.edit} · ${provider?.name}` : ct.platform.providers.add}
        className="sm:max-w-xl"
        footer={
          <>
            <Button onClick={() => onOpenChange(false)}>{t.common.cancel}</Button>
            <Button variant="primary" disabled={!canSubmit} loading={save.isPending} onClick={() => save.mutate()}>
              {t.common.save}
            </Button>
          </>
        }
      >
        <div className="flex flex-col gap-4">
          <div className="grid gap-4 sm:grid-cols-2">
            <Field label={ct.platform.providers.nameLabel} htmlFor="cp-name">
              <Input
                id="cp-name"
                value={name}
                onChange={(e) => setName(e.target.value)}
                placeholder={ct.platform.providers.namePlaceholder}
              />
            </Field>
            <Field label={ct.platform.providers.kindLabel} htmlFor="cp-kind">
              <NativeSelect
                id="cp-kind"
                value={kind}
                disabled={isEdit}
                onChange={(e) => setKind(e.target.value as CloudProviderKind)}
              >
                {CLOUD_PROVIDER_KINDS.map((k) => (
                  <option key={k} value={k}>
                    {CLOUD_PROVIDER_META[k].label}
                  </option>
                ))}
              </NativeSelect>
            </Field>
          </div>

          <Field
            label={ct.platform.providers.credentialsLabel}
            htmlFor="cp-creds"
            hint={isEdit ? ct.platform.providers.credentialsEditHint : undefined}
          >
            <Textarea
              id="cp-creds"
              className="min-h-24 font-mono text-xs"
              value={credentials}
              onChange={(e) => setCredentials(e.target.value)}
              placeholder={meta.credentialsPlaceholder}
              spellCheck={false}
            />
          </Field>

          <Field label={ct.platform.providers.configLabel} htmlFor="cp-config">
            <Textarea
              id="cp-config"
              className="min-h-20 font-mono text-xs"
              value={configJson}
              onChange={(e) => setConfigJson(e.target.value)}
              placeholder={meta.configPlaceholder}
              spellCheck={false}
            />
          </Field>

          <div className="grid gap-4 sm:grid-cols-2">
            <Field label={ct.platform.providers.maxInstances} htmlFor="cp-max-inst">
              <Input
                id="cp-max-inst"
                type="number"
                min={1}
                max={500}
                value={maxInstances}
                onChange={(e) => setMaxInstances(e.target.value)}
              />
            </Field>
            <Field label={ct.platform.providers.maxCreatesPerHour} htmlFor="cp-max-cph">
              <Input
                id="cp-max-cph"
                type="number"
                min={1}
                max={500}
                value={maxCreatesPerHour}
                onChange={(e) => setMaxCreatesPerHour(e.target.value)}
              />
            </Field>
          </div>

          <label className="flex items-center justify-between gap-4 rounded-lg bg-fill-weak px-3.5 py-2.5">
            <span className="text-sm font-medium text-title">{ct.platform.providers.enabledLabel}</span>
            <Switch checked={enabled} onCheckedChange={setEnabled} aria-label={ct.platform.providers.enabledLabel} />
          </label>
        </div>
      </DialogContent>
    </Dialog>
  )
}

export function MachinePoolsCard() {
  const t = useT()
  const ct = useCloudComputeText()
  const qc = useQueryClient()
  const providers = useQuery(q.cloudProviders())
  const pools = useQuery(q.machinePools())
  const [dialogOpen, setDialogOpen] = React.useState(false)
  const [editing, setEditing] = React.useState<MachinePool | null>(null)
  const [deleting, setDeleting] = React.useState<MachinePool | null>(null)
  const [provisioningId, setProvisioningId] = React.useState<string | null>(null)

  const providerMap = React.useMemo(
    () => new Map((providers.data ?? []).map((p) => [p.id, p])),
    [providers.data],
  )

  const provision = useMutation({
    mutationFn: (poolId: string) => api.provisionMachine(poolId),
    onMutate: (poolId) => setProvisioningId(poolId),
    onSuccess: (m) => {
      void qc.invalidateQueries({ queryKey: ['platform', 'machines'] })
      toast(ct.platform.pools.provisioned(m.name))
    },
    onError: (e) => toastError(t, e),
    onSettled: () => setProvisioningId(null),
  })

  const del = useMutation({
    mutationFn: (id: string) => api.deleteMachinePool(id),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: qk.machinePools })
      toast(ct.platform.pools.deleted)
      setDeleting(null)
    },
    onError: (e) => {
      setDeleting(null)
      toastError(t, e)
    },
  })

  const poolList = pools.data ?? []
  const hasProviders = (providers.data?.length ?? 0) > 0

  return (
    <Card data-testid="machine-pools-card">
      <CardHeader
        className={SEC_HEAD}
        icon={<Layers />}
        title={ct.platform.pools.title}
        description={ct.platform.pools.description}
        actions={
          <Button
            size="sm"
            variant="primary"
            disabled={!hasProviders}
            onClick={() => {
              setEditing(null)
              setDialogOpen(true)
            }}
          >
            <Plus />
            {ct.platform.pools.add}
          </Button>
        }
      />
      <CardBody className={SEC_BODY}>
        {pools.isPending ? (
          <Skeleton className="h-24 w-full" />
        ) : pools.isError ? (
          <ErrorState error={pools.error} onRetry={() => void pools.refetch()} />
        ) : poolList.length === 0 ? (
          <EmptyState
            icon={Layers}
            title={ct.platform.pools.emptyTitle}
            body={hasProviders ? ct.platform.pools.emptyBody : ct.platform.pools.needProviderHint}
            action={
              hasProviders ? (
                <Button
                  size="sm"
                  variant="primary"
                  onClick={() => {
                    setEditing(null)
                    setDialogOpen(true)
                  }}
                >
                  <Plus />
                  {ct.platform.pools.add}
                </Button>
              ) : undefined
            }
          />
        ) : (
          <div className="flex flex-col divide-y divide-border-light rounded-lg border border-border-light">
            {poolList.map((pool) => {
              const prov = providerMap.get(pool.provider_id)
              const roleTags = pool.bootstrap_mode === 'berth_node'
                ? [
                    pool.roles.builder && 'builder',
                    pool.roles.worker && 'worker',
                    pool.roles.runner && 'runner',
                    pool.roles.sandbox && 'sandbox',
                  ].filter(Boolean) as string[]
                : ['standalone_runner']
              return (
                <div key={pool.id} className="flex flex-col gap-3 p-4 sm:flex-row sm:items-center sm:justify-between">
                  <div className="min-w-0 flex-1 space-y-1.5">
                    <div className="flex flex-wrap items-center gap-1.5">
                      <span className="font-medium text-title">{pool.name}</span>
                      <Badge tone="accent">{prov ? `${prov.name} (${prov.kind})` : pool.provider_id}</Badge>
                      <Badge tone="outline">{ct.platform.pools.tierBadge(pool.cost_tier)}</Badge>
                      {pool.spot && (
                        <Badge tone="ok">
                          <Zap />
                          {ct.platform.pools.spotBadge}
                        </Badge>
                      )}
                      {pool.reuse_policy === 'same_org_hourly' && <Badge tone="progress">same_org_hourly</Badge>}
                      {!pool.enabled && <Badge tone="neutral">{ct.platform.providers.disabledBadge}</Badge>}
                    </div>
                    <div className="flex flex-wrap items-center gap-x-3 gap-y-1 font-desc text-xs text-description">
                      <Mono>{pool.region}</Mono>
                      <Mono>{pool.instance_type}</Mono>
                      <Mono>{pool.arch}</Mono>
                      <span>{pool.billing_unit === 'hour' ? 'hourly' : 'per-sec'}</span>
                      <span>{formatHourlyCost(pool.hourly_cost_cents)}</span>
                      <span>min {pool.min_instances} / max {pool.max_instances}</span>
                      <span>TTL {pool.idle_ttl_seconds}s</span>
                    </div>
                    <div className="flex flex-wrap items-center gap-1">
                      {roleTags.map((r) => (
                        <Badge key={r} tone="neutral" className="font-mono text-[11px]">
                          {r}
                        </Badge>
                      ))}
                      {pool.image_ref && (
                        <Mono className="truncate text-[11px] text-description">img: {pool.image_ref}</Mono>
                      )}
                    </div>
                  </div>
                  <div className="flex shrink-0 flex-wrap items-center gap-1.5">
                    <Button
                      size="sm"
                      variant="outline"
                      disabled={!pool.enabled}
                      loading={provisioningId === pool.id}
                      onClick={() => provision.mutate(pool.id)}
                    >
                      <Play />
                      {provisioningId === pool.id ? ct.platform.pools.provisioning : ct.platform.pools.provision}
                    </Button>
                    <Button
                      size="icon-sm"
                      variant="ghost"
                      aria-label={`${ct.platform.pools.edit} ${pool.name}`}
                      onClick={() => {
                        setEditing(pool)
                        setDialogOpen(true)
                      }}
                    >
                      <PenLine />
                    </Button>
                    <Button
                      size="icon-sm"
                      variant="danger-ghost"
                      aria-label={`${t.common.remove} ${pool.name}`}
                      onClick={() => setDeleting(pool)}
                    >
                      <Trash2 />
                    </Button>
                  </div>
                </div>
              )
            })}
          </div>
        )}
      </CardBody>

      <MachinePoolDialog
        open={dialogOpen}
        pool={editing}
        providers={providers.data ?? []}
        onOpenChange={(open) => {
          setDialogOpen(open)
          if (!open) setEditing(null)
        }}
      />

      <ConfirmDialog
        open={!!deleting}
        onOpenChange={(o) => !o && setDeleting(null)}
        title={deleting ? ct.platform.pools.deleteTitle(deleting.name) : ''}
        body={ct.platform.pools.deleteBody}
        danger
        confirmLabel={t.common.remove}
        loading={del.isPending}
        onConfirm={() => deleting && del.mutate(deleting.id)}
      />
    </Card>
  )
}

function MachinePoolDialog({
  open,
  pool,
  providers,
  onOpenChange,
}: {
  open: boolean
  pool: MachinePool | null
  providers: CloudProvider[]
  onOpenChange: (open: boolean) => void
}) {
  const t = useT()
  const ct = useCloudComputeText()
  const qc = useQueryClient()
  const isEdit = !!pool

  const [name, setName] = React.useState('')
  const [providerId, setProviderId] = React.useState('')
  const [bootstrapMode, setBootstrapMode] = React.useState<BootstrapMode>('berth_node')
  const [roleBuilder, setRoleBuilder] = React.useState(true)
  const [roleWorker, setRoleWorker] = React.useState(false)
  const [roleRunner, setRoleRunner] = React.useState(true)
  const [roleSandbox, setRoleSandbox] = React.useState(false)
  const [region, setRegion] = React.useState('')
  const [arch, setArch] = React.useState<'amd64' | 'arm64'>('amd64')
  const [instanceType, setInstanceType] = React.useState('')
  const [imageRef, setImageRef] = React.useState('')
  const [spot, setSpot] = React.useState(true)
  const [billingUnit, setBillingUnit] = React.useState<BillingUnit>('second')
  const [reusePolicy, setReusePolicy] = React.useState<ReusePolicy>('ephemeral_vm')
  const [costTier, setCostTier] = React.useState('50')
  const [hourlyCost, setHourlyCost] = React.useState('5')
  const [minInst, setMinInst] = React.useState('0')
  const [maxInst, setMaxInst] = React.useState('5')
  const [idleTtl, setIdleTtl] = React.useState('600')
  const [maxLifetime, setMaxLifetime] = React.useState('14400')
  const [providerConfigJson, setProviderConfigJson] = React.useState('')
  const [enabled, setEnabled] = React.useState(true)
  const [catalogEnabled, setCatalogEnabled] = React.useState(false)

  const regionsQuery = useQuery({
    queryKey: ['platform', 'cloud-providers', providerId, 'regions'],
    queryFn: () => api.cloudProviderRegions(providerId),
    enabled: open && catalogEnabled && !!providerId,
    retry: false,
    staleTime: 5 * 60_000,
  })
  const typesQuery = useQuery({
    queryKey: ['platform', 'cloud-providers', providerId, 'instance-types', region],
    queryFn: () => api.cloudProviderInstanceTypes(providerId, region.trim() || undefined),
    enabled: open && catalogEnabled && !!providerId,
    retry: false,
    staleTime: 5 * 60_000,
  })

  React.useEffect(() => {
    if (!open) setCatalogEnabled(false)
  }, [open])

  const providersRef = React.useRef(providers)
  providersRef.current = providers

  const applyProviderDefaults = React.useCallback((pid: string, mode: BootstrapMode) => {
    const prov = providersRef.current.find((p) => p.id === pid)
    if (!prov) return
    const meta = CLOUD_PROVIDER_META[prov.kind]
    const bill = defaultBillingForProvider(prov.kind)
    setBillingUnit(bill)
    setRegion(meta.defaultRegion)
    setInstanceType(meta.defaultInstanceType)
    setSpot(meta.supportsSpot)
    setReusePolicy(defaultReuseForPool(mode, bill))
    setCostTier(meta.supportsSpot ? '50' : '100')
  }, [])

  React.useEffect(() => {
    if (!open) return
    if (pool) {
      setName(pool.name)
      setProviderId(pool.provider_id)
      setBootstrapMode(pool.bootstrap_mode)
      setRoleBuilder(!!pool.roles.builder)
      setRoleWorker(!!pool.roles.worker)
      setRoleRunner(!!pool.roles.runner)
      setRoleSandbox(!!pool.roles.sandbox)
      setRegion(pool.region)
      setArch(pool.arch || 'amd64')
      setInstanceType(pool.instance_type)
      setImageRef(pool.image_ref ?? '')
      setSpot(!!pool.spot)
      setBillingUnit(pool.billing_unit || 'second')
      setReusePolicy(pool.reuse_policy || 'ephemeral_vm')
      setCostTier(String(pool.cost_tier ?? 50))
      setHourlyCost(String(pool.hourly_cost_cents ?? 0))
      setMinInst(String(pool.min_instances ?? 0))
      setMaxInst(String(pool.max_instances ?? 5))
      setIdleTtl(String(pool.idle_ttl_seconds ?? 600))
      setMaxLifetime(String(pool.max_lifetime_seconds ?? 14400))
      setProviderConfigJson(pool.provider_config_json ?? '')
      setEnabled(pool.enabled)
    } else {
      const firstId = providersRef.current[0]?.id ?? ''
      setName('')
      setProviderId(firstId)
      setBootstrapMode('berth_node')
      setRoleBuilder(true)
      setRoleWorker(false)
      setRoleRunner(true)
      setRoleSandbox(false)
      setArch('amd64')
      setImageRef('')
      setHourlyCost('5')
      setMinInst('0')
      setMaxInst('5')
      setIdleTtl('600')
      setMaxLifetime('14400')
      setProviderConfigJson('')
      setEnabled(true)
      if (firstId) applyProviderDefaults(firstId, 'berth_node')
    }
    // Only initialize when the dialog opens or switches target pool, never on background refetches.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, pool?.id])

  const save = useMutation({
    mutationFn: () => {
      const payload: MachinePoolInput = {
        name: name.trim(),
        provider_id: providerId,
        bootstrap_mode: bootstrapMode,
        roles: bootstrapMode === 'berth_node'
          ? { builder: roleBuilder, worker: roleWorker, runner: roleRunner, sandbox: roleSandbox }
          : { builder: false, worker: false, runner: true, sandbox: false },
        region: region.trim(),
        arch,
        instance_type: instanceType.trim(),
        image_ref: isEdit ? imageRef.trim() : (imageRef.trim() || undefined),
        spot,
        billing_unit: billingUnit,
        reuse_policy: bootstrapMode === 'standalone_runner' ? reusePolicy : 'ephemeral_vm',
        cost_tier: Math.max(0, Math.min(1000, Number(costTier) || 0)),
        hourly_cost_cents: Math.max(0, Number(hourlyCost) || 0),
        min_instances: bootstrapMode === 'standalone_runner' ? 0 : Math.max(0, Number(minInst) || 0),
        max_instances: Math.max(1, Number(maxInst) || 5),
        idle_ttl_seconds: Math.max(60, Number(idleTtl) || 600),
        max_lifetime_seconds: Math.max(300, Number(maxLifetime) || 14400),
        provider_config_json: isEdit ? providerConfigJson.trim() : (providerConfigJson.trim() || undefined),
        enabled,
      }
      if (isEdit && pool) return api.updateMachinePool(pool.id, payload)
      return api.createMachinePool(payload)
    },
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: qk.machinePools })
      toast(isEdit ? ct.platform.pools.updated : ct.platform.pools.created)
      onOpenChange(false)
    },
    onError: (e) => toastError(t, e),
  })

  const canSubmit = !!name.trim() && !!providerId && !!region.trim() && !!instanceType.trim()

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        title={isEdit ? `${ct.platform.pools.edit} · ${pool?.name}` : ct.platform.pools.add}
        className="sm:max-w-2xl"
        footer={
          <>
            <Button onClick={() => onOpenChange(false)}>{t.common.cancel}</Button>
            <Button variant="primary" disabled={!canSubmit} loading={save.isPending} onClick={() => save.mutate()}>
              {t.common.save}
            </Button>
          </>
        }
      >
        <div className="flex flex-col gap-4">
          <div className="grid gap-4 sm:grid-cols-2">
            <Field label={ct.platform.pools.nameLabel} htmlFor="mp-name">
              <Input
                id="mp-name"
                value={name}
                onChange={(e) => setName(e.target.value)}
                placeholder={ct.platform.pools.namePlaceholder}
              />
            </Field>
            <Field label={ct.platform.pools.providerLabel} htmlFor="mp-prov">
              <NativeSelect
                id="mp-prov"
                value={providerId}
                disabled={isEdit}
                onChange={(e) => {
                  const next = e.target.value
                  setProviderId(next)
                  if (!isEdit) applyProviderDefaults(next, bootstrapMode)
                }}
              >
                {providers.map((p) => (
                  <option key={p.id} value={p.id}>
                    {p.name} ({CLOUD_PROVIDER_META[p.kind]?.label ?? p.kind})
                  </option>
                ))}
              </NativeSelect>
            </Field>
          </div>

          <Field label={ct.platform.pools.bootstrapModeLabel} htmlFor="mp-mode">
            <NativeSelect
              id="mp-mode"
              value={bootstrapMode}
              onChange={(e) => {
                const next = e.target.value as BootstrapMode
                setBootstrapMode(next)
                setReusePolicy(defaultReuseForPool(next, billingUnit))
              }}
            >
              <option value="berth_node">{ct.platform.pools.modeBerthNode}</option>
              <option value="standalone_runner">{ct.platform.pools.modeStandaloneRunner}</option>
            </NativeSelect>
          </Field>

          {bootstrapMode === 'berth_node' && (
            <Field label={ct.platform.pools.rolesLabel}>
              <div className="grid gap-2 sm:grid-cols-2">
                {(
                  [
                    [ct.platform.pools.roleBuilder, roleBuilder, setRoleBuilder],
                    [ct.platform.pools.roleWorker, roleWorker, setRoleWorker],
                    [ct.platform.pools.roleRunner, roleRunner, setRoleRunner],
                    [ct.platform.pools.roleSandbox, roleSandbox, setRoleSandbox],
                  ] as const
                ).map(([label, checked, setter]) => (
                  <label
                    key={label}
                    className="flex cursor-pointer items-center gap-2.5 rounded-md border border-border-light bg-fill-weak px-3 py-2 text-sm text-title"
                  >
                    <Checkbox checked={checked} onChange={(e) => setter(e.target.checked)} />
                    <span>{label}</span>
                  </label>
                ))}
              </div>
            </Field>
          )}

          <div className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-border-light bg-fill-weak px-3.5 py-2.5">
            <span className="font-desc text-xs text-description">
              {regionsQuery.isFetching || typesQuery.isFetching
                ? ct.platform.pools.loadingCatalog
                : catalogEnabled && (regionsQuery.data || typesQuery.data)
                  ? ct.platform.pools.catalogLoaded(regionsQuery.data?.length ?? 0, typesQuery.data?.length ?? 0)
                  : ct.platform.pools.fetchCatalog}
            </span>
            <Button
              type="button"
              size="xs"
              variant="outline"
              disabled={!providerId}
              loading={regionsQuery.isFetching || typesQuery.isFetching}
              onClick={() => {
                if (!catalogEnabled) {
                  setCatalogEnabled(true)
                } else {
                  void regionsQuery.refetch()
                  void typesQuery.refetch()
                }
              }}
            >
              <RefreshCw />
              {ct.platform.pools.fetchCatalog}
            </Button>
          </div>

          {catalogEnabled && ((regionsQuery.data?.length ?? 0) > 0 || (typesQuery.data?.length ?? 0) > 0) && (
            <div className="grid gap-3 sm:grid-cols-2">
              {(regionsQuery.data?.length ?? 0) > 0 && (
                <NativeSelect
                  inputSize="sm"
                  aria-label={ct.platform.pools.pickRegion}
                  value=""
                  onChange={(e) => {
                    if (e.target.value) setRegion(e.target.value)
                  }}
                >
                  <option value="">{ct.platform.pools.pickRegion}</option>
                  {(regionsQuery.data ?? []).map((opt) => (
                    <option key={opt.id} value={opt.id}>
                      {opt.id} — {opt.name}
                    </option>
                  ))}
                </NativeSelect>
              )}
              {(typesQuery.data?.length ?? 0) > 0 && (
                <NativeSelect
                  inputSize="sm"
                  aria-label={ct.platform.pools.pickInstanceType}
                  value=""
                  onChange={(e) => {
                    const chosen = (typesQuery.data ?? []).find((x) => x.id === e.target.value)
                    if (!chosen) return
                    setInstanceType(chosen.id)
                    if (chosen.arch === 'arm64' || chosen.arch === 'amd64') setArch(chosen.arch)
                    if (chosen.hourly_cost_cents && chosen.hourly_cost_cents > 0) {
                      setHourlyCost(String(chosen.hourly_cost_cents))
                    }
                  }}
                >
                  <option value="">{ct.platform.pools.pickInstanceType}</option>
                  {(typesQuery.data ?? []).map((opt) => (
                    <option key={opt.id} value={opt.id}>
                      {opt.id} ({opt.vcpus}c / {Math.round(opt.memory_mb / 1024)}G{opt.hourly_cost_cents ? ` · ${formatHourlyCost(opt.hourly_cost_cents)}` : ''})
                    </option>
                  ))}
                </NativeSelect>
              )}
            </div>
          )}

          <div className="grid gap-4 sm:grid-cols-3">
            <Field label={ct.platform.pools.regionLabel} htmlFor="mp-region">
              <Input id="mp-region" className="font-mono" value={region} onChange={(e) => setRegion(e.target.value)} />
            </Field>
            <Field label={ct.platform.pools.instanceTypeLabel} htmlFor="mp-type">
              <Input id="mp-type" className="font-mono" value={instanceType} onChange={(e) => setInstanceType(e.target.value)} />
            </Field>
            <Field label={ct.platform.pools.archLabel} htmlFor="mp-arch">
              <NativeSelect id="mp-arch" value={arch} onChange={(e) => setArch(e.target.value as 'amd64' | 'arm64')}>
                <option value="amd64">amd64 (x86_64)</option>
                <option value="arm64">arm64 (ARM64)</option>
              </NativeSelect>
            </Field>
          </div>

          <Field label={ct.platform.pools.imageRefLabel} htmlFor="mp-image">
            <Input
              id="mp-image"
              className="font-mono text-sm"
              value={imageRef}
              onChange={(e) => setImageRef(e.target.value)}
              placeholder={ct.platform.pools.imageRefPlaceholder}
            />
          </Field>

          <div className="grid gap-4 sm:grid-cols-2">
            <Field label={ct.platform.pools.billingUnitLabel} htmlFor="mp-bill">
              <NativeSelect
                id="mp-bill"
                value={billingUnit}
                onChange={(e) => {
                  const next = e.target.value as BillingUnit
                  setBillingUnit(next)
                  setReusePolicy(defaultReuseForPool(bootstrapMode, next))
                }}
              >
                <option value="second">{ct.platform.pools.billingSecond}</option>
                <option value="hour">{ct.platform.pools.billingHour}</option>
              </NativeSelect>
            </Field>
            {bootstrapMode === 'standalone_runner' && (
              <Field label={ct.platform.pools.reusePolicyLabel} htmlFor="mp-reuse">
                <NativeSelect id="mp-reuse" value={reusePolicy} onChange={(e) => setReusePolicy(e.target.value as ReusePolicy)}>
                  <option value="ephemeral_vm">{ct.platform.pools.reuseEphemeral}</option>
                  <option value="same_org_hourly">{ct.platform.pools.reuseSameOrgHourly}</option>
                </NativeSelect>
              </Field>
            )}
          </div>

          {bootstrapMode === 'standalone_runner' && reusePolicy === 'same_org_hourly' && (
            <Callout tone="info">{ct.platform.pools.reuseHourlyHint}</Callout>
          )}

          <div className="grid gap-4 sm:grid-cols-2">
            <Field label={ct.platform.pools.costTierLabel} htmlFor="mp-tier">
              <Input id="mp-tier" type="number" min={0} max={1000} value={costTier} onChange={(e) => setCostTier(e.target.value)} />
            </Field>
            <Field label={ct.platform.pools.hourlyCostLabel} htmlFor="mp-cost">
              <Input id="mp-cost" type="number" min={0} value={hourlyCost} onChange={(e) => setHourlyCost(e.target.value)} />
            </Field>
          </div>

          <div className="grid gap-4 sm:grid-cols-4">
            <Field label="Min" htmlFor="mp-min">
              <Input id="mp-min" type="number" min={0} max={100} value={minInst} onChange={(e) => setMinInst(e.target.value)} />
            </Field>
            <Field label="Max" htmlFor="mp-max">
              <Input id="mp-max" type="number" min={1} max={200} value={maxInst} onChange={(e) => setMaxInst(e.target.value)} />
            </Field>
            <Field label={ct.platform.pools.idleTtlLabel} htmlFor="mp-ttl">
              <Input id="mp-ttl" type="number" min={60} value={idleTtl} onChange={(e) => setIdleTtl(e.target.value)} />
            </Field>
            <Field label={ct.platform.pools.maxLifetimeLabel} htmlFor="mp-life">
              <Input id="mp-life" type="number" min={300} value={maxLifetime} onChange={(e) => setMaxLifetime(e.target.value)} />
            </Field>
          </div>

          <Field label={ct.platform.pools.providerConfigLabel} htmlFor="mp-pcfg">
            <Textarea
              id="mp-pcfg"
              className="min-h-16 font-mono text-xs"
              value={providerConfigJson}
              onChange={(e) => setProviderConfigJson(e.target.value)}
              placeholder="{}"
              spellCheck={false}
            />
          </Field>

          <div className="flex flex-col gap-2">
            <label className="flex items-center justify-between gap-4 rounded-lg bg-fill-weak px-3.5 py-2.5">
              <span className="text-sm font-medium text-title">{ct.platform.pools.spotLabel}</span>
              <Switch checked={spot} onCheckedChange={setSpot} aria-label={ct.platform.pools.spotLabel} />
            </label>
            <label className="flex items-center justify-between gap-4 rounded-lg bg-fill-weak px-3.5 py-2.5">
              <span className="text-sm font-medium text-title">{ct.platform.pools.enabledLabel}</span>
              <Switch checked={enabled} onCheckedChange={setEnabled} aria-label={ct.platform.pools.enabledLabel} />
            </label>
          </div>
        </div>
      </DialogContent>
    </Dialog>
  )
}

export function ElasticMachinesCard() {
  const t = useT()
  const ct = useCloudComputeText()
  const lang = useLang()
  const qc = useQueryClient()
  const [includeDeleted, setIncludeDeleted] = React.useState(false)
  const [destroying, setDestroying] = React.useState<MachineInstance | null>(null)

  const machines = useQuery(q.machines(includeDeleted))
  const pools = useQuery(q.machinePools())
  const poolNames = React.useMemo(
    () => new Map((pools.data ?? []).map((p) => [p.id, p.name])),
    [pools.data],
  )

  const drain = useMutation({
    mutationFn: (id: string) => api.drainMachine(id),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: ['platform', 'machines'] })
      toast(ct.platform.machines.drained)
    },
    onError: (e) => toastError(t, e),
  })

  const destroy = useMutation({
    mutationFn: (id: string) => api.deleteMachine(id),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: ['platform', 'machines'] })
      toast(ct.platform.machines.destroyed)
      setDestroying(null)
    },
    onError: (e) => {
      setDestroying(null)
      toastError(t, e)
    },
  })

  const items = machines.data ?? []

  return (
    <Card data-testid="elastic-machines-card">
      <CardHeader
        className={SEC_HEAD}
        icon={<Server />}
        title={ct.platform.machines.title}
        description={ct.platform.machines.description}
        actions={
          <div className="flex items-center gap-3">
            <label className="flex cursor-pointer items-center gap-2 text-xs text-subtitle">
              <Checkbox checked={includeDeleted} onChange={(e) => setIncludeDeleted(e.target.checked)} />
              <span>{ct.platform.machines.includeDeleted}</span>
            </label>
            <Button size="icon-sm" variant="ghost" aria-label="Refresh" onClick={() => void machines.refetch()}>
              <RefreshCw />
            </Button>
          </div>
        }
      />
      <CardBody className={SEC_BODY}>
        {machines.isPending ? (
          <Skeleton className="h-24 w-full" />
        ) : machines.isError ? (
          <ErrorState error={machines.error} onRetry={() => void machines.refetch()} />
        ) : items.length === 0 ? (
          <EmptyState
            icon={Cpu}
            title={ct.platform.machines.emptyTitle}
            body={ct.platform.machines.emptyBody}
          />
        ) : (
          <div className="overflow-x-auto rounded-lg border border-border-light">
            <table className="w-full min-w-[680px] text-left text-sm">
              <thead className="border-b border-border-light bg-fill-weak text-xs font-medium text-description">
                <tr>
                  <th className="px-3.5 py-2.5">{ct.platform.machines.colName}</th>
                  <th className="px-3.5 py-2.5">{ct.platform.machines.colState}</th>
                  <th className="px-3.5 py-2.5">{ct.platform.machines.colMode}</th>
                  <th className="px-3.5 py-2.5">{ct.platform.machines.colNetwork}</th>
                  <th className="px-3.5 py-2.5">{ct.platform.machines.colStats}</th>
                  <th className="px-3.5 py-2.5 text-right">{ct.platform.machines.colActions}</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-border-light">
                {items.map((m) => {
                  const terminal = m.state === 'deleted' || m.state === 'deleting'
                  return (
                    <tr key={m.id} className="align-top">
                      <td className="px-3.5 py-3">
                        <Mono className="block font-medium text-title">{m.name}</Mono>
                        <div className="mt-0.5 font-desc text-xs text-description">
                          {poolNames.get(m.pool_id) ?? m.pool_id}
                          {m.node_id ? ` · node ${m.node_id}` : ''}
                        </div>
                        {m.last_error && (
                          <p className="mt-1 max-w-xs font-mono text-[11px] text-danger-fg [overflow-wrap:anywhere]">
                            {m.last_error}
                          </p>
                        )}
                      </td>
                      <td className="px-3.5 py-3">
                        <StatusPill tone={machineStatusTone(m.state)}>
                          {ct.platform.machines.states[m.state] ?? m.state}
                        </StatusPill>
                      </td>
                      <td className="px-3.5 py-3">
                        <div className="flex flex-col items-start gap-1">
                          <Badge tone="neutral" className="font-mono text-[11px]">{m.bootstrap_mode}</Badge>
                          {m.reuse_policy === 'same_org_hourly' && (
                            <Badge tone="progress" className="font-mono text-[11px]">same_org_hourly</Badge>
                          )}
                          {m.bound_org_id && (
                            <span className="font-desc text-[11px] text-description">
                              {ct.platform.machines.boundOrg(m.bound_org_id)}
                            </span>
                          )}
                        </div>
                      </td>
                      <td className="px-3.5 py-3 font-mono text-xs">
                        <div className="text-title">{m.region} · {m.arch}</div>
                        <div className="mt-0.5 text-description">{m.public_ip || '—'}</div>
                      </td>
                      <td className="px-3.5 py-3 font-desc text-xs text-subtitle">
                        <div>{ct.platform.machines.jobsCount(m.jobs_completed)}</div>
                        {m.state === 'deleted' ? (
                          <div className="mt-0.5 text-description" title={m.deleted_at ? fmtDateTime(lang, m.deleted_at) : undefined}>
                            {m.deleted_at ? relTime(lang, m.deleted_at) : '—'}
                          </div>
                        ) : (
                          <div className="mt-0.5 text-description" title={m.expires_at ? fmtDateTime(lang, m.expires_at) : undefined}>
                            {m.expires_at ? relTime(lang, m.expires_at) : fmtDateTime(lang, m.created_at)}
                          </div>
                        )}
                      </td>
                      <td className="px-3.5 py-3 text-right">
                        {!terminal && (
                          <div className="inline-flex items-center gap-1">
                            {m.state === 'ready' && (
                              <Button
                                size="xs"
                                variant="outline"
                                disabled={drain.isPending}
                                onClick={() => drain.mutate(m.id)}
                              >
                                <Shuffle />
                                {ct.platform.machines.drain}
                              </Button>
                            )}
                            <Button
                              size="xs"
                              variant="danger-ghost"
                              disabled={destroy.isPending}
                              onClick={() => setDestroying(m)}
                            >
                              <Trash2 />
                              {ct.platform.machines.destroy}
                            </Button>
                          </div>
                        )}
                      </td>
                    </tr>
                  )
                })}
              </tbody>
            </table>
          </div>
        )}
      </CardBody>

      <ConfirmDialog
        open={!!destroying}
        onOpenChange={(o) => !o && setDestroying(null)}
        title={destroying ? ct.platform.machines.destroyTitle(destroying.name) : ''}
        body={ct.platform.machines.destroyBody}
        danger
        confirmLabel={ct.platform.machines.destroy}
        loading={destroy.isPending}
        onConfirm={() => destroying && destroy.mutate(destroying.id)}
      />
    </Card>
  )
}

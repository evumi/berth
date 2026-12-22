import * as React from 'react'
import { ValkeyDeploymentRegions } from './deployment-regions'
import { KvStorageSection } from './kv-regions'
import { Link } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Activity, AlarmClock, CalendarClock, Check, ChartColumn, Database, HardDrive, KeyRound, ListOrdered, Settings2, type LucideIcon } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { q, qk, valkeyBusy } from '@/lib/queries'
import { VALKEY_CAPABILITIES, type CapabilityName, type ProjectCapabilities, type ValkeyStatus } from '@/lib/types'
import { disablesValkey, tabEnabled, withCapability, type CapabilityTab } from '@/lib/capabilities'
import { isRegional } from '@/lib/valkey-cells'
import { cn, fmtBytes, fmtMem } from '@/lib/utils'
import { storageApi, storageKey, type StorageReadStatus, type StorageStandbyStatus, type StorageView } from '@/lib/storage'
import { fmtDateTime, relTime, useLang, useT } from '@/i18n'
import { useOTelText } from '@/i18n/otel'
import { toastError } from './toast-error'
import { useMe } from './shell'
import { Dot, ErrorState, Mono, Segmented } from './common'
import { Badge } from './ui/badge'
import { Button } from './ui/button'
import { Card, CardBody } from './ui/card'
import { Dialog, DialogContent } from './ui/dialog'
import { Callout, Skeleton, toast } from './ui/feedback'
import { Checkbox, Input } from './ui/input'
import { Switch } from './ui/menu'

export const CAPABILITY_ICONS: Record<CapabilityName, LucideIcon> = {
  storage: HardDrive,
  cron: CalendarClock,
  kv: KeyRound,
  queues: ListOrdered,
  alarms: AlarmClock,
  d2: Database,
  analytics: ChartColumn,
  otel: Activity,
}
const ORDER: CapabilityName[] = ['cron', 'kv', 'queues', 'alarms', 'storage', 'd2', 'analytics', 'otel']

/** The capability a tab's "turn on" button enables. */
const TAB_CAPABILITY: Record<CapabilityTab, CapabilityName> = { cron: 'cron', kv: 'kv', queues: 'queues', storage: 'storage', d2: 'd2', analytics: 'analytics', otel: 'otel' }

/**
 * Flips one capability. Turning off the last Valkey-backed one first asks for the project name
 * (the API answers 422 confirm_required without it); render `dialog` somewhere on the page.
 */
export function useCapabilityToggle(org: string, project: string, projectName: string) {
  const t = useT()
  const qc = useQueryClient()
  const key = qk.capabilities(org, project)
  const [confirming, setConfirming] = React.useState<CapabilityName>()
  const m = useMutation({
    mutationFn: async (v: { name: CapabilityName; enabled: boolean; confirm?: string }) => {
      if (v.name !== 'd2') return api.setCapability(org, project, v.name, v.enabled, v.confirm)
      await api.setD2(org, project, v.enabled)
      void qc.invalidateQueries({ queryKey: ['d2', org, project] })
      // D2 is a visible service of the project.
      void qc.invalidateQueries({ queryKey: qk.services(org, project) })
      return undefined
    },
    onMutate: async (v) => {
      await qc.cancelQueries({ queryKey: key })
      const prev = qc.getQueryData<ProjectCapabilities>(key)
      if (prev) qc.setQueryData<ProjectCapabilities>(key, withCapability(prev, v.name, v.enabled))
      return { prev }
    },
    onSuccess: (c, v) => {
      if (c) qc.setQueryData(key, c)
      // Another switch's answer arriving late must not close a confirm opened meanwhile.
      setConfirming((cur) => (cur === v.name ? undefined : cur))
      toast(v.enabled ? t.caps.turnedOn(t.caps.names[v.name]) : t.caps.turnedOff(t.caps.names[v.name]))
    },
    onError: (e, v, ctx) => {
      if (ctx?.prev) qc.setQueryData(key, ctx.prev)
      // Someone else turned the others off meanwhile: ask, like for the last one.
      if (e instanceof ApiError && e.code === 'confirm_required' && !v.enabled && v.confirm === undefined) {
        setConfirming(v.name)
        return
      }
      toastError(t, e)
    },
    onSettled: () => void qc.invalidateQueries({ queryKey: key }),
  })
  const toggle = (name: CapabilityName, enabled: boolean) => {
    const c = qc.getQueryData<ProjectCapabilities>(key)
    if (!enabled && c && disablesValkey(c, name)) {
      setConfirming(name)
      return
    }
    m.mutate({ name, enabled })
  }
  const dialog = (
    <DisableValkeyDialog
      open={!!confirming}
      onOpenChange={(v) => !v && setConfirming(undefined)}
      capability={confirming ? t.caps.names[confirming] : ''}
      projectName={projectName}
      loading={m.isPending}
      onConfirm={(confirm) => confirming && m.mutate({ name: confirming, enabled: false, confirm })}
    />
  )
  return { toggle, dialog, pending: m.isPending ? m.variables?.name : undefined }
}

function DisableValkeyDialog({
  open,
  onOpenChange,
  capability,
  projectName,
  loading,
  onConfirm,
}: {
  open: boolean
  onOpenChange: (v: boolean) => void
  capability: string
  projectName: string
  loading: boolean
  onConfirm: (confirm: string) => void
}) {
  const t = useT()
  const [typed, setTyped] = React.useState('')
  React.useEffect(() => {
    if (open) setTyped('')
  }, [open])
  const ok = typed === projectName
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        title={t.caps.confirmTitle}
        description={t.caps.confirmBody(capability)}
        className="sm:max-w-md"
        footer={
          <>
            <Button onClick={() => onOpenChange(false)}>{t.common.cancel}</Button>
            <Button variant="danger" disabled={!ok} loading={loading} onClick={() => onConfirm(typed)}>
              {t.caps.confirmAction}
            </Button>
          </>
        }
      >
        <form
          onSubmit={(e) => {
            e.preventDefault()
            if (ok) onConfirm(typed)
          }}
        >
          <label htmlFor="cap-confirm" className="mb-1.5 block font-desc text-sm text-subtitle">
            {t.common.typeToConfirm(projectName)}
          </label>
          <Input id="cap-confirm" autoComplete="off" spellCheck={false} value={typed} onChange={(e) => setTyped(e.target.value)} placeholder={projectName} />
        </form>
      </DialogContent>
    </Dialog>
  )
}

const valkeyTone: Record<ValkeyStatus, 'neutral' | 'progress' | 'ok' | 'danger' | 'warn'> = {
  none: 'neutral',
  provisioning: 'progress',
  ready: 'ok',
  failed: 'danger',
  deleting: 'warn',
}

export function ValkeyBadge({ status }: { status: ValkeyStatus }) {
  const t = useT()
  const tone = valkeyTone[status]
  return (
    <Badge tone={tone === 'neutral' ? 'outline' : tone} data-testid="valkey-status">
      {tone !== 'neutral' && <Dot tone={tone} pulse={status === 'provisioning' || status === 'deleting'} />}
      {t.caps.valkeyStatus[status]}
    </Badge>
  )
}

/** The project's Valkey: status, memory, and what turning things on and off does to it. */
function ValkeyPanel({ caps, onRetry, retrying, members }: { caps: ProjectCapabilities; onRetry?: () => void; retrying?: boolean; members?: React.ReactNode }) {
  // Regional: the cells (each with its own status, memory and members) are listed in the KV storage section.
  const regional = isRegional(caps.valkey)
  const t = useT()
  const lang = useLang()
  const v = caps.valkey
  const limit = Math.max(1, v.memory_limit_mb) * 1024 * 1024
  const pct = Math.min(100, Math.round(((v.used_bytes || 0) / limit) * 1000) / 10)
  return (
    <section aria-labelledby="valkey-title" className="border-t border-border-light pt-4" data-testid="valkey-panel">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h4 id="valkey-title" className="flex items-center gap-2 text-base font-medium text-title">
          <Database className="size-4 text-description" aria-hidden />
          {t.caps.valkeyTitle}
        </h4>
        <span className="flex items-center gap-2">
          {v.updated_at && v.status !== 'none' && (
            <span className="font-desc text-xs text-helper max-sm:hidden">{t.caps.updated(relTime(lang, v.updated_at))}</span>
          )}
          {!regional && <ValkeyBadge status={v.status} />}
        </span>
      </div>
      {v.status === 'ready' && !regional && (
        <div className="mt-3">
          <div className="flex items-baseline justify-between gap-3 font-desc text-sm">
            <span className="text-subtitle">{t.caps.memory}</span>
            <span className="tabular-nums text-description">{t.caps.memoryOf(fmtBytes(v.used_bytes || 0), fmtMem(v.memory_limit_mb))}</span>
          </div>
          <div
            className="mt-1.5 h-1.5 overflow-hidden rounded-full bg-fill"
            role="progressbar"
            aria-label={t.caps.memory}
            aria-valuemin={0}
            aria-valuemax={100}
            aria-valuenow={pct}
          >
            <div className={cn('h-full rounded-full', pct >= 90 ? 'bg-danger' : pct >= 75 ? 'bg-warning' : 'bg-primary')} style={{ width: `${Math.max(pct, v.used_bytes ? 1 : 0)}%` }} />
          </div>
        </div>
      )}
      {v.status === 'failed' && !regional && (
        <Callout tone="danger" title={t.caps.failedTitle} className="mt-3">
          {v.error && <span className="block break-words font-mono text-xs">{v.error}</span>}
          <span className="mt-1 block">{t.caps.failedHint}</span>
          {onRetry && <Button className="mt-2" size="sm" loading={retrying} onClick={onRetry}>{t.common.retry}</Button>}
        </Callout>
      )}
      {members}
      {valkeyBusy(caps) && <p className="mt-2 font-desc text-sm text-description">{t.caps.valkeyBusy}</p>}
      {v.status === 'provisioning' && <p className="mt-2 font-desc text-xs text-description">{t.caps.provisioningLimits}</p>}
      <p className="mt-3 font-desc text-sm text-description">{t.caps.valkeyNote}</p>
    </section>
  )
}

const MEMBER_COUNTS = ['1', '3', '5'] as const

/** How many Valkey replicas beside the one primary: owners pick 0, 2 or 4 (1, 3 or 5 members); once replicated there is no way back. */
function ValkeyMembers({ org, project, caps, isOwner }: { org: string; project: string; caps: ProjectCapabilities; isOwner: boolean }) {
  const t = useT()
  const qc = useQueryClient()
  const v = caps.valkey
  const current = Math.max(1, v.members || 1)
  const [asking, setAsking] = React.useState<number>()
  const m = useMutation({
    mutationFn: (n: number) => api.setValkeyMembers(org, project, n),
    onSuccess: (c, n) => {
      qc.setQueryData(qk.capabilities(org, project), c)
      setAsking(undefined)
      toast(t.caps.membersChanged(n - 1))
    },
    onError: (e) => toastError(t, e),
    onSettled: () => void qc.invalidateQueries({ queryKey: qk.capabilities(org, project) }),
  })
  if (v.status === 'none' || v.status === 'deleting') return null
  const editable = isOwner && !valkeyBusy(caps) && !m.isPending
  const options = MEMBER_COUNTS.filter((n) => current === 1 || n !== '1').map((n) => ({ value: n, label: t.caps.replicaCount(Number(n) - 1) }))
  return (
    <div className="mt-4" data-testid="valkey-members">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <span id="valkey-members-label" className="font-desc text-sm text-subtitle">
          {t.caps.members}
          {editable && <span className="ml-2 text-xs text-helper">{t.caps.replicaLayout(current - 1)}</span>}
        </span>
        {editable ? (
          <Segmented
            size="sm"
            aria-label={t.caps.members}
            value={String(current) as (typeof MEMBER_COUNTS)[number]}
            options={options}
            onChange={(n) => Number(n) !== current && setAsking(Number(n))}
          />
        ) : (
          <span className="font-desc text-sm tabular-nums text-title" aria-labelledby="valkey-members-label">{t.caps.replicaLayout(current - 1)}</span>
        )}
      </div>
      {v.member_status?.length > 1 && (
        <ul className="mt-2 divide-y divide-border-light border-y border-border-light" data-testid="valkey-member-list">
          {v.member_status.map((x) => (
            <li key={x.ordinal} className="flex items-center justify-between gap-3 py-2.5 font-desc text-sm">
              <span className="flex min-w-0 items-center gap-2">
                <Dot tone={x.running ? 'ok' : 'danger'} />
                <span className="text-title">{t.caps.membersRole[x.role]}</span>
                {!x.running && <span className="text-xs text-helper">{t.caps.memberStopped}</span>}
              </span>
              <Mono className="truncate text-xs text-description">{x.node_id}</Mono>
            </li>
          ))}
        </ul>
      )}
      <p className="mt-2 font-desc text-xs text-description">
        {t.caps.membersHint} {!isOwner ? t.caps.membersOwners : current > 1 ? t.caps.membersOneLocked : ''}
      </p>
      <Dialog open={asking !== undefined} onOpenChange={(o) => !o && setAsking(undefined)}>
        <DialogContent
          title={asking ? t.caps.membersConfirmTitle(asking - 1) : ''}
          description={asking ? t.caps.membersConfirmBody(asking - 1) : ''}
          className="sm:max-w-md"
          footer={
            <>
              <Button onClick={() => setAsking(undefined)}>{t.common.cancel}</Button>
              <Button variant="primary" loading={m.isPending} onClick={() => asking && m.mutate(asking)}>
                {asking ? t.caps.membersConfirmAction(asking - 1) : ''}
              </Button>
            </>
          }
        />
      </Dialog>
    </div>
  )
}

const standbyTone: Record<StorageStandbyStatus, 'ok' | 'progress' | 'danger' | 'warn'> = {
  provisioning: 'progress',
  seeding: 'progress',
  ready: 'ok',
  failed: 'danger',
  offline: 'warn',
  recovering: 'progress',
}

const readTone: Record<StorageReadStatus, 'ok' | 'progress' | 'danger'> = { pending: 'progress', ready: 'ok', failed: 'danger' }

/** Object storage high availability: one primary that pushes every write to up to two standbys; owners choose the standby nodes. */
function StorageStandbys({ org, project, isOwner }: { org: string; project: string; isOwner: boolean }) {
  const t = useT()
  const lang = useLang()
  const qc = useQueryClient()
  const ctx = { org, project, environment: '' }
  const view = useQuery({ queryKey: storageKey(ctx), queryFn: () => storageApi.view(ctx) })
  const [editing, setEditing] = React.useState<string[]>()
  // The node whose read switch is saving, and the value it is going to.
  const [reading, setReading] = React.useState<{ node: string; on: boolean }>()
  const m = useMutation({
    mutationFn: ({ nodes, read }: { nodes: string[]; read?: string[] }) => storageApi.setStandbys(ctx, nodes, read),
    onSuccess: (v, vars) => {
      qc.setQueryData<StorageView>(storageKey(ctx), (prev) => ({ ...prev, ...v, candidates: v.candidates ?? [], buckets: prev?.buckets ?? [], bindings: prev?.bindings ?? [], replicas: prev?.replicas ?? [] }))
      setEditing(undefined)
      toast(vars.read ? t.storage.ha.readSaved : t.storage.ha.saved)
    },
    onError: (e) => toastError(t, e),
    onSettled: () => {
      setReading(undefined)
      void qc.invalidateQueries({ queryKey: ['org', org, 'project', project, 'storage'] })
    },
  })
  const v = view.data
  // A cluster copies objects across its members itself; standbys apply to single-node storage.
  if (!v || !v.enabled || v.cluster) return null
  const standbys = v.standbys ?? []
  const managed = v.ownership === 'managed'
  const nodeName = (id: string) => v.replica_nodes?.find((n) => n.id === id)?.name ?? standbys.find((s) => s.node_id === id)?.node_name ?? id
  // Nodes the owner may pick: online workers other than the primary's, plus the current standbys (even when offline).
  const choices = [...(v.replica_nodes ?? []).map((n) => ({ id: n.id, name: n.name }))]
  for (const s of standbys) if (!choices.some((c) => c.id === s.node_id)) choices.push({ id: s.node_id, name: s.node_name || s.node_id })
  const unchanged = editing && editing.length === standbys.length && editing.every((n) => standbys.some((s) => s.node_id === n))
  // Switching one read role sends the whole set, so a concurrent change of another is not lost.
  const setRead = (node: string, on: boolean) => {
    setReading({ node, on })
    m.mutate({ nodes: standbys.map((s) => s.node_id), read: standbys.filter((s) => (s.node_id === node ? on : s.read)).map((s) => s.node_id) })
  }
  const canRead = (s: (typeof standbys)[number]) => s.status === 'ready' || s.status === 'seeding' || s.status === 'provisioning' || s.status === 'failed'
  return (
    <section aria-labelledby="storage-ha-title" className="border-t border-border-light pt-4" data-testid="storage-ha">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h4 id="storage-ha-title" className="flex items-center gap-2 text-base font-medium text-title">
          <HardDrive className="size-4 text-description" aria-hidden />
          {t.storage.ha.title}
        </h4>
        <span className="flex items-center gap-2">
          <span className="font-desc text-sm text-description">{t.storage.ha.layout(standbys.length)}</span>
          {isOwner && managed && (
            <Button size="sm" onClick={() => setEditing(standbys.map((s) => s.node_id))}>
              {t.storage.ha.edit}
            </Button>
          )}
        </span>
      </div>
      <ul className="mt-3 divide-y divide-border-light border-y border-border-light" data-testid="storage-ha-members">
        <li className="flex items-center justify-between gap-3 py-2.5 font-desc text-sm">
          <span className="flex min-w-0 items-center gap-2">
            <Dot tone={v.status === 'ready' ? 'ok' : v.status === 'failed' ? 'danger' : 'progress'} />
            <span className="text-title">{t.storage.ha.primary}</span>
          </span>
          <Mono className="truncate text-xs text-description">{v.node_name || (v.node_id ? nodeName(v.node_id) : '—')}</Mono>
        </li>
        {standbys.map((s) => (
          <li key={s.node_id} className="flex flex-wrap items-center justify-between gap-x-3 gap-y-1 py-2.5 font-desc text-sm">
            <span className="flex min-w-0 items-center gap-2">
              <Dot tone={standbyTone[s.status]} pulse={standbyTone[s.status] === 'progress'} />
              <span className="text-title">{t.storage.ha.standby}</span>
              <Badge tone={standbyTone[s.status]}>{t.storage.ha.statuses[s.status] ?? s.status}</Badge>
              <span className="text-xs text-helper">{s.last_sync_at ? t.storage.ha.lastSync(relTime(lang, s.last_sync_at)) : t.storage.ha.never}</span>
            </span>
            <span className="flex min-w-0 items-center gap-3">
              <Mono className="truncate text-xs text-description">{s.node_name || s.node_id}</Mono>
              {isOwner && managed ? (
                <label className="flex items-center gap-2 text-xs text-description">
                  {t.storage.ha.read}
                  <Switch
                    checked={reading?.node === s.node_id ? reading.on : !!s.read}
                    disabled={m.isPending || !canRead(s)}
                    onCheckedChange={(on) => setRead(s.node_id, on)}
                    aria-label={t.storage.ha.readSwitch(s.node_name || s.node_id)}
                    data-testid={`storage-ha-read-${s.node_id}`}
                  />
                </label>
              ) : (
                s.read && <Badge tone="neutral">{t.storage.ha.read}</Badge>
              )}
            </span>
            {s.read && s.read_status && (
              <p className="flex w-full items-center gap-2 text-xs text-description" data-testid={`storage-ha-read-status-${s.node_id}`}>
                <Dot tone={readTone[s.read_status]} pulse={s.read_status === 'pending'} />
                {t.storage.ha.readStatuses[s.read_status]}
              </p>
            )}
            {s.error && <p className="w-full break-words text-xs text-danger-fg">{s.error}</p>}
            {s.read_error && <p className="w-full break-words text-xs text-danger-fg">{s.read_error}</p>}
          </li>
        ))}
      </ul>
      {v.last_failover && (
        <Callout tone="warn" className="mt-3">
          {t.storage.ha.failover(nodeName(v.last_failover.from_node), nodeName(v.last_failover.to_node), fmtDateTime(lang, v.last_failover.at))}
        </Callout>
      )}
      <p className="mt-2 font-desc text-xs text-description">
        {t.storage.ha.hint} {t.storage.ha.window} {!managed ? t.storage.ha.managedOnly : !isOwner ? t.storage.ha.owners : ''}
      </p>
      {standbys.length > 0 && <p className="mt-1 font-desc text-xs text-description">{t.storage.ha.readHint}</p>}
      <Dialog open={editing !== undefined} onOpenChange={(o) => !o && !m.isPending && setEditing(undefined)}>
        <DialogContent
          title={t.storage.ha.edit}
          description={t.storage.ha.max}
          className="sm:max-w-md"
          footer={
            <>
              <Button onClick={() => setEditing(undefined)} disabled={m.isPending}>{t.common.cancel}</Button>
              <Button variant="primary" loading={m.isPending} disabled={unchanged} onClick={() => editing && m.mutate({ nodes: editing })}>
                {t.storage.ha.save}
              </Button>
            </>
          }
        >
          {choices.length ? (
            <fieldset className="flex flex-col gap-1 rounded-lg bg-fill-weak p-2" aria-label={t.storage.ha.edit}>
              {choices.map((n) => {
                const checked = !!editing?.includes(n.id)
                return (
                  <label key={n.id} className="flex min-h-8 cursor-pointer items-center gap-2 rounded-md px-2 py-1 font-desc text-sm text-title transition-colors hover:bg-fill">
                    <Checkbox
                      checked={checked}
                      disabled={!checked && (editing?.length ?? 0) >= 2}
                      onChange={(e) => setEditing((cur) => (e.target.checked ? [...(cur ?? []), n.id] : (cur ?? []).filter((x) => x !== n.id)))}
                    />
                    {n.name}
                  </label>
                )
              })}
            </fieldset>
          ) : (
            <p className="font-desc text-sm text-description">{t.storage.ha.noNodes}</p>
          )}
          <p className="mt-3 font-desc text-xs text-description">{t.storage.ha.confirmBody}</p>
        </DialogContent>
      </Dialog>
    </section>
  )
}

/** Project settings → Capabilities: one switch per capability, and the Valkey they share. */
export function CapabilitiesSettings({ org, project, projectName, canWrite, isOwner = false }: { org: string; project: string; projectName: string; canWrite: boolean; isOwner?: boolean }) {
  const t = useT()
  const ot = useOTelText()
  const me = useMe()
  const caps = useQuery(q.capabilities(org, project))
  const { toggle, dialog, pending } = useCapabilityToggle(org, project, projectName)
  if (caps.isError) return <ErrorState error={caps.error} onRetry={() => caps.refetch()} />
  const c = caps.data
  const busy = valkeyBusy(c)
  const regional = isRegional(c?.valkey)
  const retryHome = () => {
    const name = c && VALKEY_CAPABILITIES.find((n) => c[n]?.enabled)
    if (name) toggle(name, true)
  }
  return (
    <>
    <Card>
      {/* No section header: the page header names this page, so the list lines up with it. */}
      <CardBody className="flex flex-col gap-4 py-0">
        {!canWrite && <Callout>{t.caps.readonly}</Callout>}
        <ul className="divide-y divide-border-light" data-testid="capabilities">
          {ORDER.map((name) => {
            const Icon = CAPABILITY_ICONS[name]
            const on = !!c?.[name]?.enabled
            const valkey = VALKEY_CAPABILITIES.includes(name)
            const otelPluginOff = name === 'otel' && !me.otel_plugin_enabled
            return (
              <li key={name} className="flex items-start gap-3 py-3.5 first:pt-0">
                <span className="mt-0.5 grid size-8 shrink-0 place-items-center rounded-[10px] border border-border-light bg-surface text-subtitle shadow-xs [&_svg]:size-4">
                  <Icon strokeWidth={1.8} />
                </span>
                <div className="min-w-0 flex-1">
                  <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
                    <label htmlFor={`cap-${name}`} className="text-base font-medium text-title">
                      {t.caps.names[name]}
                    </label>
                    {c ? (
                      <Badge tone={on ? 'ok' : 'outline'} data-testid={`cap-status-${name}`}>
                        {on ? t.caps.on : t.caps.off}
                      </Badge>
                    ) : (
                      <Skeleton className="h-4 w-12" />
                    )}
                    {valkey && <span className="font-desc text-xs text-helper">{t.caps.usesValkey}</span>}
                  </div>
                  <p className="mt-0.5 text-pretty font-desc text-sm text-description">{t.caps.desc[name]}</p>
                  {otelPluginOff && (
                    <p className="mt-1 flex flex-wrap items-center gap-x-2 font-desc text-xs text-warning-fg">
                      <span>{ot.capability.pluginDisabledHint}</span>
                      {me.platform_admin ? (
                        <Link
                          to="/o/$org/plugins"
                          params={{ org }}
                          search={{ plugin: 'otel' }}
                          className="font-medium underline underline-offset-2 hover:opacity-80"
                        >
                          {ot.capability.openPlugin}
                        </Link>
                      ) : (
                        <span className="text-description">{ot.capability.adminNeeded}</span>
                      )}
                    </p>
                  )}
                </div>
                {name === 'storage' || name === 'd2' ? <Button variant="outline" size="sm" asChild><Link id={`cap-${name}`} to={name === 'storage' ? '/o/$org/projects/$project/storage' : '/o/$org/projects/$project/d2'} params={{ org, project }}>{t.nav.settings}</Link></Button> : <Switch
                  id={`cap-${name}`}
                  aria-label={t.caps.names[name]}
                  checked={on}
                  disabled={!canWrite || !c || pending === name || (valkey && busy) || (otelPluginOff && !on)}
                  onCheckedChange={(v) => toggle(name, v)}
                  className="mt-1.5 shrink-0"
                />}
              </li>
            )
          })}
        </ul>
        {c?.storage?.enabled && <StorageStandbys org={org} project={project} isOwner={isOwner} />}
        {c ? <ValkeyPanel caps={c} members={regional ? undefined : <><ValkeyMembers org={org} project={project} caps={c} isOwner={isOwner} /><ValkeyDeploymentRegions org={org} project={project} caps={c} isOwner={isOwner} /></>} retrying={!!pending} onRetry={canWrite ? retryHome : undefined} /> : <Skeleton className="h-24 w-full rounded-lg" />}
      </CardBody>
      {dialog}
    </Card>
    {c && <KvStorageSection org={org} project={project} projectName={projectName} caps={c} isOwner={isOwner} onRetryHome={canWrite ? retryHome : undefined} />}
    </>
  )
}

/**
 * A capability page while the capability is off: what it is, and a button that turns it on
 * (members), after which the page shows the feature and its tab appears.
 */
export function CapabilityEmpty({ org, project, projectName, tab, canWrite }: { org: string; project: string; projectName: string; tab: CapabilityTab; canWrite: boolean }) {
  const t = useT()
  const ot = useOTelText()
  const me = useMe()
  const copy = t.capPage[tab]
  const Icon = CAPABILITY_ICONS[TAB_CAPABILITY[tab]]
  const { toggle, pending } = useCapabilityToggle(org, project, projectName)
  const otelPluginOff = tab === 'otel' && !me.otel_plugin_enabled
  return (
    <section
      aria-labelledby="cap-empty-title"
      data-testid="capability-empty"
      className="relative overflow-hidden rounded-xl bg-surface-medium px-6 py-12 text-center shadow-xs max-sm:px-4 max-sm:py-10"
    >
      {/* A faint dot grid behind the icon, fading out. */}
      <div
        aria-hidden
        className="pointer-events-none absolute inset-0 [background-image:radial-gradient(var(--border)_1px,transparent_1px)] [background-size:18px_18px] [mask-image:radial-gradient(ellipse_60%_55%_at_50%_30%,black,transparent)]"
      />
      <div className="relative mx-auto flex max-w-lg flex-col items-center">
        <div className="relative grid size-20 place-items-center">
          <span aria-hidden className="absolute inset-0 rounded-[22px] border border-border-light bg-surface shadow-card" />
          <span aria-hidden className="absolute -inset-3 rounded-[28px] border border-dashed border-border-light" />
          <Icon className="relative size-8 text-title" strokeWidth={1.6} />
        </div>
        <h2 id="cap-empty-title" className="mt-7 text-balance text-2xl font-medium tracking-[-0.01em] text-title">
          {copy.pitch}
        </h2>
        <p className="mt-2 text-pretty font-desc text-base text-description">{copy.body}</p>
        <ul className="mt-5 flex flex-col gap-2 text-left">
          {copy.points.map((p) => (
            <li key={p} className="flex items-start gap-2 font-desc text-base text-subtitle">
              <Check className="mt-1 size-4 shrink-0 text-success-fg" aria-hidden />
              {p}
            </li>
          ))}
        </ul>
        {otelPluginOff && (
          <p className="mt-5 flex flex-wrap items-center justify-center gap-x-2 font-desc text-sm text-warning-fg">
            <span>{ot.capability.pluginDisabledHint}</span>
            {me.platform_admin ? (
              <Link
                to="/o/$org/plugins"
                params={{ org }}
                search={{ plugin: 'otel' }}
                className="font-medium underline underline-offset-2 hover:opacity-80"
              >
                {ot.capability.openPlugin}
              </Link>
            ) : (
              <span className="text-description">{ot.capability.adminNeeded}</span>
            )}
          </p>
        )}
        <div className="mt-7 flex flex-wrap items-center justify-center gap-2">
          {canWrite && (
            <Button
              variant="primary"
              disabled={otelPluginOff}
              loading={pending === TAB_CAPABILITY[tab]}
              onClick={() => toggle(TAB_CAPABILITY[tab], true)}
            >
              {copy.enable}
            </Button>
          )}
          <Button variant="outline" asChild>
            <Link to="/o/$org/projects/$project/settings/capabilities" params={{ org, project }}>
              <Settings2 />
              {t.capPage.settingsLink}
            </Link>
          </Button>
        </div>
        {!canWrite && <p className="mt-3 font-desc text-sm text-description">{t.capPage.memberOnly}</p>}
      </div>
    </section>
  )
}

/** Renders `children` when the tab's capability is on, else the "turn it on" page. */
export function CapabilityGate({
  org,
  project,
  projectName,
  tab,
  canWrite,
  children,
}: {
  org: string
  project: string
  projectName: string
  tab: CapabilityTab
  canWrite: boolean
  children: (caps: ProjectCapabilities) => React.ReactNode
}) {
  const caps = useQuery(q.capabilities(org, project))
  if (caps.isError) return <ErrorState error={caps.error} onRetry={() => caps.refetch()} />
  if (!caps.data) return <Skeleton className="h-80 w-full rounded-xl" />
  if (!tabEnabled(caps.data, tab)) return <CapabilityEmpty org={org} project={project} projectName={projectName} tab={tab} canWrite={canWrite} />
  return <>{children(caps.data)}</>
}

/** The page of a capability whose screen ships later: it is on, and this says what is coming. */
export function ComingSoon({ org, project, tab, text }: { org: string; project: string; tab: CapabilityTab; text: string }) {
  const t = useT()
  const Icon = CAPABILITY_ICONS[TAB_CAPABILITY[tab]]
  return (
    <section data-testid="coming-soon" className="flex flex-col items-center rounded-xl border border-dashed border-border bg-surface-medium px-6 py-14 text-center max-sm:px-4">
      <span className="grid size-12 place-items-center rounded-[14px] border border-border-light bg-surface text-title shadow-xs [&_svg]:size-5">
        <Icon strokeWidth={1.8} />
      </span>
      <Badge tone="progress" className="mt-5">
        {t.capPage.soonBadge}
      </Badge>
      <p className="mt-3 max-w-lg text-pretty font-desc text-base text-description">{text}</p>
      <Button variant="outline" size="sm" className="mt-5" asChild>
        <Link to="/o/$org/projects/$project/settings/capabilities" params={{ org, project }}>
          <Settings2 />
          {t.capPage.settingsLink}
        </Link>
      </Button>
    </section>
  )
}

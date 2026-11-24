import * as React from 'react'
import { useMutation } from '@tanstack/react-query'
import { ArrowRightLeft, Pencil, Trash2, Wrench } from 'lucide-react'
import { fmtBytes } from '@/lib/utils'
import { storageApi, type StorageCluster as ClusterView, type StorageClusterMember, type StorageContext, type StorageView } from '@/lib/storage'
import {
  amplification, canFormCluster, canMigrate, clampReplicas, clusterBusy, clusterTone, defaultReplicas, fmtPct, formBody, gatewayState, memberName, memberTone, memberUsage,
  operationTarget, regionSpread, replaceTargets, replicaOptions, selectionIssue, toggleNode, type ClusterNode,
} from '@/lib/storage-cluster'
import { relTime, useLang, useT } from '@/i18n'
import { Dot } from './common'
import { ConfirmDialog } from './confirm'
import { SEC_BODY, SEC_FOOT, SwitchRow } from './project-settings'
import { useStorageReturnFocus } from './storage'
import { ArchiveCard, MigrationEntry, MigrationPanel } from './storage-migration'
import { ClusterHead, clusterError, submitOnEnter, useClusterRefresh } from './storage-cluster-parts'
import { Badge } from './ui/badge'
import { Button, Spinner } from './ui/button'
import { Card, CardBody, CardFooter } from './ui/card'
import { Dialog, DialogContent } from './ui/dialog'
import { Callout, toast } from './ui/feedback'
import { Checkbox, Field, NativeSelect } from './ui/input'
import { Tooltip } from './ui/menu'

/**
 * Object storage as a Raft cluster of VaultS3 members. It belongs to the project, so no call
 * here names an environment. Members form one with 3 or 5 nodes; everyone sees the state; members
 * remove or replace a member, run a repair and change the copies. Owners migrate single-node storage
 * into a cluster: it keeps serving while the cluster is filled, then switches over and is kept as an
 * archive for a rollback (storage-migration.tsx).
 */
export function StorageCluster({ ctx, view, canWrite, isOwner = false }: { ctx: StorageContext; view: StorageView; canWrite: boolean; isOwner?: boolean }) {
  const archive = view.archive && <ArchiveCard ctx={ctx} archive={view.archive} isOwner={isOwner} />
  if (view.cluster?.migration) return <MigrationPanel ctx={ctx} view={view} cluster={view.cluster} migration={view.cluster.migration} isOwner={isOwner} />
  if (view.cluster) return <>
    <ClusterPanel ctx={ctx} view={view} cluster={view.cluster} canWrite={canWrite} />
    {archive}
  </>
  if (canMigrate(view) && canWrite) return <MigrationEntry ctx={ctx} view={view} isOwner={isOwner} />
  if (canWrite && canFormCluster(view)) return <ClusterForm ctx={ctx} view={view} />
  return archive || null
}

// ---------- No cluster yet ----------

function ClusterForm({ ctx, view }: { ctx: StorageContext; view: StorageView }) {
  const T = useT()
  const t = T.storage.cluster
  const refresh = useClusterRefresh(ctx)
  const nodes: ClusterNode[] = view.replica_nodes ?? []
  // Collapsed until asked for: the single VaultS3 above is the default way in, a cluster the alternative.
  const [open, setOpen] = React.useState(false)
  const [selected, setSelected] = React.useState<string[]>([])
  const [replicas, setReplicas] = React.useState<number | null>(null)
  const [stretch, setStretch] = React.useState(false)
  const count = selected.length
  // Before three nodes are picked the select already offers what a three-member cluster would.
  const size = Math.max(count, 3)
  const copies = clampReplicas(replicas ?? defaultReplicas(size), size)
  const spread = regionSpread(nodes, selected)
  const issue = selectionIssue(count)
  const create = useMutation({
    mutationFn: () => storageApi.setCluster(ctx, formBody(nodes, selected, copies, stretch)),
    // Stay pending until the view shows the cluster, so the form never lingers after it formed.
    onSuccess: async () => { await refresh(true); toast(t.forming) },
  })
  function submit(event: React.FormEvent) {
    event.preventDefault()
    if (create.isPending || issue || !count) return
    create.mutate()
  }
  if (!open) return <Card data-testid="storage-cluster-form">
    <ClusterHead description={t.instead} actions={<Button size="sm" onClick={() => setOpen(true)}>{t.form}</Button>} />
  </Card>
  return <form noValidate onSubmit={submit} onKeyDown={submitOnEnter} data-testid="storage-cluster-form">
    <Card>
      <ClusterHead description={t.description} />
      <CardBody className={`${SEC_BODY} flex flex-col gap-5`}>
        <fieldset className="flex min-w-0 flex-col gap-1.5" disabled={create.isPending}>
          <legend className="mb-1.5 flex w-full items-baseline justify-between gap-2 text-base font-medium text-title">
            {t.nodes}
            <span className="font-desc text-sm font-normal text-description" aria-live="polite">{t.picked(count)}</span>
          </legend>
          {nodes.length ? <ul className="divide-y divide-border-light">
            {nodes.map((n) => {
              const checked = selected.includes(n.id)
              return <li key={n.id}>
                <label className="flex min-h-10 cursor-pointer items-center gap-3 py-2">
                  <Checkbox checked={checked} disabled={!checked && count >= 5} onChange={() => { setSelected((cur) => toggleNode(cur, n.id)); create.reset() }} />
                  <span className="min-w-0 flex-1 break-all text-base text-title">{n.name}</span>
                  <span className="shrink-0 font-desc text-sm text-description">{n.region === undefined ? '' : n.region || t.noRegion}</span>
                </label>
              </li>
            })}
          </ul> : <p className="font-desc text-sm text-description">{t.noNodes}</p>}
          <p className="font-desc text-sm text-description">{issue === 'four' ? t.fourNodes : issue && count ? t.needNodes : t.nodesHint}</p>
        </fieldset>
        <Field label={t.replicas} htmlFor="cluster-replicas" hint={t.replicasHint}>
          <NativeSelect id="cluster-replicas" className="sm:max-w-48" value={String(copies)} disabled={create.isPending} onChange={(e) => setReplicas(Number(e.target.value))}>
            {replicaOptions(size).map((n) => <option key={n} value={n}>{t.copies(n)}</option>)}
          </NativeSelect>
        </Field>
        {count >= 2 && spread !== 'single' && <SwitchRow id="cluster-stretch" label={t.stretch} hint={t.stretchHint} checked={stretch} disabled={create.isPending} onChange={setStretch} />}
        {create.error && <Callout tone="danger">{clusterError(T, create.error)}</Callout>}
      </CardBody>
      <CardFooter className={SEC_FOOT}>
        <Button disabled={create.isPending} onClick={() => { setOpen(false); setSelected([]); create.reset() }}>{T.common.cancel}</Button>
        <Button type="submit" variant="primary" loading={create.isPending} disabled={!!issue || !count}>{t.form}</Button>
      </CardFooter>
    </Card>
  </form>
}

// ---------- A cluster ----------

// Disabled by aria-disabled, not `disabled`: a dialog opened from the button returns focus to it, and a disabled button cannot take focus.
const QUIET = 'aria-disabled:text-disabled aria-disabled:hover:bg-transparent aria-disabled:hover:text-disabled'

type Action = { kind: 'remove' | 'replace'; member: StorageClusterMember } | { kind: 'copies' }

function ClusterPanel({ ctx, view, cluster, canWrite }: { ctx: StorageContext; view: StorageView; cluster: ClusterView; canWrite: boolean }) {
  const T = useT()
  const t = T.storage.cluster
  const lang = useLang()
  const refresh = useClusterRefresh(ctx)
  const [action, setAction] = React.useState<Action | null>(null)
  const busy = clusterBusy(cluster)
  const repairing = cluster.operation?.kind === 'repair' || !!cluster.repair?.running
  const repair = useMutation({
    mutationFn: () => storageApi.repairCluster(ctx),
    onSuccess: async () => { await refresh(); toast(t.repairStarted) },
    onError: (e) => toast(clusterError(T, e), 'danger'),
  })
  const op = cluster.operation
  const target = operationTarget(cluster)
  const tone = clusterTone[cluster.state]
  const hint = cluster.state === 'ready' ? '' : t.stateHint[cluster.state]
  const issues = cluster.repair && (cluster.repair.undecidable > 0 || cluster.repair.unrecoverable > 0)
  const amp = amplification(cluster)
  const open = (next: Action) => setAction(next)
  const locked = (m: StorageClusterMember) => busy || m.status === 'leaving'
  const close = () => setAction(null)
  return <>
    <Card data-testid="storage-cluster">
      <ClusterHead actions={canWrite && <Button size="sm" disabled={busy} loading={repair.isPending || repairing} onClick={() => { if (!repair.isPending) repair.mutate() }} title={t.repairHint}><Wrench />{t.repair}</Button>} />
      <CardBody className={`${SEC_BODY} flex flex-col gap-4`}>
        <div className="flex flex-col gap-1.5">
          <div className="flex flex-wrap items-center gap-x-4 gap-y-1">
            <span className="inline-flex items-center gap-2 text-base font-medium text-title" data-testid="cluster-state"><Dot tone={tone} pulse={tone === 'progress'} />{t.state[cluster.state]}</span>
            <span className="font-desc text-sm text-description">{t.live(cluster.live, cluster.voters, cluster.quorum)}</span>
            <span className="inline-flex items-center gap-1 font-desc text-sm text-description">
              {t.copies(cluster.replicas)}
              {canWrite && <Button size="icon-xs" variant="ghost" className={QUIET} aria-disabled={busy || undefined} aria-label={t.copiesTitle} title={t.copiesTitle} onClick={() => { if (!busy) open({ kind: 'copies' }) }}><Pencil /></Button>}
            </span>
          </div>
          {hint && <p className={`font-desc text-sm ${cluster.state === 'no_quorum' ? 'text-danger-fg' : 'text-description'}`}>{hint}</p>}
        </div>
        {(amp || cluster.gateway) && <div className="flex flex-col gap-0.5" data-testid="cluster-capacity">
          <p className="flex flex-wrap items-center gap-x-4 gap-y-0.5 font-desc text-sm text-description">
            {amp && cluster.stored_bytes !== undefined && <Tooltip content={`${t.capacityHint}${cluster.observed_at ? ` ${t.observed(relTime(lang, cluster.observed_at))}.` : ''}`}>
              <span tabIndex={0} className="tabular-nums">{t.capacity(fmtBytes(cluster.stored_bytes), fmtBytes(cluster.object_bytes ?? 0), String(amp.ratio))}</span>
            </Tooltip>}
            {cluster.gateway && <Tooltip content={t.gatewayHint}><span tabIndex={0} className="tabular-nums">{t.gateways(cluster.gateway.connections, cluster.gateway.nodes)}</span></Tooltip>}
          </p>
          {amp?.high && <p className="font-desc text-sm text-warning-fg">{t.capacityHigh(cluster.replicas)}</p>}
        </div>}
        {op && <div className="flex items-start gap-2.5" role="status" data-testid="cluster-operation">
          <Spinner className="mt-0.5 shrink-0 text-description" />
          <div className="min-w-0">
            <p className="text-base font-medium text-title">{t.operation[op.kind] ?? op.kind}{target && <span className="font-normal text-description"> · {memberName(target)}</span>}</p>
            <p className="font-desc text-sm text-description">{op.kind !== 'repair' && <>{t.step[op.step as keyof typeof t.step] ?? op.step} · </>}{t.since(relTime(lang, op.started_at))}</p>
            {op.error && <p className="mt-0.5 break-words font-desc text-sm text-danger-fg">{op.error}</p>}
          </div>
        </div>}
        {cluster.repair && <p className="flex flex-wrap items-center gap-x-2 font-desc text-sm text-description" data-testid="cluster-repair">
          <span className="font-medium text-subtitle">{t.repair}</span>
          <span>{t.repairProgress(cluster.repair.scanned, cluster.repair.repaired)}{cluster.repair.bytes_copied > 0 && ` · ${fmtBytes(cluster.repair.bytes_copied)}`}</span>
          <span>{cluster.repair.running ? '' : cluster.repair.last_run ? t.repairLast(relTime(lang, cluster.repair.last_run)) : t.repairNever}</span>
          {issues && <span className="text-warning-fg">{t.repairIssues(cluster.repair.undecidable, cluster.repair.unrecoverable)}</span>}
        </p>}
        {cluster.last_error && <Callout tone="danger" title={t.lastError}>{cluster.last_error}</Callout>}
        <ul aria-label={t.members} className="divide-y divide-border-light" data-testid="cluster-members">
          {cluster.members.map((m) => <li key={m.service_id} className="flex items-center gap-3 py-3 first:pt-0 last:pb-0" data-testid={`cluster-member-${m.node_id}`}>
            <div className="min-w-0 flex-1">
              <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
                <Dot tone={memberTone[m.status]} pulse={memberTone[m.status] === 'progress'} />
                <span className="min-w-0 break-all text-base font-medium text-title">{memberName(m)}</span>
                {m.leader && <Badge tone="outline">{t.leader}</Badge>}
                {m.head && <Tooltip content={t.headHint}><Badge tone="outline" tabIndex={0}>{t.head}</Badge></Tooltip>}
              </div>
              <MemberFacts m={m} />
            </div>
            {canWrite && <div className="flex shrink-0 items-center gap-1">
              <Button size="icon-sm" variant="ghost" className={QUIET} aria-disabled={locked(m) || undefined} aria-label={`${t.replace} ${memberName(m)}`} title={t.replace} onClick={() => { if (!locked(m)) open({ kind: 'replace', member: m }) }}><ArrowRightLeft /></Button>
              <Button size="icon-sm" variant="ghost" className={QUIET} aria-disabled={locked(m) || undefined} aria-label={`${t.remove} ${memberName(m)}`} title={t.remove} onClick={() => { if (!locked(m)) open({ kind: 'remove', member: m }) }}><Trash2 /></Button>
            </div>}
          </li>)}
        </ul>
      </CardBody>
    </Card>
    {action?.kind === 'remove' && <RemoveMember ctx={ctx} member={action.member} onClose={close} />}
    {action?.kind === 'replace' && <ReplaceMember ctx={ctx} view={view} cluster={cluster} member={action.member} onClose={close} />}
    {action?.kind === 'copies' && <ChangeCopies ctx={ctx} cluster={cluster} onClose={close} />}
  </>
}

/** The lines under a member's name: region and status, its disk, and what the gateways did with it. */
function MemberFacts({ m }: { m: StorageClusterMember }) {
  const t = useT().storage.cluster
  const usage = memberUsage(m)
  const gw = gatewayState(m.gateway)
  return <>
    <p className="mt-0.5 font-desc text-sm tabular-nums text-description">
      {m.region === undefined ? '' : `${m.region || t.noRegion} · `}
      {/* The server's reason is English detail: the localized status says what happened, the reason is one hover away. */}
      {m.error
        ? <Tooltip content={m.error}><span tabIndex={0} className="cursor-help text-danger-fg underline decoration-dotted underline-offset-2">{t.memberStatus[m.status] ?? m.status}</span></Tooltip>
        : t.memberStatus[m.status] ?? m.status}
      {m.voter === false && m.status !== 'offline' && ` · ${t.nonVoter}`}
      {usage.used !== null && ` · ${t.used(fmtBytes(usage.used))}`}
      {usage.freePct !== null && <> · <span className={usage.low ? 'text-warning-fg' : undefined}>{usage.low ? t.freeLow(fmtPct(usage.freePct)) : t.free(fmtPct(usage.freePct))}</span></>}
    </p>
    {m.gateway && <p className="font-desc text-sm tabular-nums text-description" data-testid={`cluster-gateway-${m.node_id}`}>
      {gw === 'down' ? <span className="text-danger-fg">{t.gatewayDown}</span> : m.gateway.picks > 0 ? t.picks(m.gateway.picks) : t.noPicks}
      {m.gateway.dial_failures > 0 && <> · <span className="text-warning-fg">{t.failedDials(m.gateway.dial_failures)}</span></>}
    </p>}
  </>
}

function RemoveMember({ ctx, member, onClose }: { ctx: StorageContext; member: StorageClusterMember; onClose: () => void }) {
  const T = useT()
  const t = T.storage.cluster
  const refresh = useClusterRefresh(ctx)
  const remove = useMutation({
    mutationFn: () => storageApi.removeClusterMember(ctx, member.service_id),
    onSuccess: async () => { await refresh(); onClose(); toast(t.removeStarted) },
  })
  return <ConfirmDialog open onOpenChange={(v) => { if (!v) onClose() }} danger title={t.removeTitle(memberName(member))} body={t.removeBody} confirmLabel={t.remove} loading={remove.isPending} onConfirm={() => remove.mutate()}>
    {remove.error && <Callout tone="danger">{clusterError(T, remove.error)}</Callout>}
  </ConfirmDialog>
}

function ReplaceMember({ ctx, view, cluster, member, onClose }: { ctx: StorageContext; view: StorageView; cluster: ClusterView; member: StorageClusterMember; onClose: () => void }) {
  const T = useT()
  const t = T.storage.cluster
  const restoreFocus = useStorageReturnFocus()
  const refresh = useClusterRefresh(ctx)
  const [node, setNode] = React.useState('')
  const targets = replaceTargets(cluster, view.replica_nodes ?? [], member)
  const replace = useMutation({
    mutationFn: () => storageApi.replaceClusterMember(ctx, member.service_id, node || undefined),
    onSuccess: async () => { await refresh(); onClose(); toast(t.replaceStarted) },
  })
  return <Dialog open onOpenChange={(v) => !v && !replace.isPending && onClose()}>
    <DialogContent
      title={t.replaceTitle(memberName(member))} description={t.replaceBody} className="sm:max-w-md" onCloseAutoFocus={restoreFocus}
      onOpenAutoFocus={(event) => { event.preventDefault(); document.getElementById('cluster-replace-node')?.focus() }}
      footer={<><Button onClick={onClose} disabled={replace.isPending}>{T.common.cancel}</Button><Button type="submit" form="cluster-replace" variant="primary" loading={replace.isPending}>{t.replace}</Button></>}
    >
      <form id="cluster-replace" className="flex flex-col gap-4" onKeyDown={submitOnEnter} onSubmit={(e) => { e.preventDefault(); if (!replace.isPending) replace.mutate() }}>
        <Field label={t.replaceNode} htmlFor="cluster-replace-node">
          <NativeSelect id="cluster-replace-node" value={node} disabled={replace.isPending} onChange={(e) => { setNode(e.target.value); replace.reset() }}>
            <option value="">{t.sameNode(memberName(member))}</option>
            {targets.map((n) => <option key={n.id} value={n.id}>{n.region === undefined ? n.name : `${n.name} · ${n.region || t.noRegion}`}</option>)}
          </NativeSelect>
        </Field>
        {replace.error && <Callout tone="danger">{clusterError(T, replace.error)}</Callout>}
      </form>
    </DialogContent>
  </Dialog>
}

function ChangeCopies({ ctx, cluster, onClose }: { ctx: StorageContext; cluster: ClusterView; onClose: () => void }) {
  const T = useT()
  const t = T.storage.cluster
  const restoreFocus = useStorageReturnFocus()
  const refresh = useClusterRefresh(ctx)
  const [copies, setCopies] = React.useState(cluster.replicas)
  const options = replicaOptions(cluster.members.length)
  // The server needs the whole member set again: it only adds nodes to a superset of the current ones.
  const save = useMutation({
    mutationFn: () => storageApi.setCluster(ctx, { nodes: cluster.members.map((m) => m.node_id), replicas: copies, allow_stretch: cluster.allow_stretch || undefined }),
    onSuccess: async () => { await refresh(); onClose(); toast(t.copiesSaved) },
  })
  return <Dialog open onOpenChange={(v) => !v && !save.isPending && onClose()}>
    <DialogContent
      title={t.copiesTitle} description={t.copiesBody} className="sm:max-w-md" onCloseAutoFocus={restoreFocus}
      onOpenAutoFocus={(event) => { event.preventDefault(); document.getElementById('cluster-copies')?.focus() }}
      footer={<><Button onClick={onClose} disabled={save.isPending}>{T.common.cancel}</Button><Button type="submit" form="cluster-copies-form" variant="primary" loading={save.isPending} disabled={copies === cluster.replicas}>{t.apply}</Button></>}
    >
      <form id="cluster-copies-form" className="flex flex-col gap-4" onKeyDown={submitOnEnter} onSubmit={(e) => { e.preventDefault(); if (!save.isPending && copies !== cluster.replicas) save.mutate() }}>
        <Field label={t.replicas} htmlFor="cluster-copies" hint={t.replicasHint}>
          <NativeSelect id="cluster-copies" value={String(copies)} disabled={save.isPending} onChange={(e) => { setCopies(Number(e.target.value)); save.reset() }}>
            {options.map((n) => <option key={n} value={n}>{t.copies(n)}</option>)}
          </NativeSelect>
        </Field>
        {save.error && <Callout tone="danger">{clusterError(T, save.error)}</Callout>}
      </form>
    </DialogContent>
  </Dialog>
}

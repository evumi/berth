import * as React from 'react'
import { useMutation, useQuery } from '@tanstack/react-query'
import { Archive, Trash2, Undo2 } from 'lucide-react'
import { q } from '@/lib/queries'
import { cn, fmtBytes } from '@/lib/utils'
import { storageApi, type StorageArchive, type StorageCluster as ClusterView, type StorageContext, type StorageTransfer, type StorageView } from '@/lib/storage'
import {
  archiveCanDelete, archiveCanRollback, archiveLeft, boundApps, CONVERGED_MB, CONVERGED_OBJECTS, canMigrate, clampReplicas, defaultReplicas,
  formBody, memberName, memberTone, MIGRATION_STAGES, nextWizardStep, prevWizardStep, projectNameMatches, regionSpread, replicaOptions, selectionIssue,
  stageState, toggleNode, transferCounts, transferRatio, WIZARD_STEPS, wizardCanContinue, type ClusterNode, type WizardStep,
} from '@/lib/storage-cluster'
import { fmtDateTime, useLang, useT } from '@/i18n'
import { Dot } from './common'
import { ConfirmDialog } from './confirm'
import { SEC_BODY, SEC_HEAD, SwitchRow } from './project-settings'
import { ClusterHead, clusterError, submitOnEnter, useClusterRefresh } from './storage-cluster-parts'
import { Button, Spinner } from './ui/button'
import { Card, CardBody, CardHeader } from './ui/card'
import { Dialog, DialogContent } from './ui/dialog'
import { Callout, toast } from './ui/feedback'
import { Checkbox, Field, Input, NativeSelect } from './ui/input'

/**
 * Moving single-node storage into a cluster (docs/proposals/multi-node-object-storage.md §2.7).
 * Owners start it from a wizard; the current storage keeps serving while the new cluster fills, the
 * switch happens by itself, and the old storage stays as an archive that can be rolled back to or
 * deleted. Every call is the project's, so none names an environment. Mutations disable their
 * buttons while they run and show their errors inline.
 */

function useFmtInt() {
  const lang = useLang()
  return (n: number) => n.toLocaleString(lang === 'zh' ? 'zh-CN' : 'en-US')
}

// ---------- Offering the migration ----------

/** The collapsed row of single-node storage; owners open the wizard from it. */
export function MigrationEntry({ ctx, view, isOwner }: { ctx: StorageContext; view: StorageView; isOwner: boolean }) {
  const t = useT().storage.cluster
  const [open, setOpen] = React.useState(false)
  if (!canMigrate(view)) return null
  return <Card data-testid="storage-migrate-entry">
    <ClusterHead
      description={<>{t.migrate.entryBody}{!isOwner && <span className="mt-1 block">{t.migrate.ownersOnly}</span>}</>}
      actions={isOwner && <Button size="sm" onClick={() => setOpen(true)}>{t.migrate.entry}</Button>}
    />
    {open && <MigrateWizard ctx={ctx} view={view} onClose={() => setOpen(false)} />}
  </Card>
}

function MigrateWizard({ ctx, view, onClose }: { ctx: StorageContext; view: StorageView; onClose: () => void }) {
  const T = useT()
  const t = T.storage.cluster
  const m = t.migrate
  const refresh = useClusterRefresh(ctx)
  const nodes: ClusterNode[] = view.migration_nodes ?? []
  const [step, setStep] = React.useState<WizardStep>('nodes')
  const [selected, setSelected] = React.useState<string[]>([])
  const [replicas, setReplicas] = React.useState<number | null>(null)
  const [stretch, setStretch] = React.useState(false)
  const [ack, setAck] = React.useState(false)
  const count = selected.length
  const size = Math.max(count, 3)
  const copies = clampReplicas(replicas ?? defaultReplicas(size), size)
  const spread = regionSpread(nodes, selected)
  const issue = selectionIssue(count)
  const apps = boundApps(view)
  const start = useMutation({
    mutationFn: () => storageApi.migrate(ctx, formBody(nodes, selected, copies, stretch)),
    // Close only once the view shows the migration, so the entry never lingers beside it.
    onSuccess: async () => { await refresh(); onClose(); toast(m.started) },
  })
  const last = step === 'confirm'
  const index = WIZARD_STEPS.indexOf(step)
  const canGo = wizardCanContinue(step, count, ack)
  function submit(event: React.FormEvent) {
    event.preventDefault()
    if (start.isPending || !canGo) return
    if (last) start.mutate()
    else { start.reset(); setStep(nextWizardStep(step)) }
  }
  const names = selected.map((id) => nodes.find((n) => n.id === id)?.name ?? id)
  return <Dialog open onOpenChange={(v) => !v && !start.isPending && onClose()}>
    <DialogContent
      title={m.wizardTitle} description={`${m.stepOf(index + 1, WIZARD_STEPS.length)} · ${m.steps[step]}`} className="sm:max-w-lg" dismissible={!start.isPending}
      footer={<>
        {index === 0 ? <Button onClick={onClose} disabled={start.isPending}>{T.common.cancel}</Button> : <Button onClick={() => { start.reset(); setStep(prevWizardStep(step)) }} disabled={start.isPending}>{m.back}</Button>}
        <Button type="submit" form="migrate-wizard" variant="primary" loading={start.isPending} disabled={!canGo} data-testid="migrate-next">{last ? m.start : m.next}</Button>
      </>}
    >
      <form id="migrate-wizard" noValidate className="flex flex-col gap-4" onSubmit={submit} onKeyDown={submitOnEnter} data-testid="migrate-wizard">
        {step === 'nodes' && <fieldset className="flex min-w-0 flex-col gap-1.5">
          <legend className="mb-1.5 flex w-full items-baseline justify-between gap-2 text-base font-medium text-title">
            {t.nodes}
            <span className="font-desc text-sm font-normal text-description" aria-live="polite">{t.picked(count)}</span>
          </legend>
          <p className="font-desc text-sm text-description">{m.nodesBody}</p>
          {nodes.length ? <ul className="divide-y divide-border-light">
            {nodes.map((n) => {
              const checked = selected.includes(n.id)
              return <li key={n.id}>
                <label className="flex min-h-10 cursor-pointer items-center gap-3 py-2">
                  <Checkbox checked={checked} disabled={!checked && count >= 5} onChange={() => { setSelected((cur) => toggleNode(cur, n.id)); start.reset() }} />
                  <span className="min-w-0 flex-1 break-all text-base text-title">{n.name}</span>
                  <span className="shrink-0 font-desc text-sm text-description">{n.region === undefined ? '' : n.region || t.noRegion}</span>
                </label>
              </li>
            })}
          </ul> : <p className="font-desc text-sm text-description">{t.noNodes}</p>}
          <p className="font-desc text-sm text-description">{issue === 'four' ? t.fourNodes : issue && count ? t.needNodes : t.nodesHint}</p>
        </fieldset>}
        {step === 'copies' && <>
          <p className="font-desc text-sm text-description">{m.copiesBody}</p>
          <Field label={t.replicas} htmlFor="migrate-replicas" hint={t.replicasHint}>
            <NativeSelect id="migrate-replicas" className="sm:max-w-48" value={String(copies)} onChange={(e) => setReplicas(Number(e.target.value))}>
              {replicaOptions(size).map((n) => <option key={n} value={n}>{t.copies(n)}</option>)}
            </NativeSelect>
          </Field>
          {spread !== 'single' && <SwitchRow id="migrate-stretch" label={t.stretch} hint={t.stretchHint} checked={stretch} onChange={setStretch} />}
        </>}
        {step === 'confirm' && <>
          <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1 text-base">
            <dt className="text-description">{m.summaryNodes}</dt><dd className="min-w-0 break-words text-title" data-testid="migrate-summary-nodes">{names.join(', ')}</dd>
            <dt className="text-description">{m.summaryCopies}</dt><dd className="text-title">{t.copies(copies)}</dd>
            {spread !== 'single' && stretch && <><dt className="text-description">{m.summaryStretch}</dt><dd className="text-title">{T.common.yes}</dd></>}
          </dl>
          <div className="flex flex-col gap-2">
            <p className="text-base font-medium text-title">{m.confirmIntro}</p>
            <ul className="flex list-disc flex-col gap-1.5 pl-5 font-desc text-sm text-subtitle marker:text-description">
              <li>{m.pointServing}</li>
              <li data-testid="migrate-point-apps">{m.pointApps(apps)}</li>
              <li data-testid="migrate-point-urls">{m.pointUrls}</li>
              <li>{m.pointArchive}</li>
              <li>{m.pointQuota}</li>
            </ul>
          </div>
          <label className="flex cursor-pointer items-start gap-3 text-base text-title">
            <Checkbox className="mt-0.5" checked={ack} disabled={start.isPending} onChange={(e) => setAck(e.target.checked)} data-testid="migrate-ack" />
            <span>{m.ack}</span>
          </label>
        </>}
        {start.error && <Callout tone="danger">{clusterError(T, start.error)}</Callout>}
      </form>
    </DialogContent>
  </Dialog>
}

// ---------- A migration in progress ----------

function Bar({ ratio, label }: { ratio: number | null; label: string }) {
  return <div className="h-1.5 w-full overflow-hidden rounded-full bg-fill-weak" role="progressbar" aria-label={label} aria-valuemin={0} aria-valuemax={100} aria-valuenow={ratio === null ? undefined : Math.round(ratio * 100)}>
    <div className={cn('h-full rounded-full bg-primary transition-[width]', ratio === null && 'w-1/3 animate-pulse')} style={ratio === null ? undefined : { width: `${ratio * 100}%` }} />
  </div>
}

/** The step, pass and counts of a copy between two storages; a migration and a rollback show the same. */
function TransferDetails({ transfer, label }: { transfer: StorageTransfer; label: string }) {
  const m = useT().storage.cluster.migrate
  const fmt = useFmtInt()
  const counts = transferCounts(transfer)
  const ratio = transferRatio(transfer)
  const first = transfer.step === 'copying' && transfer.pass === 1
  return <div className="mt-1.5 flex flex-col gap-1.5" data-testid="transfer-details">
    {first && <Bar ratio={ratio} label={label} />}
    <p className="font-desc text-sm text-description" data-testid="transfer-counts">
      {m.pass(transfer.pass)} · {m.copied(fmt(counts.objects), fmtBytes(counts.bytes))}
      {first && transfer.objects_scanned > 0 && <> · {m.scanned(fmt(transfer.pass_objects_copied), fmt(transfer.objects_scanned))}</>}
    </p>
    {!first && transfer.pass > 1 && <p className="font-desc text-sm text-description" data-testid="transfer-last">{m.lastPass(fmt(transfer.last_pass_objects), fmtBytes(transfer.last_pass_bytes))}</p>}
    {!first && <p className="font-desc text-sm text-description">{m.switchRule(CONVERGED_OBJECTS, CONVERGED_MB)}</p>}
  </div>
}

export function MigrationPanel({ ctx, view, cluster, migration, isOwner }: { ctx: StorageContext; view: StorageView; cluster: ClusterView; migration: StorageTransfer; isOwner: boolean }) {
  const T = useT()
  const t = T.storage.cluster
  const m = t.migrate
  const refresh = useClusterRefresh(ctx)
  const [cancelling, setCancelling] = React.useState(false)
  const retry = useMutation({
    mutationFn: () => storageApi.retryMigration(ctx),
    onSuccess: async () => { await refresh(); toast(m.retried) },
  })
  const cancel = useMutation({
    mutationFn: () => storageApi.cancelMigration(ctx),
    onSuccess: async () => { await refresh(); setCancelling(false); toast(m.cancelled) },
  })
  const note = cluster.operation?.error
  return <>
    <Card data-testid="storage-migration">
      <ClusterHead description={m.servingNote} actions={isOwner && <Button size="sm" disabled={retry.isPending} onClick={() => setCancelling(true)} data-testid="migration-cancel">{m.cancel}</Button>} />
      <CardBody className={`${SEC_BODY} flex flex-col gap-4`}>
        <div className="flex flex-col gap-0.5">
          <p className="text-base font-medium text-title">{m.progressTitle}</p>
        </div>
        <ol aria-label={m.progressTitle} className="flex flex-col gap-3" role="status" aria-live="polite" data-testid="migration-stages">
          {MIGRATION_STAGES.map((stage) => {
            const state = stageState(migration.step, stage)
            return <li key={stage} className="flex items-start gap-2.5" data-stage={stage} data-state={state}>
              <span className="mt-1.5 shrink-0"><Dot tone={state === 'done' ? 'ok' : state === 'current' ? (migration.failed ? 'danger' : 'progress') : 'neutral'} pulse={state === 'current' && !migration.failed} /></span>
              <div className="min-w-0 flex-1">
                <p className={cn('text-base', state === 'pending' ? 'text-description' : 'font-medium text-title')}>{m.stage[stage]}</p>
                {state === 'current' && <>
                  {!migration.failed && <p className="font-desc text-sm text-description">{m.stageHint[stage]}</p>}
                  {stage !== 'forming' && <TransferDetails transfer={migration} label={m.stage[stage]} />}
                  {note && !migration.failed && <p className="mt-1 break-words font-desc text-sm text-description">{note}</p>}
                </>}
              </div>
            </li>
          })}
        </ol>
        {migration.failed && <Callout tone="danger" title={m.failed} action={isOwner && <Button size="sm" loading={retry.isPending} onClick={() => { if (!retry.isPending) retry.mutate() }} data-testid="migration-retry">{m.retry}</Button>}>
          {m.failedBody}{migration.error && <span className="mt-1 block break-words">{migration.error}</span>}
        </Callout>}
        {retry.error && <Callout tone="danger">{clusterError(T, retry.error)}</Callout>}
        {cluster.last_error && !migration.failed && <p className="font-desc text-sm text-description">{cluster.last_error}</p>}
        <ul aria-label={t.members} className="divide-y divide-border-light" data-testid="cluster-members">
          {cluster.members.map((member) => <li key={member.service_id} className="flex items-center gap-2 py-2 first:pt-0 last:pb-0">
            <Dot tone={memberTone[member.status]} pulse={memberTone[member.status] === 'progress'} />
            <span className="min-w-0 break-all text-base text-title">{memberName(member)}</span>
            <span className="font-desc text-sm text-description">{t.memberStatus[member.status] ?? member.status}</span>
          </li>)}
        </ul>
      </CardBody>
    </Card>
    <ConfirmDialog open={cancelling} onOpenChange={(v) => { if (!v) { setCancelling(false); cancel.reset() } }} danger title={m.cancelTitle} body={m.cancelBody} confirmLabel={m.cancel} loading={cancel.isPending} onConfirm={() => cancel.mutate()}>
      {cancel.error && <Callout tone="danger">{clusterError(T, cancel.error)}</Callout>}
    </ConfirmDialog>
    {view.archive && <ArchiveCard ctx={ctx} archive={view.archive} isOwner={isOwner} />}
  </>
}

// ---------- The archive ----------

function TypeNameDialog({ title, body, name, action, danger, pending, error, onSubmit, onClose }: {
  title: React.ReactNode; body: React.ReactNode; name: string; action: React.ReactNode; danger?: boolean; pending: boolean; error: unknown; onSubmit: () => void; onClose: () => void
}) {
  const T = useT()
  const a = T.storage.cluster.archive
  const [typed, setTyped] = React.useState('')
  const ok = projectNameMatches(typed, name)
  return <Dialog open onOpenChange={(v) => !v && !pending && onClose()}>
    <DialogContent
      title={title} description={body} className="sm:max-w-md" dismissible={!pending}
      onOpenAutoFocus={(event) => { event.preventDefault(); document.getElementById('archive-confirm')?.focus() }}
      footer={<><Button onClick={onClose} disabled={pending}>{T.common.cancel}</Button><Button type="submit" form="archive-confirm-form" variant={danger ? 'danger' : 'primary'} loading={pending} disabled={!ok} data-testid="archive-confirm-submit">{action}</Button></>}
    >
      <form id="archive-confirm-form" className="flex flex-col gap-3" onSubmit={(e) => { e.preventDefault(); if (!pending && ok) onSubmit() }}>
        <Field label={a.typeName(name)} htmlFor="archive-confirm">
          <Input id="archive-confirm" className="font-mono" value={typed} autoComplete="off" spellCheck={false} disabled={pending} onChange={(e) => setTyped(e.target.value)} />
        </Field>
        {error ? <Callout tone="danger">{clusterError(T, error)}</Callout> : null}
      </form>
    </DialogContent>
  </Dialog>
}

/** The storage the last switch retired: how long it is kept, what it holds, and the owner's two ways out of it. */
export function ArchiveCard({ ctx, archive, isOwner }: { ctx: StorageContext; archive: StorageArchive; isOwner: boolean }) {
  const T = useT()
  const a = T.storage.cluster.archive
  const m = T.storage.cluster.migrate
  const lang = useLang()
  const refresh = useClusterRefresh(ctx)
  const project = useQuery(q.project(ctx.org, ctx.project))
  const name = project.data?.name ?? ''
  const [action, setAction] = React.useState<'rollback' | 'delete' | null>(null)
  const retry = useMutation({
    mutationFn: () => storageApi.rollbackArchive(ctx, name),
    onSuccess: async () => { await refresh(); toast(m.retried) },
    onError: (e) => toast(clusterError(T, e), 'danger'),
  })
  const rollback = useMutation({
    mutationFn: () => storageApi.rollbackArchive(ctx, name),
    onSuccess: async () => { await refresh(); setAction(null); toast(a.rollbackStarted) },
  })
  const remove = useMutation({
    mutationFn: () => storageApi.deleteArchive(ctx, name),
    onSuccess: async () => { await refresh(); setAction(null); toast(a.deleted) },
  })
  const left = archiveLeft(archive.expires_at, Date.now())
  const parts = [a.kind[archive.kind], archive.members > 0 ? a.members(archive.members) : '', archive.standbys > 0 ? a.standbys(archive.standbys) : ''].filter(Boolean)
  const rolling = archive.status === 'rolling_back'
  const rb = archive.rollback
  const close = () => { setAction(null); rollback.reset(); remove.reset() }
  return <>
    <Card data-testid="storage-archive">
      <CardHeader
        className={SEC_HEAD} icon={<Archive />} title={a.title}
        description={<span title={fmtDateTime(lang, archive.expires_at)} data-testid="archive-left">{left.expired ? a.expired : a.left(left.days, left.hours)}</span>}
        actions={isOwner && !rolling && <div className="flex items-center gap-1">
          <Button size="sm" disabled={!archiveCanRollback(archive) || !name} onClick={() => setAction('rollback')} data-testid="archive-rollback"><Undo2 />{a.rollback}</Button>
          <Button size="sm" variant="ghost" disabled={!archiveCanDelete(archive) || !name} onClick={() => setAction('delete')} data-testid="archive-delete"><Trash2 />{a.delete}</Button>
        </div>}
      />
      <CardBody className={`${SEC_BODY} flex flex-col gap-3`}>
        <p className="font-desc text-sm text-description" data-testid="archive-body">{a.body(parts.join(' · '), archive.nodes.join(', '))}</p>
        {archive.status === 'finishing' && <div className="flex items-start gap-2.5" role="status"><Spinner className="mt-0.5 shrink-0 text-description" /><p className="font-desc text-sm text-description">{a.finishing}</p></div>}
        {rolling && rb && <div role="status" aria-live="polite" data-testid="archive-rollback-progress">
          <p className="flex items-center gap-2 text-base font-medium text-title">
            {!rb.failed && <Spinner className="shrink-0 text-description" />}
            {rb.failed ? a.rollbackFailed : a.rollingBack} · <span className="font-normal text-description">{T.storage.cluster.step[rb.step] ?? rb.step}</span>
          </p>
          <TransferDetails transfer={rb} label={a.rollingBack} />
          {rb.failed && <Callout className="mt-2" tone="danger" title={a.rollbackFailed} action={isOwner && <Button size="sm" loading={retry.isPending} onClick={() => { if (!retry.isPending) retry.mutate() }}>{m.retry}</Button>}>
            {a.rollbackFailedBody}{rb.error && <span className="mt-1 block break-words">{rb.error}</span>}
          </Callout>}
          {rb.failed && isOwner && <Button className="mt-2" size="sm" variant="ghost" disabled={!archiveCanDelete(archive) || !name} onClick={() => setAction('delete')}><Trash2 />{a.delete}</Button>}
        </div>}
        {archive.error && <p className="font-desc text-sm text-danger-fg">{archive.error}</p>}
      </CardBody>
    </Card>
    {action === 'rollback' && <TypeNameDialog title={a.rollbackTitle} body={a.rollbackBody} name={name} action={a.rollbackAction} pending={rollback.isPending} error={rollback.error} onSubmit={() => rollback.mutate()} onClose={close} />}
    {action === 'delete' && <TypeNameDialog title={a.deleteTitle} body={a.deleteBody} name={name} action={a.deleteAction} danger pending={remove.isPending} error={remove.error} onSubmit={() => remove.mutate()} onClose={close} />}
  </>
}

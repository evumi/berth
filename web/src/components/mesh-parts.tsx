import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Check } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { MESH_STEPS, knownReasonText, meshRestarting, reasonText, type MeshNodeRef, type MeshOperation, type MeshReason, type MeshStatus } from '@/lib/mesh'
import { cn } from '@/lib/utils'
import { errorText, useT } from '@/i18n'
import { ConfirmDialog } from './confirm'
import { Button, Spinner } from './ui/button'
import { Callout, toast } from './ui/feedback'

/** The mesh's status. `restarting`: the set-up restarts the panel, so failed polls are expected. */
export function useMesh(enabled: boolean) {
  const qc = useQueryClient()
  const query = useQuery({ ...q.mesh(), enabled })
  const restarting = meshRestarting(query.data, query.isError)
  const was = React.useRef(false)
  React.useEffect(() => {
    // Everything on the page failed or went stale while the panel was away.
    if (was.current && !restarting) void qc.invalidateQueries()
    was.current = restarting
  }, [restarting, qc])
  return { status: query.data, pending: enabled && query.isPending, stale: query.isError && !restarting, restarting, error: query.error, refetch: query.refetch }
}

/** Why the mesh API refused a call, in the page's language when it knows the reason. */
export function meshErrorText(t: ReturnType<typeof useT>, e: unknown): string {
  return (e instanceof ApiError && e.reason && knownReasonText(t.mesh, e.reason)) || errorText(t, e)
}

/** Runs one call of the mesh API; its answer is the new status. */
export function useMeshRun() {
  const t = useT()
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (v: { call: () => Promise<MeshStatus>; done?: string }) => v.call(),
    onSuccess: async (status, v) => {
      // A poll that was already on its way would put the old status back.
      await qc.cancelQueries({ queryKey: qk.mesh })
      qc.setQueryData(qk.mesh, status)
      if (v.done) toast(v.done)
    },
    onError: (e) => {
      toast(meshErrorText(t, e), 'danger')
      // A refusal usually means this page is behind.
      void qc.invalidateQueries({ queryKey: qk.mesh })
    },
  })
}

export function useNodeNames() {
  const t = useT()
  return (nodes: readonly MeshNodeRef[] | null | undefined) => t.mesh.nodeNames((nodes ?? []).map((n) => n.name || n.id))
}

export function MeshReasonList({ reasons }: { reasons: readonly MeshReason[] }) {
  const t = useT()
  return (
    <ul className="list-disc pl-4" data-testid="mesh-reasons">
      {reasons.map((r, i) => (
        <li key={`${r.code}:${i}`} data-code={r.code}>{reasonText(t.mesh, r)}</li>
      ))}
    </ul>
  )
}

/** The steps of the running operation. `away`: the panel itself is restarting. */
export function MeshProgress({ op, away, className }: { op: MeshOperation; away?: boolean; className?: string }) {
  const t = useT()
  const m = t.mesh
  const steps = MESH_STEPS[op.kind] ?? []
  // Seen last before the panel went away, whichever step that was.
  const now = steps.indexOf(away ? 'restart' : op.step)
  return (
    <div className="flex min-w-0 flex-col gap-2" data-testid="mesh-progress" data-kind={op.kind} data-step={op.step}>
      <div role="status" className="flex flex-wrap items-center gap-2 text-base font-medium text-title">
        <Spinner className="shrink-0" />
        {away ? m.restarting : (m.op.running[op.kind] ?? op.kind)}
        {!away && <span className="sr-only">{m.op.steps[op.kind]?.[op.step] ?? op.step}</span>}
        {op.from && op.to && <span className="font-mono text-sm font-normal text-subtitle">{op.from} → {op.to}</span>}
      </div>
      <ol className={cn('grid gap-x-6', className)}>
        {steps.map((step, i) => {
          const done = i < now
          const active = i === now
          return (
            <li key={step} aria-current={active ? 'step' : undefined} className="flex min-w-0 items-center gap-3 py-2 text-sm">
              <span
                className={cn(
                  'grid size-6 shrink-0 place-items-center rounded-full text-xs tabular-nums',
                  done ? 'bg-success-bg text-success-fg' : active ? 'bg-primary text-on-primary' : 'bg-fill text-description',
                )}
              >
                {done ? <Check className="size-3.5" aria-hidden /> : i + 1}
              </span>
              <span className={cn('min-w-0', active ? 'font-medium text-title' : done ? 'text-subtitle' : 'text-description')}>{m.op.steps[op.kind]?.[step] ?? step}</span>
            </li>
          )
        })}
      </ol>
    </div>
  )
}

/** How the last operation ended when that still needs a look. */
export function MeshOutcome({ op, rollback, busy, onRollback }: { op: MeshOperation; rollback: string; busy?: boolean; onRollback: () => void }) {
  const t = useT()
  const m = t.mesh
  const names = useNodeNames()
  const missing = op.missing_nodes ?? []
  return (
    <div data-testid="mesh-outcome" data-state={op.state}>
      <Callout
        tone={op.state === 'failed' ? 'danger' : 'warn'}
        title={op.state === 'done' ? m.op.missingTitle : (m.op.failed[op.kind] ?? op.kind)}
        action={rollback && <Button size="sm" disabled={busy} onClick={onRollback}>{m.updates.rollback}</Button>}
      >
        {op.state === 'rolled_back' && <p>{m.op.rolledBack}</p>}
        {op.error && <p className="font-mono text-xs">{op.error}</p>}
        {missing.length > 0 && <p>{m.op.missing(names(missing))}</p>}
      </Callout>
    </div>
  )
}

export type MeshInterruption = 'upgrade' | 'rollback' | 'restart'

/** Confirms an operation that takes Headscale away for a moment, and says who notices. */
export function MeshInterruptDialog({ kind, status: s, onClose }: { kind: MeshInterruption | null; status: MeshStatus; onClose: () => void }) {
  const t = useT()
  const m = t.mesh
  const names = useNodeNames()
  const run = useMeshRun()
  // The closing animation still shows the last question.
  const [shown, setShown] = React.useState<MeshInterruption>('restart')
  if (kind && kind !== shown) setShown(kind)
  const relayed = s.upgrade.relayed_nodes ?? []
  const text = {
    upgrade: { title: m.updates.upgradeTitle(s.upgrade.target), label: m.updates.confirm, call: api.upgradeMesh },
    rollback: { title: m.updates.rollbackTitle(s.upgrade.previous), label: m.updates.rollback, call: api.rollbackMesh },
    restart: { title: m.restartTitle, label: m.restart, call: api.restartMesh },
  }[shown]
  const points = [m.impact.direct, ...(relayed.length ? [m.impact.relayed(names(relayed))] : []), m.impact.joins, ...(shown === 'upgrade' ? [m.impact.rollback] : [])]
  return (
    <ConfirmDialog
      open={!!kind}
      onOpenChange={(o) => !o && onClose()}
      title={text.title}
      confirmLabel={text.label}
      loading={run.isPending}
      onConfirm={() => run.mutate({ call: text.call }, { onSettled: onClose })}
    >
      <ul className="flex list-disc flex-col gap-1 pl-4 font-desc text-base text-subtitle" data-testid="mesh-impact">
        {points.map((p) => <li key={p}>{p}</li>)}
      </ul>
    </ConfirmDialog>
  )
}

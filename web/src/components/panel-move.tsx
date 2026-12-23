import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ArrowRightLeft } from 'lucide-react'
import { api } from '@/lib/api'
import { qk } from '@/lib/queries'
import { useT } from '@/i18n'
import type { BerthNode, PanelMoveStatus } from '@/lib/types'
import { toastError } from './toast-error'
import { SEC_BODY, SEC_HEAD } from './project-settings'
import { Button } from './ui/button'
import { Badge } from './ui/badge'
import { Card, CardBody, CardHeader } from './ui/card'
import { Checkbox, Field, Input, NativeSelect } from './ui/input'
import { Callout, toast } from './ui/feedback'

/** Nodes that may be the destination: online, on the mesh. The panel refuses the rest with the reason. */
export function moveTargets(nodes: readonly BerthNode[]): BerthNode[] {
  return nodes.filter((n) => n.status === 'online' && !!n.backend_ip && !n.backend_ip.startsWith('127.') && (n.offline_state ?? '') === '')
}

export interface PanelMoveViewProps {
  status: PanelMoveStatus
  nodes: readonly BerthNode[]
  target: string
  confirm: string
  force: boolean
  busy?: boolean
  onTarget: (id: string) => void
  onConfirm: (text: string) => void
  onForce: (on: boolean) => void
  onStart: () => void
  onSwitch: () => void
  onCancel: () => void
  onComplete: () => void
}

function Warnings({ items, title }: { items: readonly string[]; title: string }) {
  if (!items.length) return null
  return (
    <Callout tone="warn" title={title}>
      <ul className="list-disc pl-4" data-testid="panel-move-warnings">
        {items.map((w) => (
          <li key={w}>{w}</li>
        ))}
      </ul>
    </Callout>
  )
}

/** The panel move card: choose a destination, watch the node prepare itself, switch, and finish on the new panel. */
export function PanelMoveView(p: PanelMoveViewProps) {
  const t = useT()
  const m = t.panelMove
  const { status } = p
  const move = status.move
  const targets = moveTargets(p.nodes)
  const body = () => {
    if (!move) {
      return (
        <>
          <p className="font-desc text-sm text-subtitle">{m.scope}</p>
          {status.blockers.length > 0 && (
            <Callout tone="danger" title={m.blockersBefore}>
              <ul className="list-disc pl-4" data-testid="panel-move-blockers-before">
                {status.blockers.map((b) => (
                  <li key={b}>{b}</li>
                ))}
              </ul>
            </Callout>
          )}
          <Warnings items={status.warnings} title={m.warnings} />
          {targets.length === 0 ? (
            <Callout tone="info">{m.noTargets}</Callout>
          ) : (
            <div className="flex flex-wrap items-end gap-3">
              <Field label={m.target} htmlFor="panel-move-target" className="min-w-56 flex-1">
                <NativeSelect id="panel-move-target" value={p.target} disabled={p.busy} onChange={(e) => p.onTarget(e.target.value)} data-testid="panel-move-target">
                  <option value="">{m.choose}</option>
                  {targets.map((n) => (
                    <option key={n.id} value={n.id}>
                      {n.name || n.id}
                      {n.region ? ` · ${n.region}` : ''}
                    </option>
                  ))}
                </NativeSelect>
              </Field>
              <Button type="button" variant="primary" disabled={!p.target} loading={p.busy} onClick={p.onStart} data-testid="panel-move-start">
                {m.start}
              </Button>
            </div>
          )}
        </>
      )
    }
    if (status.role === 'destination') {
      const back = status.nodes.filter((n) => n.connected).length
      return (
        <>
          <Warnings items={status.warnings} title={m.afterMove} />
          <Callout tone="warn" title={m.promotedTitle}>
            <span className="block">{m.promoted}</span>
            <span className="mt-1 block font-medium" data-testid="panel-move-reconnected">{m.reconnected(back, status.nodes.length)}</span>
            <span className="mt-2 block">
              <Button type="button" size="sm" variant="primary" loading={p.busy} onClick={p.onComplete} data-testid="panel-move-complete">
                {m.complete}
              </Button>
            </span>
          </Callout>
        </>
      )
    }
    const ready = status.blockers.length === 0
    return (
      <>
        <div className="flex flex-wrap items-center gap-2">
          <Badge tone="warn">{m.phases[move.phase] ?? move.phase}</Badge>
          <span className="font-mono text-base text-title" data-testid="panel-move-target-name">{move.target_node_name}</span>
          <span className="font-desc text-xs text-description">{move.grpc_endpoint}</span>
        </div>
        {status.headscale_down && (
          <Callout tone="danger" title={m.headscaleDown}>
            <span data-testid="panel-move-headscale-down">{status.headscale_down}</span>
          </Callout>
        )}
        <p className="font-desc text-sm text-subtitle" data-testid="panel-move-target-step" data-step={status.target_step ?? ''}>
          {m.targetStep(m.targetSteps[status.target_step ?? ''] ?? m.targetSteps[''] ?? '')}
          {status.target_error ? ` ${status.target_error}` : ''}
        </p>
        <div data-testid="panel-move-readiness">
          <h3 className="mb-1.5 text-base font-medium text-title">{m.readiness}</h3>
          <ul className="flex flex-col gap-1 font-desc text-sm text-subtitle">
            <li>{m.standby(m.standbyStates[status.standby ?? ''] ?? status.standby ?? '-')}</li>
            {status.registry && (
              <li data-testid="panel-move-registry" data-state={status.registry.state}>
                {m.registry(m.registryStates[status.registry.state] ?? status.registry.state, status.registry.tags, (status.registry.bytes_copied / (1 << 20)).toFixed(1))}
              </li>
            )}
            {!!status.registry?.images_left_behind?.length && (
              <li className="text-warning-fg" data-testid="panel-move-registry-left-behind">
                {m.registryLeftBehind(status.registry.images_left_behind_count ?? status.registry.images_left_behind.length)}
                <ul className="mt-1 list-disc pl-4 font-mono text-xs [overflow-wrap:anywhere]">
                  {status.registry.images_left_behind.map((x) => <li key={x}>{x}</li>)}
                </ul>
              </li>
            )}
            {move.headscale && (
              <li data-testid="panel-move-headscale" data-state={status.headscale?.state ?? ''}>
                {m.headscale(m.headscaleStates[status.headscale?.state ?? ''] ?? status.headscale?.state ?? '')}
                {status.headscale?.error ? ` ${status.headscale.error}` : ''}
              </li>
            )}
            {status.nodes.map((n) => (
              <li key={n.id} data-testid="panel-move-node" data-ready={n.connected && n.knows_new_panel && n.endpoints_supported && n.epoch_supported}>
                <span className="font-mono text-title">{n.name || n.id}</span>{' '}
                {!n.connected ? m.nodeOffline : !n.endpoints_supported || !n.epoch_supported ? m.nodeOld : n.knows_new_panel ? m.nodeOk : m.nodeWaiting}
              </li>
            ))}
          </ul>
          {ready ? (
            <p className="mt-2 font-desc text-sm text-success-fg">{m.ready}</p>
          ) : (
            <Callout tone="warn" title={m.blockers} className="mt-2">
              <ul className="list-disc pl-4">
                {status.blockers.map((b) => (
                  <li key={b}>{b}</li>
                ))}
              </ul>
            </Callout>
          )}
        </div>
        <Warnings items={status.warnings} title={m.warnings} />
        <Callout tone="danger" title={m.switchTitle}>
          <span className="block">{m.switchWarn}</span>
          <div className="mt-2 flex flex-col gap-2">
            <Field label={m.confirm(move.target_node_name)} htmlFor="panel-move-confirm">
              <Input id="panel-move-confirm" value={p.confirm} autoComplete="off" disabled={p.busy} onChange={(e) => p.onConfirm(e.target.value)} data-testid="panel-move-confirm" />
            </Field>
            {!ready && (
              <label className="flex cursor-pointer items-start gap-2 font-desc text-sm text-subtitle">
                <Checkbox className="mt-0.5" checked={p.force} onChange={(e) => p.onForce(e.target.checked)} data-testid="panel-move-force" />
                {m.force}
              </label>
            )}
            <div className="flex flex-wrap justify-end gap-2">
              <Button type="button" variant="ghost" disabled={p.busy} onClick={p.onCancel} data-testid="panel-move-cancel">
                {m.cancel}
              </Button>
              <Button type="button" variant="danger" disabled={p.confirm !== move.target_node_name || (!ready && !p.force)} loading={p.busy} onClick={p.onSwitch} data-testid="panel-move-switch">
                {m.switch}
              </Button>
            </div>
          </div>
        </Callout>
      </>
    )
  }
  return (
    <Card>
      <CardHeader className={SEC_HEAD} icon={<ArrowRightLeft />} title={m.title} description={m.description} />
      <CardBody className={`${SEC_BODY} flex flex-col gap-4`} data-testid="panel-move">
        {body()}
      </CardBody>
    </Card>
  )
}

/** Nodes page, platform admins: move the panel to another node. */
export function PanelMoveCard({ nodes }: { nodes: BerthNode[] }) {
  const t = useT()
  const qc = useQueryClient()
  const [target, setTarget] = React.useState('')
  const [confirm, setConfirm] = React.useState('')
  const [force, setForce] = React.useState(false)
  const status = useQuery({
    queryKey: qk.panelMove,
    queryFn: api.panelMove,
    retry: false,
    refetchInterval: (q) => (q.state.data?.move ? 3_000 : 30_000),
  })
  const refresh = () => {
    void qc.invalidateQueries({ queryKey: qk.panelMove })
    void qc.invalidateQueries({ queryKey: qk.panelEndpoints })
    void qc.invalidateQueries({ queryKey: qk.panelBackends })
  }
  const done = (text: string) => () => {
    setConfirm('')
    setForce(false)
    toast(text)
    refresh()
  }
  const start = useMutation({
    mutationFn: () => api.startPanelMove(target),
    onSuccess: () => {
      setTarget('')
      toast(t.panelMove.started)
      refresh()
    },
    onError: (e) => toastError(t, e),
  })
  const doSwitch = useMutation({ mutationFn: () => api.switchPanelMove({ confirm, force }), onSuccess: done(t.panelMove.switched), onError: (e) => toastError(t, e) })
  const cancel = useMutation({
    mutationFn: api.cancelPanelMove,
    onSuccess: done(t.panelMove.cancelled),
    onError: (e) => toastError(t, e),
  })
  const complete = useMutation({ mutationFn: api.completePanelMove, onSuccess: done(t.panelMove.completed), onError: (e) => toastError(t, e) })
  if (!status.data) return null
  return (
    <PanelMoveView
      status={status.data}
      nodes={nodes}
      target={target}
      confirm={confirm}
      force={force}
      busy={start.isPending || doSwitch.isPending || cancel.isPending || complete.isPending}
      onTarget={setTarget}
      onConfirm={setConfirm}
      onForce={setForce}
      onStart={() => start.mutate()}
      onSwitch={() => doSwitch.mutate()}
      onCancel={() => cancel.mutate()}
      onComplete={() => complete.mutate()}
    />
  )
}

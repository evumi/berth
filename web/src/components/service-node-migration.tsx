import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ArrowRightLeft } from 'lucide-react'
import { api } from '@/lib/api'
import { qk } from '@/lib/queries'
import { formatBytes } from '@/lib/edge-cache'
import { localeFor, useLang, useT } from '@/i18n'
import type { Messages } from '@/i18n/zh'
import type { Environment, MigrationNode, Service, ServiceMigration, ServiceMigrationsView } from '@/lib/types'
import { toastError } from './toast-error'
import { SettingsCard } from './settings-card'
import { Button } from './ui/button'
import { Badge } from './ui/badge'
import { Field, Input, NativeSelect } from './ui/input'
import { Callout, toast } from './ui/feedback'

type M = Messages['nodeMigration']

/** The API's zero time ("0001-01-01T00:00:00Z") means unset. */
const isSet = (t: string | undefined) => !!t && !t.startsWith('0001-')
export const isMoving = (v: ServiceMigrationsView | undefined) => !!v?.migrations.some((m) => m.state === 'moving')

function nodeLabel(nodes: MigrationNode[], id: string) {
  const n = nodes.find((x) => x.id === id)
  return n ? n.name || n.id : id
}

/** What happened to the volumes the move left on the old node. */
export function sourceNote(m: M, mig: ServiceMigration, fmt: (iso: string) => string): string | null {
  if (mig.state !== 'done') return mig.state === 'failed' && mig.phase === 'switched' ? m.sourceKept : null
  if (isSet(mig.source_removed_at)) return m.sourceRemoved
  return isSet(mig.source_cleanup_at) ? m.keptUntil(fmt(mig.source_cleanup_at)) : m.sourceKept
}

export interface NodeMigrationViewProps {
  serviceName: string
  view: ServiceMigrationsView
  target: string
  confirm: string
  starting?: boolean
  formatTime: (iso: string) => string
  onTarget: (id: string) => void
  onConfirm: (text: string) => void
  onStart: () => void
}

/** The move-to-another-node card: where the volumes are, the destination, what the move costs, and its history. */
export function NodeMigrationView(p: NodeMigrationViewProps) {
  const t = useT()
  const m = t.nodeMigration
  const { view } = p
  const current = view.nodes.find((n) => n.current)
  const targets = view.nodes.filter((n) => !n.current)
  const moving = isMoving(view)
  const ready = !!p.target && p.confirm === p.serviceName && !moving
  const canMove = !!current && targets.some((n) => n.eligible)
  return (
    <SettingsCard
      icon={<ArrowRightLeft />}
      title={m.title}
      description={m.description}
      footer={
        canMove ? (
          <>
            <span className="hidden sm:block" />
            <Button type="button" variant="primary" disabled={!ready} loading={p.starting} onClick={p.onStart} data-testid="node-migration-start">
              {m.start}
            </Button>
          </>
        ) : undefined
      }
    >
      <div className="flex flex-col gap-4" data-testid="node-migration">
        {current ? (
          <p className="font-desc text-sm text-subtitle" data-testid="node-migration-current">{m.current(current.name || current.id, current.region || m.noRegion)}</p>
        ) : (
          <Callout tone="info">{m.notDeployed}</Callout>
        )}
        {current && !targets.some((n) => n.eligible) && <Callout tone="warn">{m.noTargets}</Callout>}
        {canMove && (
          <>
            <Callout tone="warn" title={m.downtimeTitle}>
              <span className="block">{m.downtime}</span>
              <span className="mt-1 block">{m.retention(view.retention_hours)} {m.regionNote}</span>
            </Callout>
            <div className="grid gap-4 sm:grid-cols-2">
              <Field label={m.target} htmlFor="node-migration-target">
                <NativeSelect id="node-migration-target" value={p.target} disabled={moving || p.starting} onChange={(e) => p.onTarget(e.target.value)} data-testid="node-migration-target">
                  <option value="">{m.choose}</option>
                  {targets.map((n) => (
                    <option key={n.id} value={n.id} disabled={!n.eligible}>
                      {m.nodeOption(n.name || n.id, n.region || m.noRegion)}
                      {n.eligible ? '' : ` · ${n.reason === 'arch_mismatch' ? m.archMismatch(n.arch ?? '', view.image_arch ?? '') : m.unavailable}`}
                    </option>
                  ))}
                </NativeSelect>
              </Field>
              <Field label={m.confirm(p.serviceName)} htmlFor="node-migration-confirm">
                <Input id="node-migration-confirm" value={p.confirm} disabled={moving || p.starting} autoComplete="off" onChange={(e) => p.onConfirm(e.target.value)} data-testid="node-migration-confirm" />
              </Field>
            </div>
            {targets.some((n) => n.reason === 'arch_mismatch') && (
              <p className="font-desc text-sm text-subtitle" data-testid="node-migration-arch">
                {m.archMismatchNote(targets.filter((n) => n.reason === 'arch_mismatch').map((n) => n.name || n.id).join(', '), view.image_arch ?? '')}
              </p>
            )}
            {(() => {
              const chosen = targets.find((n) => n.id === p.target)
              return chosen && chosen.dns_cross_region?.length ? (
                <Callout tone="warn">
                  <span data-testid="node-migration-dns">{m.dnsCrossRegion(chosen.dns_cross_region.join(', '), (chosen.dns_recommended ?? []).join(', '))}</span>
                </Callout>
              ) : null
            })()}
          </>
        )}
        {view.migrations.length > 0 && (
          <div className="border-t border-border-light pt-4" data-testid="node-migration-history">
            <h3 className="mb-2 text-base font-medium text-title">{m.history}</h3>
            <ul className="divide-y divide-border-light border-t border-border-light">
              {view.migrations.map((mig) => {
                const note = sourceNote(m, mig, p.formatTime)
                return (
                  <li key={mig.id} className="py-3 last:pb-0" data-testid="node-migration-item" data-state={mig.state}>
                    <div className="flex flex-wrap items-center gap-2">
                      <Badge tone={mig.state === 'done' ? 'ok' : mig.state === 'failed' ? 'danger' : 'warn'}>{m.states[mig.state] ?? mig.state}</Badge>
                      <span className="font-mono text-base text-title">{m.route(nodeLabel(view.nodes, mig.from_node_id), nodeLabel(view.nodes, mig.to_node_id))}</span>
                      <span className="font-desc text-xs tabular-nums text-description">{p.formatTime(mig.created_at)}</span>
                    </div>
                    {mig.state === 'moving' && <p className="mt-1 font-desc text-sm text-subtitle">{m.phases[mig.phase] ?? mig.phase}</p>}
                    {mig.state === 'moving' && mig.phase === 'copying' && !!mig.copied_bytes && (
                      <p className="mt-1 font-desc text-sm tabular-nums text-subtitle" data-testid="node-migration-copied">{m.copied(formatBytes(mig.copied_bytes))}</p>
                    )}
                    {mig.reason && <p className="mt-1 font-desc text-sm text-subtitle [overflow-wrap:anywhere]">{mig.reason}</p>}
                    {note && <p className="mt-1 font-desc text-xs text-description">{note}</p>}
                  </li>
                )
              })}
            </ul>
          </div>
        )}
      </div>
    </SettingsCard>
  )
}

/** Service settings, platform admins: move a service with volumes to a chosen node. Nothing is shown for a service without volumes. */
export function ServiceNodeMigration({ org, svc, env }: { org: string; svc: Service; env: Environment }) {
  const t = useT()
  const lang = useLang()
  const qc = useQueryClient()
  const [target, setTarget] = React.useState('')
  const [confirm, setConfirm] = React.useState('')
  const view = useQuery({
    queryKey: qk.nodeMigrations(org, svc.id, env.id),
    queryFn: () => api.nodeMigrations(org, svc.id, env.id),
    retry: false,
    // A running move changes by the second; otherwise node availability is enough.
    refetchInterval: (q) => (isMoving(q.state.data) ? 2_000 : 30_000),
  })
  const moving = isMoving(view.data)
  const wasMoving = React.useRef(false)
  React.useEffect(() => {
    // The move changed where the service runs and maybe its regions: refresh what shows them.
    if (wasMoving.current && !moving) void qc.invalidateQueries({ queryKey: ['org', org, 'service', svc.id] })
    wasMoving.current = moving
  }, [moving, org, svc.id, qc])
  const start = useMutation({
    mutationFn: () => api.migrateService(org, svc.id, { environment_id: env.id, node_id: target, confirm }),
    onSuccess: () => {
      setTarget('')
      setConfirm('')
      toast(t.nodeMigration.started)
      void qc.invalidateQueries({ queryKey: qk.nodeMigrations(org, svc.id, env.id) })
    },
    onError: (e) => toastError(t, e),
  })
  if (!view.data || !view.data.has_volumes) return null
  const fmt = new Intl.DateTimeFormat(localeFor(lang), { dateStyle: 'medium', timeStyle: 'short' })
  return (
    <NodeMigrationView
      serviceName={svc.name}
      view={view.data}
      target={target}
      confirm={confirm}
      starting={start.isPending}
      formatTime={(iso) => fmt.format(new Date(iso))}
      onTarget={setTarget}
      onConfirm={setConfirm}
      onStart={() => start.mutate()}
    />
  )
}

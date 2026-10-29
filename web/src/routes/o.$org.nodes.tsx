import * as React from 'react'
import { createFileRoute } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Activity, AlertTriangle, Globe, PenLine, Plus, Server, ShieldCheck, Shuffle, Terminal, Trash2 } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { BerthNode, JoinTokenResult } from '@/lib/types'
import { useLang, useT, fmtDateTime, relTime } from '@/i18n'
import { toastError, useMe } from '@/components/shell'
import { ErrorState, NodeStatusBadge, PageHeader } from '@/components/common'
import { CodeBlock } from '@/components/code-block'
import { NodeResourcePanel, resourceCPU, resourceMemory } from '@/components/resources'
import { ConfirmDialog } from '@/components/confirm'
import { NodeMemoryBar, NodeMemoryDialog } from '@/components/node-memory'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, Tile } from '@/components/ui/card'
import { DataTable, TableSkeleton, columnHelper } from '@/components/ui/data-table'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Switch, Tooltip } from '@/components/ui/menu'
import { Field, Input } from '@/components/ui/input'
import { Callout, EmptyState, toast } from '@/components/ui/feedback'

export const Route = createFileRoute('/o/$org/nodes')({
  component: NodesPage,
})

const col = columnHelper<BerthNode>()

function RoleBadges({ n }: { n: BerthNode }) {
  const t = useT()
  return (
    <>
      {n.ingress && (
        <Tooltip content={t.nodes.roleHints.ingress}>
          <Badge tone="neutral" tabIndex={0}>
            <Globe />
            {t.nodes.roles.ingress}
          </Badge>
        </Tooltip>
      )}
      {n.worker && (
        <Tooltip content={t.nodes.roleHints.worker}>
          <Badge tone="outline" tabIndex={0}>
            {t.nodes.roles.worker}
          </Badge>
        </Tooltip>
      )}
    </>
  )
}

function NodeAddresses({ n }: { n: BerthNode }) {
  const t = useT()
  return <dl className="grid min-w-0 grid-cols-[max-content_minmax(0,1fr)] gap-x-2 gap-y-1 text-xs leading-5">
    <dt className="whitespace-nowrap font-desc text-description">{t.nodes.backendIp}</dt>
    <dd className="min-w-0 break-all font-mono text-title">{n.backend_ip || '—'}</dd>
    {(n.public_address || n.public_ip) && <>
      <dt className="whitespace-nowrap font-desc text-description">{t.nodes.publicIp}</dt>
      <dd className="flex min-w-0 flex-wrap items-center gap-x-1.5 gap-y-1">
        <span className="min-w-0 break-all font-mono text-subtitle">{n.public_address || n.public_ip}</span>
        {n.public_address && <Badge tone="outline" className="h-4 px-1 text-[10px]">{t.nodes.publicAddressSet}</Badge>}
      </dd>
    </>}
  </dl>
}

function IsolationBadge({ n }: { n: BerthNode }) {
  const t = useT()
  return n.runsc ? (
    <Tooltip content={t.nodes.gvisorHint}>
      <Badge tone="outline" tabIndex={0}>
        <ShieldCheck />
        {t.nodes.gvisor}
      </Badge>
    </Tooltip>
  ) : (
    <Tooltip content={t.nodes.noGvisorHint}>
      <Badge tone="neutral" tabIndex={0}>
        {t.nodes.noGvisor}
      </Badge>
    </Tooltip>
  )
}

function RelayedBadge() {
  const t = useT()
  return (
    <Tooltip content={t.nodes.relayedHint}>
      <Badge tone="warn" tabIndex={0}>
        <Shuffle />
        {t.nodes.relayed}
      </Badge>
    </Tooltip>
  )
}

/**
 * A friendly title and fix for a node warning. The server's sentence is always shown too (it is
 * the source of truth and may carry a reason); known ones only get a translated headline.
 */
function warningInfo(t: ReturnType<typeof useT>, w: string): { title: string; fix: string } {
  const k = t.nodes.warn
  if (w.startsWith('Mesh traffic is relayed')) return k.relayed
  if (w.startsWith('gVisor (runsc) is not installed')) return k.noRunsc
  if (w.startsWith('Container network isolation is not enforced')) return k.noIsolation
  return k.other
}

function NodeWarnings({ nodes }: { nodes: BerthNode[] }) {
  const t = useT()
  const withWarnings = nodes.filter((n) => n.warnings?.length)
  const total = withWarnings.reduce((s, n) => s + n.warnings!.length, 0)
  if (!total) return null
  return (
    <div className="overflow-hidden rounded-lg border border-warning-border bg-warning-bg" data-testid="node-warnings">
      <div className="flex items-center gap-2 px-4 pb-1 pt-3 text-base font-medium text-warning-fg">
        <AlertTriangle className="size-4" />
        {t.nodes.warn.heading(total)}
      </div>
      <ul className="flex flex-col gap-2 p-2">
        {withWarnings.map((n) => (
          <li
            key={n.id}
            className="flex flex-col gap-3 rounded-md border border-border-light bg-surface-medium p-3 sm:flex-row sm:gap-4"
          >
            <span className="flex shrink-0 items-center gap-2 self-start sm:w-40">
              <Tile sm>
                <Server />
              </Tile>
              <span className="truncate font-mono text-sm font-medium text-title">{n.name}</span>
            </span>
            <ul className="flex min-w-0 flex-1 flex-col divide-y divide-border-light">
              {n.warnings!.map((w) => {
                const info = warningInfo(t, w)
                return (
                  <li key={w} className="py-2.5 first:pt-0 last:pb-0 sm:first:pt-1">
                    <div className="text-base font-medium text-title">{info.title}</div>
                    <p className="mt-0.5 font-desc text-base text-subtitle">{info.fix}</p>
                    <p className="mt-1.5 rounded-sm bg-fill-weak px-2 py-1 font-mono text-xs text-description [overflow-wrap:anywhere]">
                      {w}
                    </p>
                  </li>
                )
              })}
            </ul>
          </li>
        ))}
      </ul>
    </div>
  )
}

/** A summary tile (the portal's `.sum` card). */
function Sum({ icon, label, value }: { icon: React.ReactNode; label: string; value: React.ReactNode }) {
  return (
    <Card className="flex shrink-0 snap-start flex-col gap-0.5 px-4 py-3.5 max-sm:basis-[76%]">
      <div className="flex items-center gap-1.5 text-sm font-medium text-subtitle [&_svg]:size-4 [&_svg]:text-description">
        {icon}
        {label}
      </div>
      <div className="mt-1 text-2xl font-medium tabular-nums text-title">{value}</div>
    </Card>
  )
}

function NodesPage() {
  const t = useT()
  const lang = useLang()
  const qc = useQueryClient()
  const me = useMe()
  // GET /nodes is platform-admin only; nobody else should poll it every 15 s for a 403.
  const nodes = useQuery({ ...q.nodes(), retry: false, enabled: me.platform_admin })
  const [adding, setAdding] = React.useState(false)
  const [removing, setRemoving] = React.useState<BerthNode | null>(null)
  const [editing, setEditing] = React.useState<BerthNode | null>(null)
  const [memoryOf, setMemoryOf] = React.useState<BerthNode | null>(null)
  const del = useMutation({
    mutationFn: (n: BerthNode) => api.deleteNode(n.id),
    onSuccess: () => void qc.invalidateQueries({ queryKey: qk.nodes }),
    onError: (e) => toastError(t, e),
    onSettled: () => setRemoving(null),
  })

  const columns = React.useMemo(
    () => [
      col.accessor('name', {
        header: t.nodes.columns.name,
        cell: (c) => {
          const n = c.row.original
          return (
            <div className="flex min-w-0 items-start gap-3">
              <Tile sm>
                <Server />
              </Tile>
              <div className="min-w-0">
                <div className="flex min-h-8 flex-wrap items-center gap-x-2 gap-y-1">
                  <span className="truncate font-mono text-sm font-medium text-title">{n.name}</span>
                  {n.mesh_relayed && <RelayedBadge />}
                  {!!n.warnings?.length && (
                    <Tooltip content={n.warnings.map((w) => warningInfo(t, w).title).join(' · ')}>
                      <Badge tone="warn" tabIndex={0} aria-label={t.nodes.warn.count(n.warnings.length)}>
                        <AlertTriangle />
                        {n.warnings.length}
                      </Badge>
                    </Tooltip>
                  )}
                </div>
                <div className="node-compact-facts mt-2 flex-col gap-2">
                  <div className="flex flex-wrap items-center gap-1.5">
                    <NodeStatusBadge status={n.status} />
                    <RoleBadges n={n} />
                    <IsolationBadge n={n} />
                  </div>
                  <NodeAddresses n={n} />
                  <div>
                    <p className="font-desc text-xs text-description">
                      {n.cpu_milli > 0 ? resourceCPU(n.cpu_milli) : t.resources.unknown} · {n.memory_mb > 0 ? resourceMemory(n.memory_mb) : t.resources.unknown} · v{n.version}
                    </p>
                    <NodeMemoryBar node={n} onOpen={() => setMemoryOf(n)} />
                  </div>
                  <p className="font-desc text-xs text-description">{n.last_seen && !n.last_seen.startsWith('0001-') ? t.nodes.lastSeen(relTime(lang, n.last_seen)) : t.nodes.neverSeen}</p>
                </div>
              </div>
            </div>
          )
        },
      }),
      col.accessor('status', {
        header: t.nodes.columns.status,
        cell: (c) => {
          const n = c.row.original
          return (
            <div className="flex flex-col items-start gap-1">
              <NodeStatusBadge status={n.status} />
              <span className="whitespace-nowrap font-desc text-xs text-description" title={n.last_seen && !n.last_seen.startsWith('0001-') ? fmtDateTime(lang, n.last_seen) : undefined}>
                {n.last_seen && !n.last_seen.startsWith('0001-') ? t.nodes.lastSeen(relTime(lang, n.last_seen)) : t.nodes.neverSeen}
              </span>
            </div>
          )
        },
      }),
      col.display({
        id: 'roles',
        header: t.nodes.columns.roles,
        cell: (c) => (
          <div className="flex flex-col items-start gap-1.5">
            <RoleBadges n={c.row.original} />
          </div>
        ),
      }),
      col.display({
        id: 'isolation',
        header: t.nodes.columns.isolation,
        cell: (c) => <IsolationBadge n={c.row.original} />,
      }),
      col.display({
        id: 'address',
        header: t.nodes.columns.address,
        cell: (c) => <NodeAddresses n={c.row.original} />,
      }),
      col.display({
        id: 'resources',
        header: t.nodes.columns.resources,
        cell: (c) => (
          <div className="whitespace-nowrap font-desc text-xs text-subtitle tabular-nums">
            {c.row.original.cpu_milli > 0 ? resourceCPU(c.row.original.cpu_milli) : t.resources.unknown} · {c.row.original.memory_mb > 0 ? resourceMemory(c.row.original.memory_mb) : t.resources.unknown}
            <div className="mt-0.5 font-mono text-description">v{c.row.original.version}</div>
            <NodeMemoryBar node={c.row.original} onOpen={() => setMemoryOf(c.row.original)} />
          </div>
        ),
      }),
      col.display({
        id: 'actions',
        header: '',
        cell: (c) => (
          <div className="flex items-center gap-0.5">
            <Tooltip content={t.nodes.editPublicAddress(c.row.original.name)}>
              <Button size="icon-sm" variant="ghost" aria-label={t.nodes.editPublicAddress(c.row.original.name)} onClick={() => setEditing(c.row.original)}>
                <PenLine />
              </Button>
            </Tooltip>
            <Button size="icon-sm" variant="danger-ghost" aria-label={`${t.common.remove} ${c.row.original.name}`} onClick={() => setRemoving(c.row.original)}>
              <Trash2 />
            </Button>
          </div>
        ),
      }),
    ],
    [t, lang],
  )

  const forbidden = !me.platform_admin || (nodes.error instanceof ApiError && (nodes.error.status === 403 || nodes.error.status === 404))
  const items = nodes.data?.items ?? []
  const online = items.filter((n) => n.status === 'online').length
  const ingress = items.filter((n) => n.ingress).length

  return (
    <>
      <PageHeader
        title={t.nodes.title}
        description={t.nodes.subtitle}
        actions={
          !forbidden && (
            <Button variant="primary" onClick={() => setAdding(true)}>
              <Plus />
              {t.nodes.add}
            </Button>
          )
        }
      />
      {forbidden ? (
        <EmptyState icon={Server} title={t.nodes.forbidden} />
      ) : nodes.isError ? (
        <ErrorState error={nodes.error} onRetry={() => nodes.refetch()} />
      ) : (
        <div className="flex flex-col gap-6">
          {items.length > 0 && (
            <div
              className="-mx-4 flex snap-x snap-mandatory scroll-px-4 gap-2 overflow-x-auto px-4 scrollbar-none sm:mx-0 sm:grid sm:grid-cols-3 sm:gap-3 sm:overflow-visible sm:px-0"
              data-testid="node-summary"
            >
              <Sum icon={<Server />} label={t.nav.nodes} value={`${items.length} ${t.nodes.summary.total}`} />
              <Sum icon={<Activity />} label={t.nodeStatus.online} value={`${online} / ${items.length}`} />
              <Sum icon={<Globe />} label={t.nodes.roles.ingress} value={`${ingress} ${t.nodes.summary.ingress}`} />
            </div>
          )}
          <NodeResourcePanel />
          {items.length > 0 && <NodeWarnings nodes={items} />}
          {items.length === 1 && <Callout title={t.nodes.singleTitle}>{t.nodes.singleBody}</Callout>}
          <Card className="min-w-0" data-testid="nodes-list">
            {nodes.isPending ? (
              <TableSkeleton rows={3} cols={5} />
            ) : items.length === 0 ? (
              <div>
                <EmptyState
                  icon={Server}
                  title={t.nodes.emptyTitle}
                  body={t.nodes.emptyBody}
                  action={
                    <Button variant="primary" onClick={() => setAdding(true)}>
                      <Plus />
                      {t.nodes.add}
                    </Button>
                  }
                />
              </div>
            ) : (
              <DataTable
                className="nodes-table"
                columns={columns}
                data={items}
                getRowId={(n) => n.id}
                meta={{
                  name: { className: 'node-name-cell' },
                  status: { className: 'node-detail-cell w-32' },
                  roles: { className: 'node-detail-cell w-24' },
                  isolation: { className: 'node-detail-cell w-28' },
                  address: { className: 'node-detail-cell w-56' },
                  resources: { className: 'node-detail-cell w-36' },
                  actions: { className: 'w-20 whitespace-nowrap' },
                }}
              />
            )}
          </Card>
        </div>
      )}
      <AddNodeDialog open={adding} onOpenChange={setAdding} />
      <PublicAddressDialog node={editing} onClose={() => setEditing(null)} />
      <NodeMemoryDialog node={memoryOf} onClose={() => setMemoryOf(null)} />
      <ConfirmDialog
        open={!!removing}
        onOpenChange={(o) => !o && setRemoving(null)}
        title={t.common.remove}
        body={removing ? t.nodes.removeConfirm(removing.name) : ''}
        danger
        confirmLabel={t.common.remove}
        loading={del.isPending}
        onConfirm={() => removing && del.mutate(removing)}
      />
    </>
  )
}

function AddNodeDialog({ open, onOpenChange }: { open: boolean; onOpenChange: (v: boolean) => void }) {
  const t = useT()
  const lang = useLang()
  const qc = useQueryClient()
  const [ingress, setIngress] = React.useState(false)
  const [result, setResult] = React.useState<JoinTokenResult | null>(null)
  const gen = useMutation({
    mutationFn: (withIngress: boolean) => api.createJoinToken(withIngress),
    // The result is the one-time join command with its token.
    gcTime: 0,
    onSuccess: (r) => {
      setResult(r)
      // The new node shows up as soon as its agent enrolls.
      void qc.invalidateQueries({ queryKey: qk.nodes })
    },
    onError: (e) => {
      if (!(e instanceof ApiError && e.code === 'unavailable')) toastError(t, e)
    },
  })
  const unavailable = gen.error instanceof ApiError && gen.error.code === 'unavailable'
  React.useEffect(() => {
    // The command is shown once: forget it as soon as the dialog closes.
    if (!open) {
      setResult(null)
      setIngress(false)
      gen.reset()
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open])
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        title={t.nodes.addTitle}
        description={t.nodes.addBody}
        className="sm:max-w-xl"
        footer={
          result ? (
            <Button variant="primary" onClick={() => onOpenChange(false)}>
              {t.common.done}
            </Button>
          ) : (
            <>
              <Button onClick={() => onOpenChange(false)}>{t.common.cancel}</Button>
              <Button variant="primary" loading={gen.isPending} disabled={unavailable} onClick={() => gen.mutate(ingress)}>
                {t.nodes.generate}
              </Button>
            </>
          )
        }
      >
        <div className="flex flex-col gap-4">
          <label className="flex cursor-pointer items-start justify-between gap-4 rounded-lg border border-border-light bg-fill-weak p-4 transition-colors hover:bg-fill">
            <span>
              <span className="block text-base font-medium text-title">{t.nodes.ingress}</span>
              <span className="mt-0.5 block font-desc text-sm text-description">{t.nodes.ingressHint}</span>
            </span>
            <Switch
              checked={ingress}
              onCheckedChange={(v) => {
                setIngress(v)
                // The role is baked into the token: a changed choice needs a new command.
                if (result) gen.mutate(v)
              }}
              disabled={gen.isPending}
              aria-label={t.nodes.ingress}
            />
          </label>
          {unavailable && (
            <Callout tone="warn" title={t.nodes.enrollUnavailableTitle}>
              {t.nodes.enrollUnavailableBody}
            </Callout>
          )}
          {result ? (
            <div className="flex flex-col gap-3 animate-fade-in">
              <CodeBlock
                code={result.command}
                language="bash"
                tone="terminal"
                wrap
                copyLabel={t.common.copy}
                testId="node-install-command"
                label={
                  <>
                    <Terminal />
                    root@new-node:~#
                  </>
                }
              />
              <Callout tone="warn" title={t.nodes.shownOnce}>
                {t.nodes.expires(fmtDateTime(lang, result.expires_at))}
              </Callout>
            </div>
          ) : (
            !unavailable && (
              <ul className="flex flex-col gap-2 font-desc text-sm text-subtitle">
                {t.nodes.requirements.map((r) => (
                  <li key={r} className="flex gap-2.5">
                    <span className="mt-2 size-1 shrink-0 rounded-full bg-description" />
                    {r}
                  </li>
                ))}
              </ul>
            )
          )}
        </div>
      </DialogContent>
    </Dialog>
  )
}

/** A platform admin's public address for a node (IP or DNS name); empty uses the detected IP. */
function PublicAddressDialog({ node, onClose }: { node: BerthNode | null; onClose: () => void }) {
  const t = useT()
  const qc = useQueryClient()
  const [value, setValue] = React.useState('')
  const [error, setError] = React.useState<string | undefined>()
  React.useEffect(() => {
    if (node) {
      setValue(node.public_address ?? '')
      setError(undefined)
    }
  }, [node])
  const save = useMutation({
    mutationFn: () => api.setNodePublicAddress(node!.id, value.trim()),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: qk.nodes })
      toast(t.nodes.publicAddressSaved)
      onClose()
    },
    onError: (e) => {
      if (e instanceof ApiError && e.field === 'public_address') setError(t.nodes.publicAddressInvalid)
      else toastError(t, e)
    },
  })
  return (
    <Dialog open={!!node} onOpenChange={(o) => !o && onClose()}>
      <DialogContent
        title={node ? t.nodes.publicAddressTitle(node.name) : ''}
        description={t.nodes.publicAddressBody}
        footer={
          <>
            <Button onClick={onClose}>{t.common.cancel}</Button>
            <Button variant="primary" loading={save.isPending} onClick={() => save.mutate()}>
              {t.common.save}
            </Button>
          </>
        }
      >
        <form
          onSubmit={(e) => {
            e.preventDefault()
            save.mutate()
          }}
        >
          <Field label={t.nodes.publicAddressLabel} htmlFor="node-public-address" error={error} hint={t.nodes.publicAddressDetected(node?.public_ip ?? '')}>
            <Input
              id="node-public-address"
              className="font-mono text-sm"
              value={value}
              placeholder={t.nodes.publicAddressPlaceholder}
              aria-invalid={!!error || undefined}
              autoComplete="off"
              spellCheck={false}
              onChange={(e) => {
                setValue(e.target.value)
                setError(undefined)
              }}
            />
          </Field>
        </form>
      </DialogContent>
    </Dialog>
  )
}

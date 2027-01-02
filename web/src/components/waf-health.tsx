import * as React from 'react'
import { useQuery } from '@tanstack/react-query'
import { useT } from '@/i18n'
import { q as queries } from '@/lib/queries'
import { wafAPI } from '@/lib/waf'
import { bodyRange, formatMs, formatQuantiles, isTimeoutOutcome, outcomeRows, type WAFBodyCount, type WAFHealthSummary, type WAFQuantiles, type WAFServiceHealth } from '@/lib/waf-traffic'
import { ErrorState } from './common'
import { useNodeList, useNodeName } from './waf-ip-blocks'
import { Badge } from './ui/badge'
import { Button } from './ui/button'
import { DataTable, columnHelper } from './ui/data-table'
import { Dialog, DialogContent } from './ui/dialog'
import { Skeleton } from './ui/feedback'

const col = columnHelper<WAFServiceHealth>()
const num = 'text-sm tabular-nums text-body'

/** What inspections took per service in the last hour, and why some did not finish. */
export function WAFHealth({ org, project }: { org: string; project: string }) {
  const T = useT(), t = T.extensions.waf.traffic.health, w = T.extensions.waf.project
  const health = useQuery({ queryKey: ['waf-health', org, project], queryFn: () => wafAPI.health(org, project), refetchInterval: 30000 })
  const services = useQuery(queries.services(org, project))
  const envs = useQuery(queries.environments(org, project))
  const nodeName = useNodeName(), nodeList = useNodeList()
  const [openID, setOpenID] = React.useState<string>()
  const serviceName = (id: string) => services.data?.items.find((s) => s.id === id)?.name ?? (services.data ? w.unknown : id)
  const envName = (id: string) => envs.data?.items.find((e) => e.id === id)?.name ?? (envs.data ? w.unknown : id)
  if (health.isPending) return <Skeleton className="h-40 w-full rounded" />
  if (health.isError && !health.data) return <ErrorState error={health.error} onRetry={() => health.refetch()} />
  const { items, window_minutes, outcomes, nodes_without_timings: silent } = health.data!
  const rowID = (r: WAFServiceHealth) => `${r.service_id}/${r.environment_id}`
  const opened = items.find((r) => rowID(r) === openID)
  const name = (r: WAFServiceHealth) => `${serviceName(r.service_id)} · ${envName(r.environment_id)}`
  const columns = [
    col.accessor('service_id', { header: t.service, cell: (c) => <Button type="button" variant="link" className="h-auto whitespace-normal px-0 text-left text-sm no-underline hover:underline">{name(c.row.original)}</Button> }),
    col.accessor('requests', { header: t.requests, cell: (c) => <span className={num}>{c.getValue().toLocaleString()}</span> }),
    col.accessor('total_ms', { header: t.total, cell: (c) => <span className={`whitespace-nowrap ${num}`}>{formatQuantiles(c.getValue())}</span> }),
    col.accessor('timeouts', { header: t.timeouts, cell: (c) => <span className={c.getValue() ? 'text-sm tabular-nums text-warning-fg' : num}>{c.getValue().toLocaleString()}</span> }),
    col.accessor('failed_open', { header: t.notInspected, cell: (c) => <NotInspected s={c.row.original} /> }),
  ]
  return <div className="flex flex-col gap-3">
    <p className="font-desc text-sm text-description">{t.intro(window_minutes)}</p>
    {silent.length > 0 && <p className="font-desc text-sm text-warning-fg" data-testid="waf-health-silent">{t.silent(nodeList(silent))}</p>}
    {items.length === 0 ? <div className="py-6 text-center"><p className="text-sm text-body">{t.empty}</p><p className="font-desc text-xs text-description">{t.emptyHint}</p></div>
      : <div data-testid="waf-health"><DataTable columns={columns} data={items} getRowId={rowID} onRowClick={(r) => setOpenID(rowID(r))}
        meta={{ timeouts: { hideOnMobile: true }, failed_open: { hideOnMobile: true } }} /></div>}
    <Dialog open={!!opened} onOpenChange={(v) => { if (!v) setOpenID(undefined) }}>
      {opened && <DialogContent className="sm:max-w-[640px]" title={name(opened)} description={`${t.requests}: ${opened.requests.toLocaleString()}`}>
        <HealthDetail health={opened} order={outcomes} nodeName={nodeName} />
      </DialogContent>}
    </Dialog>
  </div>
}

function NotInspected({ s }: { s: WAFHealthSummary }) {
  const t = useT().extensions.waf.traffic.health
  if (!s.failed_open && !s.failed_closed) return <span className={num}>0</span>
  return <span className={`block ${num}`}>
    {s.failed_open > 0 && <span className="block whitespace-nowrap">{t.passed(s.failed_open)}</span>}
    {s.failed_closed > 0 && <span className="block whitespace-nowrap">{t.refused(s.failed_closed)}</span>}
  </span>
}

const cell = 'py-1.5 pr-3 text-left last:pr-0'
function Table({ head, rows, label }: { head: string[]; rows: React.ReactNode[][]; label: string }) {
  return <div className="min-w-0 overflow-x-auto scrollbar-thin">
    <table className="w-full font-desc text-sm" aria-label={label}>
      <thead><tr className="border-b border-border-light">{head.map((h) => <th key={h} className={`${cell} text-xs font-bold text-description`}>{h}</th>)}</tr></thead>
      <tbody>{rows.map((r, i) => <tr key={i} className="border-b border-border-light last:border-0">{r.map((v, j) => <td key={j} className={`${cell} tabular-nums text-body`}>{v}</td>)}</tr>)}</tbody>
    </table>
  </div>
}

function HealthDetail({ health: h, order, nodeName }: { health: WAFServiceHealth; order: string[]; nodeName: (id: string) => string | undefined }) {
  const t = useT().extensions.waf.traffic.health
  const stages: [string, WAFQuantiles | undefined][] = [[t.stages.total, h.total_ms], [t.stages.wait, h.wait_ms], [t.stages.run, h.run_ms]]
  const reasons = outcomeRows(h.outcomes, order)
  const size = (bodies: WAFBodyCount[], i: number) => {
    const { from, to } = bodyRange(bodies, i)
    return to === 0 ? t.noBody : to === null ? t.over(from) : from === 0 ? t.upTo(to) : t.between(from, to)
  }
  const section = (title: string, children: React.ReactNode) => <section className="flex flex-col gap-1.5"><h5 className="text-sm font-medium text-title">{title}</h5>{children}</section>
  return <div className="flex flex-col gap-4">
    <Table label={t.total} head={[t.stage, 'p50', 'p95', 'p99']} rows={stages.map(([label, q]) => [label, ...(['p50', 'p95', 'p99'] as const).map((p) => (q ? `${formatMs(q[p])} ms` : '—'))])} />
    <p className="font-desc text-sm text-body">{t.timeouts}: {h.timeouts.toLocaleString()} · {t.notInspected}: {t.passed(h.failed_open)}, {t.refused(h.failed_closed)}</p>
    {section(t.reasons, reasons.length === 0 ? <p className="font-desc text-sm text-description">{t.noReasons}</p>
      : <Table label={t.reasons} head={[t.reason, t.count]} rows={reasons.map(([o, n]) => [
        <span key="o" className="flex flex-wrap items-center gap-1.5">{t.outcomes[o] ?? o}{isTimeoutOutcome(o) && <Badge tone="warn">{t.timeoutTag}</Badge>}</span>, n.toLocaleString()])} />)}
    {section(t.bodies, <Table label={t.bodies} head={[t.size, t.requests, t.timeouts]} rows={h.bodies.map((b, i) => [size(h.bodies, i), b.requests.toLocaleString(), b.timeouts.toLocaleString()])} />)}
    {h.nodes.length > 0 && section(t.nodes, <Table label={t.nodes} head={[t.node, t.requests, t.total, t.timeouts]} rows={h.nodes.map((n, i) => [nodeName(n.node) ?? `${t.node} ${i + 1}`, n.requests.toLocaleString(), formatQuantiles(n.total_ms), n.timeouts.toLocaleString()])} />)}
  </div>
}

import * as React from 'react'
import { useQuery } from '@tanstack/react-query'
import { RefreshCw } from 'lucide-react'
import { ApiError } from '@/lib/api'
import { q } from '@/lib/queries'
import { argvLine, cpuCores, imageDigest, isGvisor, memoryPercent } from '@/lib/diagnostics'
import type { DiagnosticMount, InstanceDiagnostics } from '@/lib/types'
import { fmtBytes } from '@/lib/utils'
import { fmtDateTime, relTime, useLang, useT } from '@/i18n'
import { Mono } from '@/components/common'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardHeader } from '@/components/ui/card'
import { DataTable, columnHelper } from '@/components/ui/data-table'
import { Callout, Skeleton } from '@/components/ui/feedback'

/**
 * The engine's read-only view of one running instance (GET /instances/{id}/diagnostics): state,
 * exit, image, command, mounts, ports, memory, CPU and processes. It needs nothing inside the
 * image, so it is what a terminal cannot give for an image without a shell. Fetched on demand
 * and refreshed by hand, since each read makes the node take a stats sample.
 */
export function InstanceDiagnosticsView({ org, instanceId, noShell }: { org: string; instanceId: string; noShell?: boolean }) {
  const t = useT()
  const D = t.diagnostics
  const lang = useLang()
  const query = useQuery(q.instanceDiagnostics(org, instanceId))
  const d = query.data
  return (
    <Card data-testid="instance-diagnostics">
      <CardHeader
        title={D.title}
        description={noShell ? D.noShellHint : D.description}
        actions={
          <>
            {d && <span className="font-desc text-xs text-description">{D.collected(relTime(lang, d.collected_at))}</span>}
            <Button size="sm" variant="secondary" loading={query.isFetching} onClick={() => void query.refetch()}>
              {!query.isFetching && <RefreshCw />}
              {D.refresh}
            </Button>
          </>
        }
      />
      <CardBody className="flex flex-col gap-6">
        {query.isPending ? (
          <Skeleton className="h-40 w-full rounded-xl" />
        ) : query.error ? (
          <Callout tone="danger" action={<Button size="sm" variant="secondary" onClick={() => void query.refetch()}>{t.common.retry}</Button>}>
            {loadError(D.loadErrors, query.error)}
          </Callout>
        ) : d ? (
          <DiagnosticsBody d={d} />
        ) : null}
      </CardBody>
    </Card>
  )
}

function loadError(texts: Record<string, string>, err: unknown): string {
  if (err instanceof ApiError) return texts[err.code] ?? texts.generic ?? ''
  return texts.generic ?? ''
}

function Row({ label, children, testId }: { label: string; children: React.ReactNode; testId?: string }) {
  return (
    <div className="grid gap-1 sm:grid-cols-[9rem_1fr] sm:gap-4" data-testid={testId}>
      <dt className="text-sm text-description">{label}</dt>
      <dd className="min-w-0 text-base text-title [overflow-wrap:anywhere]">{children}</dd>
    </div>
  )
}

function Section({ title, children }: { title: string; children: React.ReactNode }) {
  const id = React.useId()
  return (
    <section className="flex flex-col gap-2" aria-labelledby={id}>
      <h4 id={id} className="text-base font-medium text-title">
        {title}
      </h4>
      {children}
    </section>
  )
}

function DiagnosticsBody({ d }: { d: InstanceDiagnostics }) {
  const t = useT()
  const D = t.diagnostics
  const lang = useLang()
  const pct = memoryPercent(d)
  const digest = imageDigest(d)
  const hasCommand = (d.entrypoint?.length ?? 0) + (d.command?.length ?? 0) > 0
  const commandLeftOut = d.entrypoint === undefined && d.command === undefined
  return (
    <>
      <Section title={D.sections.state}>
        <dl className="flex flex-col gap-2.5">
          <Row label={D.state}>
            <Badge tone={d.state === 'running' ? 'ok' : d.state === 'restarting' ? 'warn' : 'neutral'}>{d.state}</Badge>
          </Row>
          <Row label={D.started}>{d.started_at ? <span className="tabular-nums">{fmtDateTime(lang, d.started_at)}</span> : D.notStarted}</Row>
          <Row label={D.restarts}>
            <span className="tabular-nums">{d.restart_count}</span>
          </Row>
          {d.exit_code !== undefined && (
            <Row label={D.lastExit} testId="diag-exit">
              <span className="tabular-nums">
                {D.exitCode(d.exit_code)}
                {d.finished_at ? ` · ${fmtDateTime(lang, d.finished_at)}` : ''}
              </span>
              {d.exit_message && <p className="mt-0.5 font-desc text-sm text-description">{d.exit_message}</p>}
            </Row>
          )}
          {d.oom_killed && (
            <Row label={D.oomKilled}>
              <span className="text-danger-fg">{D.oomYes}</span>
            </Row>
          )}
          {d.engine_error && (
            <Row label={D.engineError}>
              <Mono className="text-danger-fg">{d.engine_error}</Mono>
            </Row>
          )}
        </dl>
      </Section>

      <Section title={D.sections.image}>
        <dl className="flex flex-col gap-2.5">
          <Row label={D.reference}>
            <Mono>{d.image}</Mono>
          </Row>
          {digest && (
            <Row label={D.digest}>
              <Mono>{digest}</Mono>
            </Row>
          )}
          {d.runtime && <Row label={D.runtime}>{isGvisor(d) ? D.runtimeGvisor : d.runtime}</Row>}
        </dl>
      </Section>

      <Section title={D.sections.command}>
        {commandLeftOut ? (
          <p className="font-desc text-sm text-description">{D.commandHidden}</p>
        ) : hasCommand ? (
          <>
            <dl className="flex flex-col gap-2.5">
              {(d.entrypoint?.length ?? 0) > 0 && (
                <Row label={D.entrypoint}>
                  <Mono>{argvLine(d.entrypoint)}</Mono>
                </Row>
              )}
              {(d.command?.length ?? 0) > 0 && (
                <Row label={D.commandLabel}>
                  <Mono>{argvLine(d.command)}</Mono>
                </Row>
              )}
            </dl>
            <p className="font-desc text-xs text-description">{D.commandNote}</p>
          </>
        ) : (
          <p className="font-desc text-sm text-description">{D.commandNone}</p>
        )}
      </Section>

      <Section title={D.sections.resources}>
        <dl className="flex flex-col gap-2.5">
          <Row label={D.memory} testId="diag-memory">
            <span className="tabular-nums">
              {d.memory_usage_bytes === undefined
                ? D.unknown
                : d.memory_limit_bytes > 0 && pct !== null
                  ? D.memoryValue(fmtBytes(d.memory_usage_bytes), fmtBytes(d.memory_limit_bytes), pct)
                  : D.memoryNoLimit(fmtBytes(d.memory_usage_bytes))}
            </span>
          </Row>
          <Row label={D.cpu}>
            <span className="tabular-nums">{d.cpu_milli === undefined ? D.unknown : D.cpuValue(cpuCores(d.cpu_milli))}</span>
          </Row>
        </dl>
      </Section>

      <Section title={D.sections.mounts}>
        <Mounts mounts={d.mounts} />
      </Section>

      <Section title={D.sections.ports}>
        {d.ports.length === 0 ? (
          <p className="font-desc text-sm text-description">{D.noPorts}</p>
        ) : (
          <ul className="flex flex-col divide-y divide-border-light border-t border-border-light">
            {d.ports.map((p) => (
              <li key={`${p.container_port}/${p.protocol}`} className="flex flex-wrap items-center justify-between gap-x-3 gap-y-1 py-2.5 text-sm">
                <span className="tabular-nums text-title">
                  {p.container_port}/{p.protocol}
                </span>
                <span className="tabular-nums text-description">{p.host_port ? `${D.portHost}: ${p.host_port}` : D.notPublished}</span>
              </li>
            ))}
          </ul>
        )}
      </Section>

      <Section title={D.sections.processes}>
        <Processes d={d} />
      </Section>

      {d.notes && d.notes.some((n) => !n.startsWith('under gVisor')) && (
        <Section title={D.sections.notes}>
          <ul className="flex flex-col gap-1.5">
            {d.notes.filter((n) => !n.startsWith('under gVisor')).map((n) => (
              <li key={n}>
                <Callout tone="info">{n}</Callout>
              </li>
            ))}
          </ul>
        </Section>
      )}
    </>
  )
}

const mountCol = columnHelper<DiagnosticMount>()

function Mounts({ mounts }: { mounts: DiagnosticMount[] }) {
  const D = useT().diagnostics
  const columns = React.useMemo(
    () => [
      mountCol.display({ id: 'target', header: D.mountTarget, cell: ({ row: { original: m } }) => <Mono>{m.target}</Mono> }),
      mountCol.display({ id: 'kind', header: D.mountKind, cell: ({ row: { original: m } }) => D.kinds[m.kind] ?? m.kind }),
      mountCol.display({ id: 'name', header: D.mountName, cell: ({ row: { original: m } }) => (m.name ? <Mono className="break-all">{m.name}</Mono> : <span className="text-description">—</span>) }),
      mountCol.display({
        id: 'size',
        header: D.mountSize,
        cell: ({ row: { original: m } }) => <span className="tabular-nums">{m.size_bytes === undefined ? '—' : fmtBytes(m.size_bytes)}</span>,
      }),
      mountCol.display({ id: 'access', header: D.mountAccess, cell: ({ row: { original: m } }) => (m.read_only ? D.readOnly : D.readWrite) }),
    ],
    [D],
  )
  if (mounts.length === 0) return <p className="font-desc text-sm text-description">{D.noMounts}</p>
  return <DataTable columns={columns} data={mounts} getRowId={(m) => m.target} meta={{ kind: { hideOnMobile: true }, name: { hideOnMobile: true } }} />
}

const procCol = columnHelper<string[]>()

function Processes({ d }: { d: InstanceDiagnostics }) {
  const D = useT().diagnostics
  const titles = d.process_titles ?? []
  const columns = React.useMemo(
    () => titles.map((title, i) => procCol.display({ id: `c${i}`, header: title, cell: ({ row: { original: r } }) => <Mono className="break-all">{r[i] ?? ''}</Mono> })),
    [titles],
  )
  const rows = d.processes ?? []
  return (
    <>
      {rows.length === 0 ? (
        <p className="font-desc text-sm text-description">{D.noProcesses}</p>
      ) : (
        <DataTable columns={columns} data={rows} getRowId={(r) => r.join('\u0000')} />
      )}
      {/* the agent's own English note on this is left out: this one is translated */}
      {isGvisor(d) && <p className="font-desc text-xs text-description">{D.gvisorProcesses}</p>}
    </>
  )
}

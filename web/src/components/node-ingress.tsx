import * as React from 'react'
import { Check } from 'lucide-react'
import { cn } from '@/lib/utils'
import {
  blockingMembers,
  dnsStateTone,
  dnsSummaryTone,
  groupIngressDNS,
  lastChecked,
  migrationTargets,
  type BackendRecord,
  type IngressDNSSummary,
  type IngressInstance,
  type MigrationTarget,
} from '@/lib/ingress-dns'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { request } from '@/lib/api'
import { qk } from '@/lib/queries'
import type { BerthNode, Deployment } from '@/lib/types'
import { useIngressText } from '@/i18n/ingress'
import { useT } from '@/i18n'
import { toastError } from './toast-error'
import { Button, Spinner } from './ui/button'
import { Dialog, DialogContent } from './ui/dialog'
import { Callout } from './ui/feedback'
import { Badge } from './ui/badge'
import { CodeBlock } from './code-block'
import { ConfirmDialog } from './confirm'

type DNSRecord = BackendRecord & {
  kind: string
  type: string
  value: string
  state: string
  addresses: string[]
  check_command: string
  cloudflare_command: string
}
type IngressView = {
  node: BerthNode
  supported: boolean
  records: DNSRecord[]
  blocked: DNSRecord[]
  summary: { switchable: number; blocked: number }
  /** Absent from a panel older than the overall DNS state. */
  dns?: IngressDNSSummary
}
type MigrateResponse = {
  deployment?: Deployment
  needs_confirm?: boolean
  mode: string
}
const stages = [
  'preparing',
  'plugins',
  'routes',
  'opening',
  'verifying',
  'activating',
  'ready',
]
const terminal = ['live', 'failed', 'cancelled', 'superseded']

export function NodeIngressDialog({
  node,
  onClose,
}: {
  node: BerthNode
  onClose: () => void
}) {
  const t = useIngressText(),
    common = useT(),
    qc = useQueryClient()
  const key = ['node-ingress', node.id]
  const path = `/nodes/${encodeURIComponent(node.id)}/ingress`
  const view = useQuery({
    queryKey: key,
    queryFn: ({ signal }) => request<IngressView>(path, { signal }),
    refetchInterval: (q) => {
      const phase = q.state.data?.node.ingress_phase ?? node.ingress_phase
      return phase && !['ready', 'failed'].includes(phase) ? 2000 : false
    },
    refetchOnWindowFocus: false,
  })
  const start = useMutation({
    mutationFn: () => request(path, { method: 'POST', body: {} }),
    onSuccess: async () => {
      qc.setQueryData<IngressView>(key, (previous) =>
        previous
          ? {
              ...previous,
              node: {
                ...previous.node,
                ingress_phase: 'preparing',
                ingress_error: '',
              },
            }
          : previous,
      )
      await Promise.all([
        qc.invalidateQueries({ queryKey: key }),
        qc.invalidateQueries({ queryKey: qk.nodes }),
      ])
    },
    onError: (e) => toastError(common, e),
  })
  const check = useMutation({
    mutationFn: () =>
      request<IngressView>(`${path}/dns-check`, { method: 'POST', body: {} }),
    onSuccess: (data) => qc.setQueryData(key, data),
    onError: (e) => toastError(common, e),
  })
  const recheck = useMutation({
    mutationFn: () =>
      request<IngressView>(`${path}/recheck`, { method: 'POST', body: {} }),
    onSuccess: (data) => qc.setQueryData(key, data),
    onError: (e) => toastError(common, e),
  })
  // Migrations in flight: service key → deployment being watched. When one reaches a terminal
  // status the backends are re-checked, so the hostname moves lists on its own.
  const [migrating, setMigrating] = React.useState<
    Record<string, { target: MigrationTarget; deployment: Deployment }>
  >({})
  const [confirming, setConfirming] = React.useState<MigrationTarget | null>(
    null,
  )
  const [notice, setNotice] = React.useState<{
    tone: 'info' | 'danger'
    text: string
  } | null>(null)
  const migrate = useMutation({
    mutationFn: (target: MigrationTarget) =>
      request<MigrateResponse>(
        `/orgs/${encodeURIComponent(target.org_id)}/services/${encodeURIComponent(target.service_id)}/migrate-backend`,
        {
          method: 'POST',
          body: {
            environment_id: target.environment_id,
            confirm: target.mode === 'restart',
          },
        },
      ).then((res) => ({ target, res })),
    onSuccess: ({ target, res }) => {
      if (!res.deployment) return
      setNotice({ tone: 'info', text: t.migrateQueued(target.service) })
      setMigrating((m) => ({
        ...m,
        [targetKey(target)]: { target, deployment: res.deployment! },
      }))
    },
    onError: (e) => toastError(common, e),
  })
  const watched = Object.values(migrating)
  React.useEffect(() => {
    if (watched.length === 0) return
    let stop = false
    const tick = async () => {
      for (const w of watched) {
        try {
          const detail = await request<{ deployment: Deployment }>(
            `/orgs/${encodeURIComponent(w.target.org_id)}/deployments/${encodeURIComponent(w.deployment.id)}`,
          )
          if (stop || !terminal.includes(detail.deployment.status)) continue
          setMigrating((m) => {
            const next = { ...m }
            delete next[targetKey(w.target)]
            return next
          })
          setNotice(
            detail.deployment.status === 'live'
              ? { tone: 'info', text: t.migrateDone(w.target.service) }
              : { tone: 'danger', text: t.migrateFailed(w.target.service) },
          )
          recheck.mutate()
        } catch {
          // transient: try again on the next tick
        }
      }
    }
    const id = window.setInterval(() => void tick(), 1500)
    void tick()
    return () => {
      stop = true
      window.clearInterval(id)
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [watched.map((w) => w.deployment.id).join(',')])

  const data = view.data,
    phase = data?.node.ingress_phase ?? '',
    busy = start.isPending || (!!phase && !['ready', 'failed'].includes(phase)),
    currentStage = stages.indexOf(phase)
  const close = () => {
    void qc.invalidateQueries({ queryKey: qk.nodes })
    onClose()
  }
  const startMigration = (target: MigrationTarget) => {
    if (target.mode === 'restart') setConfirming(target)
    else migrate.mutate(target)
  }
  const checkedAt = data ? lastChecked([...data.records, ...data.blocked]) : undefined
  const dnsTone = dnsSummaryTone(data?.dns)
  const migrateButtons = (record: DNSRecord) =>
    migrationTargets([record]).map((target) => {
      const key = targetKey(target)
      const inFlight = !!migrating[key]
      // Targets are rebuilt on every render, so compare by key, not by identity: the button
      // whose request is in flight shows loading and takes no second click.
      const posting =
        migrate.isPending && !!migrate.variables && targetKey(migrate.variables) === key
      return (
        <Button
          key={key}
          variant="secondary"
          loading={inFlight || posting}
          disabled={inFlight || posting}
          onClick={() => startMigration(target)}
        >
          {inFlight ? t.migrating(target.service) : t.migrate(target.service)}
        </Button>
      )
    })
  const instanceRow = (i: IngressInstance) => (
    <li key={i.instance_id} className="text-xs">
      <div className="flex flex-wrap items-center gap-2">
        <Badge tone={i.ok ? 'ok' : 'danger'}>{i.ok ? 'OK' : (t.reasons[i.reason ?? ''] ?? i.reason)}</Badge>
        <span className="font-medium">{i.service}</span>
        <span className="font-mono text-subtitle">
          {i.addr} · {i.node_name ?? i.node}
        </span>
      </div>
      {!i.ok && (
        <p className="mt-1 text-subtitle">{hintFor(t, i)}</p>
      )}
      {!i.ok && i.detail && (
        <p className="mt-1 break-all font-mono text-subtitle">{i.detail}</p>
      )}
    </li>
  )
  return (
    <Dialog open onOpenChange={(open) => !open && close()}>
      <DialogContent
        title={`${node.name} · ${t.manage}`}
        description={t.description}
        className="sm:max-w-3xl"
      >
        <div className="flex max-h-[65vh] flex-col gap-5 overflow-y-auto pr-1">
          {view.isPending && (
            <p className="text-sm text-subtitle">{t.loading}</p>
          )}
          {view.isError && (
            <Callout tone="danger">
              {t.error}
              <Button variant="ghost" onClick={() => void view.refetch()}>
                {t.retry}
              </Button>
            </Callout>
          )}
          {data && (
            <>
              {!data.supported && !data.node.ingress && (
                <Callout tone="warn">{t.unsupported}</Callout>
              )}
              {busy && (
                <div
                  role="status"
                  aria-live="polite"
                  className="rounded-lg bg-fill-weak px-4 py-3"
                >
                  <div className="flex items-center gap-2 text-sm font-medium text-title">
                    <Spinner className="shrink-0 motion-reduce:animate-none" />
                    {t.phases[phase] ?? t.phases.preparing}
                    {currentStage >= 0 && (
                      <span className="ml-auto shrink-0 text-xs tabular-nums text-subtitle">
                        {currentStage + 1} / {stages.length}
                      </span>
                    )}
                  </div>
                  <p className="mt-2 text-xs text-subtitle">{t.background}</p>
                </div>
              )}
              {currentStage >= 0 && (
                <ol
                  aria-label={t.progress}
                  className="flex flex-col gap-1 text-sm"
                >
                  {stages.map((stage, i) => {
                    const done = i < currentStage || phase === 'ready'
                    const active = stage === phase && !done
                    return (
                      <li
                        key={stage}
                        aria-current={active ? 'step' : undefined}
                        className="flex items-center gap-3 py-2"
                      >
                        <span
                          className={cn(
                            'flex size-6 shrink-0 items-center justify-center rounded-full text-xs',
                            done
                              ? 'bg-success-bg text-success-fg'
                              : active
                                ? 'bg-primary text-on-primary'
                                : 'bg-fill text-disabled',
                          )}
                        >
                          {done ? (
                            <Check className="size-3.5" aria-hidden />
                          ) : (
                            i + 1
                          )}
                        </span>
                        <span
                          className={cn(
                            active
                              ? 'font-medium text-title'
                              : done
                                ? 'text-subtitle'
                                : 'text-disabled',
                          )}
                        >
                          {t.phases[stage]}
                        </span>
                        <span className="ml-auto shrink-0 text-xs text-subtitle">
                          {done ? t.completed : active ? t.running : t.pending}
                        </span>
                      </li>
                    )
                  })}
                </ol>
              )}
              {phase !== 'failed' && data.node.ingress_error && (
                <p className="text-xs text-subtitle">
                  {t.retrying}: {data.node.ingress_error}
                </p>
              )}
              {phase === 'failed' && data.node.ingress_error && (
                <Callout tone="danger">
                  {t.phases.failed}: {data.node.ingress_error}
                </Callout>
              )}
              {phase === 'ready' && (
                <>
                  <Callout
                    tone={data.summary.blocked > 0 ? 'warn' : 'ok'}
                    title={t.readySummary(
                      data.summary.switchable,
                      data.summary.blocked,
                    )}
                  >
                    {t.readyExplain}
                  </Callout>
                  {notice && (
                    <Callout tone={notice.tone}>{notice.text}</Callout>
                  )}
                  <div className="flex flex-wrap items-center justify-between gap-3">
                    <div>
                      <h3 className="font-semibold">{t.dns}</h3>
                      <p
                        className="text-xs text-subtitle"
                        data-testid="ingress-checked-at"
                      >
                        {checkedAt
                          ? t.checkedAt(new Date(checkedAt).toLocaleString())
                          : t.neverChecked}
                      </p>
                    </div>
                    <div className="flex gap-2">
                      <Button
                        variant="secondary"
                        loading={recheck.isPending}
                        onClick={() => recheck.mutate()}
                      >
                        {recheck.isPending ? t.rechecking : t.recheck}
                      </Button>
                      <Button
                        variant="secondary"
                        loading={check.isPending}
                        onClick={() => check.mutate()}
                      >
                        {t.check}
                      </Button>
                    </div>
                  </div>
                  {dnsTone && data.dns && (
                    <div
                      data-testid="ingress-dns-overall"
                      data-state={data.dns.state}
                    >
                      <Callout
                        tone={dnsTone}
                        title={t.dnsOverall[data.dns.state]}
                      >
                        {t.dnsCounts(data.dns)}
                      </Callout>
                    </div>
                  )}
                  <p className="text-sm text-subtitle">{t.hint}</p>
                  {groupIngressDNS(data.records).map(({ record, covered }) => (
                    <div
                      key={record.host}
                      data-testid="ingress-dns-record"
                      className="rounded-lg border border-border-light bg-surface p-4"
                    >
                      <div className="flex flex-wrap items-center justify-between gap-2">
                        <span className="break-all font-medium">
                          {record.host}
                        </span>
                        <div className="flex flex-wrap gap-2">
                          {record.kind === 'service' && (
                            <Badge
                              tone={record.backend === 'served' ? 'ok' : 'warn'}
                            >
                              {t.backend[record.backend]}
                            </Badge>
                          )}
                          {record.placement && (
                            <Badge tone={record.placement === 'remote' ? 'warn' : 'neutral'} data-testid="ingress-placement" data-placement={record.placement}>
                              {t.placement[record.placement]}
                            </Badge>
                          )}
                          <Badge
                            tone={
                              record.state === 'lookup_failed'
                                ? 'danger'
                                : record.state === 'points_to_node'
                                  ? 'ok'
                                  : 'neutral'
                            }
                            data-testid="ingress-dns-state"
                            data-state={record.state}
                          >
                            {t.states[record.state]}
                          </Badge>
                        </div>
                      </div>
                      {record.backend === 'partial' && (
                        <p className="mt-2 text-xs text-warning-fg">
                          {t.partialWarning}
                        </p>
                      )}
                      {record.placement === 'remote' && (
                        <p className="mt-2 text-xs text-warning-fg">
                          {t.remoteWarning((record.runs_on ?? []).join(', '))}
                        </p>
                      )}
                      <p className="mt-2 font-mono text-sm">
                        {record.type} → {record.value}
                      </p>
                      {record.addresses.length > 0 && (
                        <p className="mt-1 break-all text-xs text-subtitle">
                          {record.addresses.join(', ')}
                        </p>
                      )}
                      {record.backend === 'partial' && (
                        <ul className="mt-2 space-y-2">
                          {record.instances.map(instanceRow)}
                        </ul>
                      )}
                      {record.backend === 'partial' && (
                        <div className="mt-2 flex flex-wrap gap-2">
                          {migrateButtons(record)}
                        </div>
                      )}
                      {covered.length > 0 && (
                        <details className="mt-3 rounded-lg bg-fill-weak px-3 py-2 text-sm">
                          <summary className="cursor-pointer text-subtitle">
                            {t.covered} · {covered.length}
                          </summary>
                          <p className="mt-2 text-xs text-subtitle">
                            {t.coveredHint}
                          </p>
                          <ul className="mt-3 space-y-2">
                            {covered.map((child) => (
                              <li
                                key={child.host}
                                className="flex flex-wrap items-center justify-between gap-2"
                              >
                                <span className="min-w-0 break-all">
                                  {child.host}
                                </span>
                                <Badge
                                  tone={dnsStateTone(child.state)}
                                >
                                  {t.states[child.state]}
                                </Badge>
                              </li>
                            ))}
                          </ul>
                        </details>
                      )}
                      {covered.some((child) =>
                        ['missing', 'other_target', 'lookup_failed'].includes(
                          child.state,
                        ),
                      ) && (
                        <p className="mt-2 text-xs text-warning-fg">
                          {t.coveredMismatch}
                        </p>
                      )}
                      <details className="mt-3 text-sm">
                        <summary className="cursor-pointer text-subtitle">
                          {t.commands}
                        </summary>
                        <div className="mt-3 space-y-3">
                          <CodeBlock
                            code={record.check_command}
                            language="bash"
                          />
                          <p className="text-xs text-subtitle">{t.cfHint}</p>
                          <CodeBlock
                            label={t.cf}
                            code={record.cloudflare_command}
                            language="bash"
                          />
                        </div>
                      </details>
                    </div>
                  ))}
                  {data.blocked.length > 0 && (
                    <section
                      aria-label={t.blockedTitle}
                      className="flex flex-col gap-3"
                    >
                      <h3 className="font-semibold">{t.blockedTitle}</h3>
                      <p className="text-sm text-subtitle">{t.blockedHint}</p>
                      {groupIngressDNS(data.blocked).map((group) => {
                        const { record, covered } = group
                        const wildcard = record.host.startsWith('*.')
                        const members = wildcard ? blockingMembers(group) : []
                        return (
                          <div
                            key={record.host}
                            data-testid="ingress-blocked-record"
                            className="rounded-lg border border-danger-border bg-danger-wash p-4"
                          >
                            <div className="flex flex-wrap items-center justify-between gap-2">
                              <span className="break-all font-medium">
                                {record.host}
                              </span>
                              <div className="flex flex-wrap gap-2">
                                <Badge
                                  tone={
                                    record.backend === 'unserved'
                                      ? 'danger'
                                      : 'neutral'
                                  }
                                >
                                  {t.backend[record.backend]}
                                </Badge>
                                {record.state !== 'unchecked' && (
                                  <Badge
                                    tone={
                                      record.state === 'lookup_failed'
                                        ? 'danger'
                                        : record.state === 'points_to_node'
                                          ? 'warn'
                                          : 'neutral'
                                    }
                                  >
                                    {t.states[record.state]}
                                  </Badge>
                                )}
                              </div>
                            </div>
                            {wildcard ? (
                              <>
                                <p className="mt-2 text-xs text-subtitle">
                                  {t.blockedMembers}
                                </p>
                                <ul className="mt-1 space-y-3 text-sm">
                                  {members.map((m) => {
                                    // The member's own instances and migrate buttons: the
                                    // group folds the blocked member records into the
                                    // wildcard, so this is the only place to act on them.
                                    const child = covered.find((c) => c.host === m)
                                    return (
                                      <li key={m} className="break-all">
                                        <div className="font-medium">{m}</div>
                                        {child && child.instances.length > 0 && (
                                          <ul className="mt-1 space-y-2">
                                            {child.instances.map(instanceRow)}
                                          </ul>
                                        )}
                                        {child && (
                                          <div className="mt-2 flex flex-wrap gap-2">
                                            {migrateButtons(child)}
                                          </div>
                                        )}
                                      </li>
                                    )
                                  })}
                                </ul>
                                <p className="mt-2 text-xs text-subtitle">
                                  {t.noRecordForBlocked}
                                </p>
                              </>
                            ) : (
                              <>
                                <ul className="mt-2 space-y-2">
                                  {record.instances.map(instanceRow)}
                                  {covered.map((child) =>
                                    child.instances.map(instanceRow),
                                  )}
                                </ul>
                                <div className="mt-3 flex flex-wrap gap-2">
                                  {migrateButtons(record)}
                                  {covered.flatMap(migrateButtons)}
                                </div>
                              </>
                            )}
                          </div>
                        )
                      })}
                    </section>
                  )}
                  <p className="text-xs text-subtitle" data-testid="ingress-replicas-note">
                    {t.replicasNote}
                  </p>
                  <Callout>{t.proxy}</Callout>
                  <Callout>{t.migration}</Callout>
                </>
              )}
            </>
          )}
        </div>
        <div className="mt-6 flex justify-end gap-2">
          <Button variant="secondary" onClick={close}>
            {t.close}
          </Button>
          {data && !data.node.ingress && (
            <Button
              disabled={busy || !data.supported || !!data.node.offline_state}
              loading={busy}
              onClick={() => start.mutate()}
            >
              {busy ? t.running : phase === 'failed' ? t.retry : t.start}
            </Button>
          )}
        </div>
      </DialogContent>
      <ConfirmDialog
        open={confirming !== null}
        onOpenChange={(open) => !open && setConfirming(null)}
        title={confirming ? t.migrateConfirmTitle(confirming.service) : ''}
        body={confirming ? t.migrateConfirmBody(confirming.service) : ''}
        confirmLabel={t.migrateConfirm}
        danger
        loading={migrate.isPending}
        onConfirm={() => {
          if (!confirming) return
          const target = confirming
          setConfirming(null)
          migrate.mutate(target)
        }}
      />
    </Dialog>
  )
}

function targetKey(t: MigrationTarget) {
  return `${t.org_id}|${t.service_id}|${t.environment_id}`
}

function hintFor(t: ReturnType<typeof useIngressText>, i: IngressInstance) {
  const node = i.node_name ?? i.node
  switch (i.reason) {
    case 'loopback_on_node':
      if (i.migrate === 'restart') return t.hints.migrateRestart(i.service, node)
      if (i.migrate === 'rolling') return t.hints.migrateRolling(i.service, node)
      return t.hints.noMesh(i.service, node)
    case 'unreachable':
      return t.hints.unreachable(node)
    case 'unhealthy':
      return t.hints.unhealthy
    case 'agent_unavailable':
      return t.hints.agent_unavailable
    default:
      return i.hint ?? ''
  }
}

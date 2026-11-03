import { Check } from 'lucide-react'
import { cn } from '@/lib/utils'
import { groupIngressDNS } from '@/lib/ingress-dns'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { request } from '@/lib/api'
import { qk } from '@/lib/queries'
import type { BerthNode } from '@/lib/types'
import { useIngressText } from '@/i18n/ingress'
import { useT } from '@/i18n'
import { toastError } from './shell'
import { Button, Spinner } from './ui/button'
import { Dialog, DialogContent } from './ui/dialog'
import { Callout } from './ui/feedback'
import { Badge } from './ui/badge'
import { CodeBlock } from './code-block'

type DNSRecord = {
  host: string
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
  const data = view.data,
    phase = data?.node.ingress_phase ?? '',
    busy = start.isPending || (!!phase && !['ready', 'failed'].includes(phase)),
    currentStage = stages.indexOf(phase)
  const close = () => {
    void qc.invalidateQueries({ queryKey: qk.nodes })
    onClose()
  }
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
                  className="rounded-xl border border-border bg-secondary px-4 py-3"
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
                                : 'bg-secondary text-disabled',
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
                  <div className="flex items-center justify-between gap-3">
                    <h3 className="font-semibold">{t.dns}</h3>
                    <Button
                      variant="secondary"
                      loading={check.isPending}
                      onClick={() => check.mutate()}
                    >
                      {t.check}
                    </Button>
                  </div>
                  <p className="text-sm text-subtitle">{t.hint}</p>
                  {groupIngressDNS(data.records).map(({ record, covered }) => (
                    <div
                      key={record.host}
                      data-testid="ingress-dns-record"
                      className="rounded-xl border p-4"
                    >
                      <div className="flex flex-wrap items-center justify-between gap-2">
                        <span className="break-all font-medium">
                          {record.host}
                        </span>
                        <Badge
                          tone={
                            record.state === 'points_to_node' ? 'ok' : 'neutral'
                          }
                        >
                          {t.states[record.state]}
                        </Badge>
                      </div>
                      <p className="mt-2 font-mono text-sm">
                        {record.type} → {record.value}
                      </p>
                      {record.addresses.length > 0 && (
                        <p className="mt-1 break-all text-xs text-subtitle">
                          {record.addresses.join(', ')}
                        </p>
                      )}
                      {covered.length > 0 && (
                        <details className="mt-3 rounded-lg bg-secondary px-3 py-2 text-sm">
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
                                  tone={
                                    child.state === 'points_to_node'
                                      ? 'ok'
                                      : ['missing', 'other_target'].includes(
                                            child.state,
                                          )
                                        ? 'warn'
                                        : 'neutral'
                                  }
                                >
                                  {t.states[child.state]}
                                </Badge>
                              </li>
                            ))}
                          </ul>
                        </details>
                      )}
                      {covered.some((child) =>
                        ['missing', 'other_target'].includes(child.state),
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
    </Dialog>
  )
}

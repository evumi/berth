import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { request } from '@/lib/api'
import { qk } from '@/lib/queries'
import type { BerthNode } from '@/lib/types'
import { useIngressText } from '@/i18n/ingress'
import { useT } from '@/i18n'
import { toastError } from './shell'
import { Button } from './ui/button'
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
      const phase = q.state.data?.node.ingress_phase
      return phase && !['ready', 'failed'].includes(phase) ? 2000 : false
    },
  })
  const start = useMutation({
    mutationFn: () => request(path, { method: 'POST', body: {} }),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: key })
      void qc.invalidateQueries({ queryKey: qk.nodes })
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
    busy = !!phase && !['ready', 'failed'].includes(phase)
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
            <p className="text-sm text-muted-foreground">{t.loading}</p>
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
              {phase === 'rolling_back' && (
                <Callout tone="warn">{t.phases.rolling_back}</Callout>
              )}
              {phase && (
                <ol className="flex flex-col gap-2 text-sm">
                  {stages.map((stage, i) => (
                    <li key={stage} className="flex items-center gap-3">
                      <span className="flex size-6 shrink-0 items-center justify-center rounded-full bg-muted text-xs">
                        {i + 1}
                      </span>
                      <span
                        className={
                          stage === phase
                            ? 'font-semibold'
                            : 'text-muted-foreground'
                        }
                      >
                        {t.phases[stage]}
                      </span>
                      {stage === phase && (
                        <Badge tone={phase === 'ready' ? 'ok' : 'neutral'}>
                          {phase === 'ready' ? '✓' : '…'}
                        </Badge>
                      )}
                    </li>
                  ))}
                </ol>
              )}
              {phase !== 'failed' && data.node.ingress_error && (
                <p className="text-xs text-muted-foreground">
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
                  <p className="text-sm text-muted-foreground">{t.hint}</p>
                  {data.records.map((record) => (
                    <div key={record.host} className="rounded-xl border p-4">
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
                        <p className="mt-1 break-all text-xs text-muted-foreground">
                          {record.addresses.join(', ')}
                        </p>
                      )}
                      <details className="mt-3 text-sm">
                        <summary className="cursor-pointer text-muted-foreground">
                          {t.commands}
                        </summary>
                        <div className="mt-3 space-y-3">
                          <CodeBlock
                            code={record.check_command}
                            language="bash"
                          />
                          <p className="text-xs text-muted-foreground">
                            {t.cfHint}
                          </p>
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
              loading={start.isPending}
              onClick={() => start.mutate()}
            >
              {phase === 'failed' ? t.retry : t.start}
            </Button>
          )}
        </div>
      </DialogContent>
    </Dialog>
  )
}

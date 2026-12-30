import * as React from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { Plus, RefreshCw } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { qk } from '@/lib/queries'
import { runningOperation, setupCancellable, setupView, validMeshDomain, type MeshOperation, type MeshStatus } from '@/lib/mesh'
import { useT } from '@/i18n'
import { CodeBlock } from './code-block'
import { CopyButton } from './common'
import { MeshOutcome, MeshProgress, MeshReasonList, meshErrorText, useMeshRun } from './mesh-parts'
import { Button } from './ui/button'
import { Dialog, DialogContent } from './ui/dialog'
import { Callout, toast } from './ui/feedback'
import { Field, Input } from './ui/input'

function DNSToAdd({ record }: { record: NonNullable<MeshOperation['dns']> }) {
  const m = useT().mesh.setup
  const rows = [
    { label: m.dnsType, value: record.type, copy: false },
    { label: m.dnsName, value: record.name, copy: true },
    { label: m.dnsValue, value: record.value, copy: true },
  ]
  return (
    <section className="flex flex-col gap-2 border-t border-border-light pt-4" data-testid="mesh-dns">
      <h3 className="text-base font-medium text-title">{m.dns}</h3>
      <dl className="grid grid-cols-[max-content_minmax(0,1fr)] items-center gap-x-4 text-sm">
        {rows.map((r) => (
          <React.Fragment key={r.label}>
            <dt className="font-desc text-description">{r.label}</dt>
            <dd className="flex min-h-8 min-w-0 items-center justify-between gap-2">
              <code className="min-w-0 font-mono text-title [overflow-wrap:anywhere]">{r.value}</code>
              {r.copy && <CopyButton value={r.value} ariaLabel={m.copyValue(r.value)} />}
            </dd>
          </React.Fragment>
        ))}
      </dl>
    </section>
  )
}

/** Sets the mesh up on this machine: a domain, then the steps until the first node can be added. */
export function MeshSetupDialog({ open, onOpenChange, status: s, restarting, onAddNode }: {
  open: boolean
  onOpenChange: (open: boolean) => void
  status: MeshStatus
  restarting: boolean
  onAddNode: () => void
}) {
  const t = useT()
  const m = t.mesh.setup
  const qc = useQueryClient()
  const cancel = useMeshRun()
  const check = useMeshRun()
  const [typed, setTyped] = React.useState<string | null>(null)
  const [followed, setFollowed] = React.useState('')
  const running = runningOperation(s)
  const runningID = running?.kind === 'setup' ? running.id : ''
  React.useEffect(() => {
    if (open && runningID) setFollowed(runningID)
  }, [open, runningID])
  const last = s.operation
  const cancelled = React.useRef(false)
  React.useEffect(() => {
    if (last?.state === 'running') {
      if (last.cancelling) cancelled.current = true
      return
    }
    // Taken back completely: only then is it cancelled.
    if (cancelled.current && !last) toast(m.cancelled)
    cancelled.current = false
  }, [last, m])
  const giveUp = () => {
    cancelled.current = true
    cancel.mutate({ call: api.cancelMeshSetup }, { onError: () => { cancelled.current = false } })
  }
  const checkNow = () => check.mutate({ call: api.checkMesh })
  React.useEffect(() => {
    // What is in the way on this machine is only known once somebody has asked.
    if (open && s.mode === 'disabled' && !running) checkNow()
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open])
  const domain = typed ?? s.setup?.domain ?? ''
  const start = useMutation({
    mutationFn: () => api.setupMesh(domain.trim().toLowerCase()),
    onSuccess: async (status) => {
      await qc.cancelQueries({ queryKey: qk.mesh })
      qc.setQueryData(qk.mesh, status)
    },
    onError: (e) => {
      if (e instanceof ApiError && e.field === 'domain') return
      toast(meshErrorText(t, e), 'danger')
      void qc.invalidateQueries({ queryKey: qk.mesh })
    },
  })
  const close = () => {
    onOpenChange(false)
    setFollowed('')
    start.reset()
  }
  const view = setupView(s, followed)
  const valid = validMeshDomain(domain)
  const blockers = s.setup?.blocked ?? []
  // Known for the suggested name only.
  const dnsManaged = !!s.setup?.dns_managed && domain.trim().toLowerCase() === s.setup.domain
  const ip = s.setup?.public_ip || t.mesh.unknown
  const serverError = start.error instanceof ApiError && start.error.field === 'domain' ? meshErrorText(t, start.error) : undefined
  const footer =
    view === 'done' ? (
      <>
        <Button onClick={close}>{t.common.done}</Button>
        <Button variant="primary" onClick={() => { close(); onAddNode() }}>
          <Plus />
          {t.nodes.add}
        </Button>
      </>
    ) : view === 'progress' ? (
      <>
        {setupCancellable(s.operation) && !restarting && (
          <Button variant="ghost" loading={cancel.isPending || !!last?.cancelling} onClick={giveUp} data-testid="mesh-setup-cancel">
            {last?.cancelling ? m.cancelling : m.cancel}
          </Button>
        )}
        <Button onClick={close}>{t.common.close}</Button>
      </>
    ) : (
      <>
        <Button onClick={close}>{t.common.cancel}</Button>
        <Button variant="primary" loading={start.isPending || check.isPending} disabled={!valid || blockers.length > 0} onClick={() => start.mutate()} data-testid="mesh-setup-start">
          {m.start}
        </Button>
      </>
    )
  return (
    <Dialog open={open} onOpenChange={(o) => (o ? onOpenChange(true) : close())}>
      <DialogContent title={m.title} description={view === 'form' ? m.description : undefined} className="sm:max-w-xl" footer={footer}>
        {view === 'done' ? (
          <Callout tone="ok" title={m.done}>{m.doneBody}</Callout>
        ) : view === 'progress' ? (
          <div className="flex flex-col gap-4">
            <MeshProgress op={s.operation!} away={restarting} />
            {s.operation!.step === 'dns' && s.operation!.dns && !s.operation!.cancelling && <DNSToAdd record={s.operation!.dns} />}
            <p className="font-desc text-xs text-description">{m.background}</p>
          </div>
        ) : (
          <div className="flex flex-col gap-4">
            {s.operation?.kind === 'setup' && (s.operation.state === 'failed' || s.operation.state === 'rolled_back') && <MeshOutcome op={s.operation} rollback="" onRollback={() => {}} />}
            <Field
              label={m.domain}
              htmlFor="mesh-domain"
              error={domain && !valid ? m.domainInvalid : serverError}
              hint={dnsManaged ? m.dnsManaged(ip) : m.dnsManual(ip)}
            >
              <Input
                id="mesh-domain"
                className="font-mono text-sm"
                value={domain}
                placeholder="mesh.example.com"
                aria-invalid={(!!domain && !valid) || !!serverError || undefined}
                autoComplete="off"
                spellCheck={false}
                disabled={start.isPending}
                onChange={(e) => {
                  setTyped(e.target.value)
                  start.reset()
                }}
              />
            </Field>
            {s.setup?.tailscale_command && (
              <section className="flex flex-col gap-2">
                <h3 className="text-base font-medium text-title">{m.tailscale}</h3>
                <CodeBlock code={s.setup.tailscale_command} language="bash" tone="terminal" wrap copyLabel={t.common.copy} testId="mesh-tailscale-command" />
              </section>
            )}
            {blockers.length > 0 && (
              <Callout tone="warn" title={m.blocked}>
                <MeshReasonList reasons={blockers} />
                {/* Below the list: beside it, a phone leaves the reasons no width. */}
                <Button size="sm" className="mt-2" loading={check.isPending} onClick={checkNow}>
                  <RefreshCw />
                  {t.mesh.recheck}
                </Button>
              </Callout>
            )}
            <section>
              <h3 className="mb-1 text-base font-medium text-title">{m.before}</h3>
              <ul className="flex list-disc flex-col gap-1 pl-4 font-desc text-sm text-subtitle">
                {m.points.map((p) => <li key={p}>{p}</li>)}
              </ul>
            </section>
          </div>
        )}
      </DialogContent>
    </Dialog>
  )
}

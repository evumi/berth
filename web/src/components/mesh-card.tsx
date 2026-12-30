import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { ChevronRight, CircleAlert, Info, Network, RefreshCw, TriangleAlert } from 'lucide-react'
import { api } from '@/lib/api'
import {
  daysUntil,
  issueText,
  meshActions,
  meshIssues,
  meshUpgradeState,
  nodesOnlineText,
  privateNetworkReason,
  reasonText,
  rollbackVersion,
  runningOperation,
  unresolvedOperation,
  type MeshAction,
  type MeshCertMode,
  type MeshIssue,
  type MeshStatus,
} from '@/lib/mesh'
import { cn } from '@/lib/utils'
import { fmtDate, fmtDateTime, useLang, useT } from '@/i18n'
import { SEC_BODY, SEC_FOOT, SEC_HEAD } from './project-settings'
import { ConfirmDialog } from './confirm'
import { resourceMemory } from './resources'
import { MeshInterruptDialog, MeshOutcome, MeshProgress, MeshReasonList, useMeshRun, type MeshInterruption } from './mesh-parts'
import { Badge, StatusPill } from './ui/badge'
import { Button } from './ui/button'
import { Card, CardBody, CardFooter, CardHeader } from './ui/card'
import { Dialog, DialogContent } from './ui/dialog'
import { Callout } from './ui/feedback'
import { Radio } from './ui/input'

export interface MeshCardViewProps {
  status: MeshStatus
  /** The set-up is restarting the panel. */
  restarting?: boolean
  /** The last poll failed: what is shown may be old. */
  stale?: boolean
  busy?: MeshAction
  onAction: (a: MeshAction) => void
  onRollback: () => void
  /** Wraps the "upgrade available" hint in a link to the updates page. */
  upgradeLink?: (text: string) => React.ReactNode
}

function Fact({ label, sub, children }: { label: string; sub?: React.ReactNode; children: React.ReactNode }) {
  return (
    <div className="flex min-w-0 flex-col gap-0.5">
      <dt className="font-desc text-sm text-description">{label}</dt>
      <dd className="min-w-0 text-base tabular-nums text-title">{children}</dd>
      {sub && <dd className="min-w-0 font-desc text-xs text-description [overflow-wrap:anywhere]">{sub}</dd>}
    </div>
  )
}

const issueIcon = {
  critical: { icon: CircleAlert, cls: 'text-danger-fg' },
  warning: { icon: TriangleAlert, cls: 'text-warning-fg' },
  info: { icon: Info, cls: 'text-description' },
}

function IssueRow({ issue, detail, action }: { issue: MeshIssue; detail?: string; action?: React.ReactNode }) {
  const t = useT()
  const { icon: Icon, cls } = issueIcon[issue.severity] ?? issueIcon.warning
  const { title, fix } = issueText(t.mesh, issue)
  return (
    <li className="flex flex-wrap items-start gap-x-3 gap-y-2" data-code={issue.code} data-severity={issue.severity}>
      <div className="flex min-w-0 flex-1 basis-60 gap-2">
        <Icon className={cn('mt-0.5 size-4 shrink-0', cls)} aria-hidden />
        <div className="min-w-0 [overflow-wrap:anywhere]">
          <div className="text-base font-medium text-title">{title}</div>
          {fix && <p className="font-desc text-sm text-subtitle">{fix}</p>}
          {detail && <p className="font-mono text-xs text-description">{detail}</p>}
        </div>
      </div>
      {action}
    </li>
  )
}

function Facts({ s, upgradeLink }: { s: MeshStatus; upgradeLink: NonNullable<MeshCardViewProps['upgradeLink']> }) {
  const t = useT()
  const lang = useLang()
  const m = t.mesh
  const expiry = (iso: string | null) => {
    const days = daysUntil(iso)
    if (!iso || days === null) return { date: m.unknown, left: '' }
    return { date: <time dateTime={iso} title={fmtDateTime(lang, iso)}>{fmtDate(lang, iso)}</time>, left: days < 0 ? m.expired : m.left(m.days(days)) }
  }
  const certs = s.certificates ?? []
  const key = expiry(s.api_key.expires_at)
  // A refused key is an issue below.
  const keyNote = s.api_key.rotates ? m.keyRotates : s.api_key.source === 'environment' ? m.keyFromFlags : ''
  return (
    <dl className="grid grid-cols-2 gap-x-6 gap-y-4 sm:grid-cols-3 xl:grid-cols-6" data-testid="mesh-facts">
      <Fact label={m.state} sub={s.health === 'down' && s.health_since ? m.downSince(fmtDateTime(lang, s.health_since)) : undefined}>
        <StatusPill tone={s.health === 'ok' ? 'live' : s.health === 'down' ? 'failed' : 'idle'}>{m.health[s.health] ?? m.unknown}</StatusPill>
      </Fact>
      <Fact label={m.version} sub={meshUpgradeState(s) === 'available' ? upgradeLink(m.upgradeTo(s.upgrade.target)) : undefined}>
        {s.version || m.unknown}
      </Fact>
      <Fact label={m.nodesOnline}>{nodesOnlineText(s) ?? m.unknown}</Fact>
      <Fact label={m.memory}>{s.memory_mb === null ? m.unknown : resourceMemory(s.memory_mb)}</Fact>
      {certs.length === 0 && <Fact label={m.certificate}>{m.unknown}</Fact>}
      {certs.map((c) => {
        const at = expiry(c.not_after)
        // The names are only told apart when there are two (a separate DERP host).
        const sub = [certs.length > 1 ? c.host : '', c.error || at.left].filter(Boolean).join(' · ')
        return <Fact key={c.host} label={m.certificate} sub={sub}>{at.date}</Fact>
      })}
      <Fact label={m.apiKey} sub={[key.left, keyNote].filter(Boolean).join(' · ')}>{key.date}</Fact>
    </dl>
  )
}

/** The mesh card: how Headscale is doing, and what can be done about it in its mode. */
export function MeshCardView({ status: s, restarting, stale, busy, onAction, onRollback, upgradeLink = (text) => text }: MeshCardViewProps) {
  const t = useT()
  const m = t.mesh
  const actions = meshActions(s)
  const op = runningOperation(s)
  const outcome = unresolvedOperation(s)
  const lan = privateNetworkReason(s)
  const reasons = s.mode === 'external' && !s.adoption?.available ? (s.adoption?.reasons ?? []) : []
  // The outcome above the facts already says it.
  const issues = meshIssues(s).filter((i) => !((i.code === 'upgrade_failed' || i.code === 'rollback_failed') && outcome))
  const button = (a: MeshAction, label: React.ReactNode, props?: Partial<React.ComponentProps<typeof Button>>) =>
    actions.includes(a) && (
      <Button size="sm" loading={busy === a} disabled={!!busy} onClick={() => onAction(a)} data-testid={`mesh-${a}`} {...props}>
        {label}
      </Button>
    )
  return (
    <Card data-testid="mesh-card" data-mode={s.mode}>
      <CardHeader
        className={SEC_HEAD}
        icon={<Network />}
        title={
          <span className="flex flex-wrap items-center gap-2">
            {m.title}
            {s.mode !== 'disabled' && <Badge>{m.modes[s.mode]}</Badge>}
          </span>
        }
        description={s.mode === 'disabled' ? m.description : <span className="[overflow-wrap:anywhere]">{s.login_server || m.description}</span>}
        actions={button('recheck', <><RefreshCw />{m.recheck}</>)}
      />
      <CardBody className={`${SEC_BODY} flex flex-col gap-4`}>
        {stale && <Callout>{m.unreachable}</Callout>}
        {s.drift && (
          <div data-testid="mesh-drift">
            <Callout tone="warn" title={m.drift} action={button('adopt', m.readopt)}>
              {s.drift.code !== 'drift' && reasonText(m, s.drift)}
            </Callout>
          </div>
        )}
        {op && <MeshProgress op={op} away={restarting} className="sm:grid-cols-2 xl:grid-cols-4" />}
        {outcome && <MeshOutcome op={outcome} rollback={rollbackVersion(s)} busy={!!busy} onRollback={onRollback} />}
        {s.mode === 'disabled' ? (
          !op &&
          (lan ? (
            <div className="font-desc text-sm text-subtitle">
              <p className="mb-1 font-medium">{m.setup.blocked}</p>
              <MeshReasonList reasons={[lan]} />
            </div>
          ) : (
            <div className="flex flex-wrap items-center justify-between gap-3">
              <p className="min-w-0 flex-1 basis-60 font-desc text-sm text-subtitle">{m.disabled}</p>
              {button('setup', m.enable)}
            </div>
          ))
        ) : (
          <Facts s={s} upgradeLink={upgradeLink} />
        )}
        {issues.length > 0 && (
          <ul className="flex flex-col gap-3" data-testid="mesh-issues">
            {issues.map((i, n) => (
              <IssueRow
                key={`${i.code}:${n}`}
                issue={i}
                detail={i.code === 'control_down' ? s.health_error : undefined}
                action={i.code === 'cert_restart' && button('restart', m.restartToLoad)}
              />
            ))}
          </ul>
        )}
        {reasons.length > 2 ? (
          <details className="group font-desc text-sm text-subtitle">
            <summary className="inline-flex cursor-pointer list-none items-center gap-1 rounded-xs font-medium hover:text-title [&::-webkit-details-marker]:hidden">
              <ChevronRight className="size-3.5 transition-transform group-open:rotate-90" aria-hidden />
              {m.adoptBlocked}
              <span className="font-normal text-description">{m.reasonCount(reasons.length)}</span>
            </summary>
            <div className="pt-2"><MeshReasonList reasons={reasons} /></div>
          </details>
        ) : (
          reasons.length > 0 && (
            <div className="font-desc text-sm text-subtitle">
              <p className="mb-1 font-medium">{m.adoptBlocked}</p>
              <MeshReasonList reasons={reasons} />
            </div>
          )
        )}
      </CardBody>
      {s.mode !== 'disabled' && (
        <CardFooter className={SEC_FOOT}>
          <p className="min-w-0 flex-1 basis-60 font-desc text-xs text-description">{m.recovery}</p>
          <div className="flex flex-wrap gap-2">
            {button('release', m.release, { variant: 'ghost' })}
            {button('rotate_key', m.keyRotate)}
            {button('keep_key', m.keyKeep)}
            {button('certificate', m.cert.action)}
            {button('restart', m.restart)}
            {!s.drift && button('adopt', m.adopt)}
          </div>
        </CardFooter>
      )}
    </Card>
  )
}

function CertificateDialog({ status: s, open, onClose }: { status: MeshStatus; open: boolean; onClose: () => void }) {
  const t = useT()
  const m = t.mesh.cert
  const run = useMeshRun()
  const current: MeshCertMode = s.cert_mode || 'files'
  const [mode, setMode] = React.useState<MeshCertMode>(current)
  React.useEffect(() => {
    if (open) setMode(current)
  }, [open, current])
  const blocked = current === 'files' ? s.cert_berth_blocked : null
  // Berth stopped renewing: choosing it once more is how it starts again.
  const resume = current === 'berth' && mode === 'berth' && !!s.issues?.some((i) => i.code === 'cert_overwritten')
  const options = [
    { value: 'files', label: m.files, hint: m.filesHint, disabled: false },
    { value: 'berth', label: m.berth, hint: m.berthHint, disabled: !!blocked },
  ] as const
  return (
    <Dialog open={open} onOpenChange={(o) => !o && !run.isPending && onClose()}>
      <DialogContent
        title={m.title}
        dismissible={!run.isPending}
        footer={
          <>
            <Button disabled={run.isPending} onClick={onClose}>{t.common.cancel}</Button>
            <Button variant="primary" loading={run.isPending} disabled={mode === current && !resume} onClick={() => run.mutate({ call: () => api.setMeshCertificate(mode) }, { onSuccess: onClose })}>
              {resume ? m.resume : m.save}
            </Button>
          </>
        }
      >
        <div role="radiogroup" aria-label={m.title} className="flex flex-col gap-2">
          {options.map((o) => (
            <label
              key={o.value}
              className={cn(
                'flex items-start gap-2.5 rounded-lg p-3 transition-colors duration-100',
                o.disabled ? 'cursor-default' : 'cursor-pointer hover:bg-fill-weak',
                mode === o.value && 'bg-fill-weak',
              )}
            >
              <Radio name="mesh-cert" className="mt-0.5" checked={mode === o.value} disabled={o.disabled || run.isPending} onChange={() => setMode(o.value)} />
              <span className="min-w-0">
                <span className={cn('block text-base font-medium', o.disabled ? 'text-description' : 'text-title')}>{o.label}</span>
                <span className="block font-desc text-sm text-description">{o.hint}</span>
                {o.value === 'berth' && blocked && <span className="mt-1 block font-desc text-sm text-warning-fg" data-testid="mesh-cert-blocked">{reasonText(t.mesh, blocked)}</span>}
              </span>
            </label>
          ))}
        </div>
      </DialogContent>
    </Dialog>
  )
}

/** Nodes page, platform admins: the only place with the mesh's details. */
export function MeshCard({ org, status, stale, restarting, onSetup }: { org: string; status: MeshStatus; stale: boolean; restarting: boolean; onSetup: () => void }) {
  const t = useT()
  const m = t.mesh
  const run = useMeshRun()
  const [pending, setPending] = React.useState<MeshAction>()
  const [asking, setAsking] = React.useState<'adopt' | 'readopt' | 'release' | 'certificate' | null>(null)
  const [interrupt, setInterrupt] = React.useState<MeshInterruption | null>(null)
  const act = (a: MeshAction, call: () => Promise<MeshStatus>, done?: string) => {
    setPending(a)
    run.mutate({ call, done }, { onSettled: () => setAsking(null) })
  }
  const onAction = (a: MeshAction) => {
    switch (a) {
      case 'setup': return onSetup()
      case 'recheck': return act(a, api.checkMesh)
      case 'restart': return setInterrupt('restart')
      case 'rotate_key':
      case 'keep_key': return act(a, api.rotateMeshKey, m.keyRotated)
      case 'adopt': return setAsking(status.drift ? 'readopt' : 'adopt')
      default: return setAsking(a)
    }
  }
  return (
    <>
      <MeshCardView
        status={status}
        stale={stale}
        restarting={restarting}
        busy={run.isPending ? pending : undefined}
        onAction={onAction}
        onRollback={() => setInterrupt('rollback')}
        upgradeLink={(text) => (
          <Link to="/o/$org/updates" params={{ org }} className="underline decoration-border underline-offset-4 hover:text-title">{text}</Link>
        )}
      />
      <MeshInterruptDialog kind={interrupt} status={status} onClose={() => setInterrupt(null)} />
      <CertificateDialog status={status} open={asking === 'certificate'} onClose={() => setAsking(null)} />
      <ConfirmDialog
        open={asking === 'adopt'}
        onOpenChange={(o) => !o && setAsking(null)}
        title={m.adoptTitle}
        body={m.adoptConfirm}
        confirmLabel={m.adopt}
        loading={run.isPending}
        onConfirm={() => act('adopt', api.adoptMesh, m.adopted)}
      />
      <ConfirmDialog
        open={asking === 'readopt'}
        onOpenChange={(o) => !o && setAsking(null)}
        title={m.readoptTitle}
        body={m.readoptConfirm}
        confirmLabel={m.readopt}
        loading={run.isPending}
        onConfirm={() => act('adopt', api.adoptMesh, m.adopted)}
      />
      <ConfirmDialog
        open={asking === 'release'}
        onOpenChange={(o) => !o && setAsking(null)}
        title={m.releaseTitle}
        body={m.releaseConfirm}
        confirmLabel={m.release}
        loading={run.isPending}
        onConfirm={() => act('release', api.releaseMesh, m.released)}
      />
    </>
  )
}

import * as React from 'react'
import { ArrowUpCircle, ExternalLink, Network } from 'lucide-react'
import { manualUpgradeDoc, meshUpgradeState, rollbackVersion, runningOperation, unresolvedOperation, upgradeBlockers, type MeshStatus, type MeshUpgradeState } from '@/lib/mesh'
import { fmtDate, useLang, useT } from '@/i18n'
import { SEC_BODY, SEC_HEAD } from './project-settings'
import { MeshInterruptDialog, MeshOutcome, MeshProgress, MeshReasonList, useMesh, type MeshInterruption } from './mesh-parts'
import { Badge } from './ui/badge'
import { Button } from './ui/button'
import { Card, CardBody, CardHeader } from './ui/card'
import { Callout } from './ui/feedback'

const stateTone: Record<MeshUpgradeState, 'ok' | 'progress' | 'warn' | 'neutral'> = {
  running: 'progress',
  available: 'progress',
  current: 'ok',
  ahead: 'warn',
  unknown: 'neutral',
}

/** The updates page's Headscale section. */
export function MeshUpgradeView({ status: s, onAsk }: { status: MeshStatus; onAsk: (kind: MeshInterruption) => void }) {
  const t = useT()
  const lang = useLang()
  const m = t.mesh.updates
  if (s.mode === 'disabled') return null
  const managed = s.mode === 'managed'
  const state = meshUpgradeState(s)
  const running = runningOperation(s)
  const op = running?.kind === 'upgrade' || running?.kind === 'rollback' ? running : null
  const offered = managed && state === 'available'
  const blockers = offered ? upgradeBlockers(s) : []
  const outcome = managed ? unresolvedOperation(s) : null
  const shown = outcome?.kind === 'upgrade' || outcome?.kind === 'rollback' ? outcome : null
  const back = rollbackVersion(s)
  return (
    <Card data-testid="mesh-upgrade" data-state={state}>
      <CardHeader
        className={SEC_HEAD}
        icon={<Network />}
        title={m.title}
        description={m.description}
        actions={
          offered ? (
            <Button size="sm" disabled={!!running || blockers.length > 0} onClick={() => onAsk('upgrade')} data-testid="mesh-upgrade-start">
              <ArrowUpCircle />
              {m.upgrade(s.upgrade.target)}
            </Button>
          ) : !managed ? (
            <a
              href={manualUpgradeDoc(lang)}
              target="_blank"
              rel="noopener noreferrer"
              className="inline-flex items-center gap-1 text-sm text-subtitle underline decoration-border underline-offset-4 hover:text-title"
            >
              {m.manual}
              <ExternalLink className="size-3.5" />
            </a>
          ) : null
        }
      />
      <CardBody className={`${SEC_BODY} flex flex-col gap-4`}>
        <dl className="flex flex-wrap items-start gap-x-12 gap-y-4 text-base text-title">
          <div className="flex flex-col gap-0.5">
            <dt className="font-desc text-sm text-description">{m.current}</dt>
            <dd className="flex items-center gap-2 font-mono">
              {s.version || t.mesh.unknown}
              {state !== 'unknown' && <Badge tone={stateTone[state]} className="font-sans">{m.states[state]}</Badge>}
            </dd>
          </div>
          <div className="flex flex-col gap-0.5">
            <dt className="font-desc text-sm text-description">{m.target}</dt>
            <dd className="font-mono">{s.upgrade.target || t.mesh.unknown}</dd>
          </div>
        </dl>
        {op && <MeshProgress op={op} className="sm:grid-cols-2 xl:grid-cols-4" />}
        {blockers.length > 0 && !op && (
          <Callout tone="warn" title={m.blocked}>
            <MeshReasonList reasons={blockers} />
          </Callout>
        )}
        {shown && <MeshOutcome op={shown} rollback={back} onRollback={() => onAsk('rollback')} />}
        {back && !shown && (
          <div className="flex flex-wrap items-center justify-between gap-3">
            <p className="font-desc text-sm text-description">{m.previous(back, fmtDate(lang, s.upgrade.previous_until ?? undefined))}</p>
            <Button size="sm" variant="ghost" onClick={() => onAsk('rollback')} data-testid="mesh-rollback">{m.rollback}</Button>
          </div>
        )}
      </CardBody>
    </Card>
  )
}

export function MeshUpgradeCard() {
  const { status } = useMesh(true)
  const [asking, setAsking] = React.useState<MeshInterruption | null>(null)
  if (!status) return null
  return (
    <>
      <MeshUpgradeView status={status} onAsk={setAsking} />
      <MeshInterruptDialog kind={asking} status={status} onClose={() => setAsking(null)} />
    </>
  )
}

// Release controls in the deploy flow: the freeze notice and owner override, the approvals of a
// deployment and the list of deployments waiting for approval.
import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Check, ShieldCheck, X } from 'lucide-react'
import { ApiError, api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { isFrozenError } from '@/lib/release'
import type { Deployment, FrozenState, ReleasePolicy } from '@/lib/types'
import { shortId } from '@/lib/utils'
import { errorText, fmtDateTime, relTime, useLang, useT } from '@/i18n'
import { useReleaseText } from '@/i18n/release'
import { can, canDeployProduction, useEffectiveProjectRole, useMe, useOrgRole } from '@/components/shell'
import { CopyButton, Dot } from '@/components/common'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { Field, Textarea } from '@/components/ui/input'
import { Callout, toast } from '@/components/ui/feedback'

/** Like toastError, but a 403 keeps the server's reason (the release policy says who may do what). */
export function releaseToast(t: ReturnType<typeof useT>, e: unknown) {
  if (e instanceof ApiError && e.code === 'forbidden' && e.message) toast(`${t.errors.forbidden} ${t.errors.detail(e.message)}`, 'danger')
  else toast(errorText(t, e), 'danger')
}

export interface ReleaseGate {
  frozen: FrozenState | null
  effectivePolicy: ReleasePolicy | null
  /** Whether the caller's effective project role may release to production under the policy. */
  canDeploy: boolean
  owner: boolean
  /** The server's message after it refused a release for a freeze. */
  refused: string | null
  reason: string
  setReason: (v: string) => void
  /** Owners may release past the freeze with a reason. */
  needOverride: boolean
  /** The `override_reason` to send ('' = none). */
  override: string
  /** False while an owner still has to give a reason. */
  ready: boolean
  /** Records a refusal; true when `e` was a freeze refusal the dialog now explains. */
  refuse: (e: unknown) => boolean
}

/**
 * Freeze state and deployer capability of a project's production releases. `enabled` is false for
 * previews (the policy governs production only). Owners get a required override reason as soon as
 * a freeze is open or the server refused for one.
 */
export function useReleaseGate(org: string, project: string, enabled: boolean): ReleaseGate {
  const owner = can(useOrgRole(org), 'owner')
  const effRole = useEffectiveProjectRole(org, project)
  const policy = useQuery({ ...q.projectReleasePolicy(org, project), enabled })
  const effectivePolicy = enabled ? (policy.data?.effective ?? null) : null
  const frozen = enabled ? (policy.data?.frozen ?? null) : null
  const [reason, setReason] = React.useState('')
  const [refused, setRefused] = React.useState<string | null>(null)
  const needOverride = owner && (!!frozen || refused !== null)
  return {
    frozen,
    effectivePolicy,
    canDeploy: canDeployProduction(effRole, effectivePolicy),
    owner,
    refused,
    reason,
    setReason,
    needOverride,
    override: needOverride ? reason.trim() : '',
    ready: !needOverride || reason.trim() !== '',
    refuse: (e) => {
      if (!isFrozenError(e)) return false
      setRefused(e.message || '')
      return true
    },
  }
}

/** The banner of an open freeze (name and end time). */
export function FrozenBanner({ frozen, className }: { frozen: FrozenState; className?: string }) {
  const r = useReleaseText()
  const lang = useLang()
  return (
    <Callout tone="warn" title={r.gate.frozenTitle} className={className}>
      {r.gate.frozenBody(frozen.name, fmtDateTime(lang, frozen.until))}
    </Callout>
  )
}

/** What a deploy or rollback dialog shows about the release policy; nothing when nothing applies. */
export function ReleaseNotice({ gate }: { gate: ReleaseGate }) {
  const r = useReleaseText()
  if (!gate.frozen && gate.refused === null) return null
  return (
    <div className="flex flex-col gap-3" data-testid="release-notice">
      {gate.frozen ? (
        <FrozenBanner frozen={gate.frozen} />
      ) : (
        <Callout tone="warn" title={r.gate.frozenTitle}>
          {gate.refused || r.gate.refusedBody}
        </Callout>
      )}
      {gate.owner ? (
        <Field label={r.gate.reasonLabel} hint={r.gate.reasonHint} htmlFor="release-override-reason">
          <Textarea id="release-override-reason" value={gate.reason} maxLength={500} onChange={(e) => gate.setReason(e.target.value)} placeholder={r.gate.reasonPlaceholder} />
        </Field>
      ) : (
        <p className="font-desc text-sm text-description">{r.gate.memberNote}</p>
      )}
    </div>
  )
}

/** The approvals of a deployment that waits for them: progress, who decided, approve / reject. */
export function ApprovalsPanel({ org, dep, hideTitle = false }: { org: string; dep: Deployment; hideTitle?: boolean }) {
  const t = useT()
  const r = useReleaseText()
  const lang = useLang()
  const qc = useQueryClient()
  const me = useMe()
  const view = useQuery({ ...q.deploymentApprovals(org, dep.id), enabled: !!dep.awaiting_approval })
  const policy = useQuery({ ...q.projectReleasePolicy(org, dep.project_id), enabled: !!dep.awaiting_approval })
  const [comment, setComment] = React.useState('')
  const done = (message: string) => {
    toast(message)
    setComment('')
    void qc.invalidateQueries({ queryKey: qk.deployment(org, dep.id) })
    void qc.invalidateQueries({ queryKey: qk.deploymentApprovals(org, dep.id) })
    void qc.invalidateQueries({ queryKey: qk.service(org, dep.service_id) })
    void qc.invalidateQueries({ queryKey: qk.pendingApprovals(org) })
    void qc.invalidateQueries({ queryKey: qk.services(org, dep.project_id) })
  }
  const approve = useMutation({
    mutationFn: () => api.approveDeployment(org, dep.id, comment.trim() || undefined),
    onSuccess: () => done(r.approvals.approvedToast),
    onError: (e) => releaseToast(t, e),
  })
  const reject = useMutation({
    mutationFn: () => api.rejectDeployment(org, dep.id, comment.trim() || undefined),
    onSuccess: () => done(r.approvals.rejectedToast),
    onError: (e) => releaseToast(t, e),
  })
  if (!dep.awaiting_approval) return null
  const v = view.data
  // Enough approvals, but a freeze is open: the sweep releases it when the freeze ends.
  const frozen = policy.data?.frozen
  const waitsForFreeze = !!v && !!frozen && v.approved >= v.required
  return (
    <Card className={hideTitle ? 'flex flex-col gap-4' : 'flex flex-col gap-4 p-4 sm:p-5'} data-testid="approvals-panel">
      <div className="flex flex-wrap items-start justify-between gap-2">
        <div className="min-w-0">
          {!hideTitle && (
            <h3 className="flex items-center gap-2 text-lg font-medium text-title">
              <ShieldCheck className="size-4 text-description" />
              {r.approvals.title}
            </h3>
          )}
          <p className={hideTitle ? 'font-desc text-sm text-description' : 'mt-1 font-desc text-sm text-description'}>
            {r.approvals.hint}
            {dep.awaiting_since ? ` ${r.approvals.since(relTime(lang, dep.awaiting_since))}` : ''}
          </p>
        </div>
        {v && <span className="shrink-0 font-desc text-sm tabular-nums text-description">{r.approvals.progress(v.approved, v.required)}</span>}
      </div>
      {view.isError ? (
        <p role="alert" className="font-desc text-sm text-danger-fg">{errorText(t, view.error)}</p>
      ) : !v ? (
        <p className="font-desc text-sm text-description">{t.common.loading}</p>
      ) : (
        <>
          {v.approvals.length === 0 ? (
            <p className="font-desc text-sm text-description">{r.approvals.none}</p>
          ) : (
            <ul className="divide-y divide-border-light">
              {v.approvals.map((a) => (
                <li key={a.user_id + a.at} className="flex flex-col gap-1 py-2.5 first:pt-0 last:pb-0">
                  <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
                    <span className="text-base font-medium text-title">{a.user_name || shortId(a.user_id)}</span>
                    <span className="inline-flex items-center gap-1.5 text-sm text-body">
                      <Dot tone={a.decision === 'approved' ? 'ok' : 'danger'} />
                      {a.decision === 'approved' ? r.approvals.approved : r.approvals.rejected}
                    </span>
                    <span className="font-desc text-xs text-description" title={fmtDateTime(lang, a.at)}>{relTime(lang, a.at)}</span>
                  </div>
                  {a.comment && <p className="font-desc text-sm text-body [overflow-wrap:anywhere]">{a.comment}</p>}
                </li>
              ))}
            </ul>
          )}
          {waitsForFreeze ? (
            <p className="font-desc text-sm text-body" data-testid="approvals-frozen">{r.approvals.frozenApproved(frozen.name, fmtDateTime(lang, frozen.until))}</p>
          ) : v.can_approve ? (
            <div className="flex flex-col gap-3">
              {dep.created_by === me.user.id && (
                <div className="flex flex-wrap items-center justify-between gap-2" data-testid="approvals-self">
                  <p className="min-w-0 font-desc text-sm text-description">{r.approvals.selfNote}</p>
                  <CopyButton value={() => Promise.resolve(window.location.origin + window.location.pathname)} label={r.approvals.copyLink} />
                </div>
              )}
              <Field label={r.approvals.comment} hint={r.approvals.commentHint} htmlFor="approval-comment" optional={t.common.optional}>
                <Textarea id="approval-comment" value={comment} maxLength={500} onChange={(e) => setComment(e.target.value)} />
              </Field>
              <div className="flex flex-wrap justify-end gap-2">
                <Button variant="secondary" loading={reject.isPending} disabled={approve.isPending} onClick={() => reject.mutate()}>
                  <X />
                  {r.approvals.reject}
                </Button>
                <Button variant="primary" loading={approve.isPending} disabled={reject.isPending} onClick={() => approve.mutate()}>
                  <Check />
                  {r.approvals.approve}
                </Button>
              </div>
            </div>
          ) : (
            <p className="font-desc text-sm text-description" data-testid="approvals-reason">{v.reason || r.approvals.cannot}</p>
          )}
        </>
      )}
    </Card>
  )
}

/** The deployments of the org (or of one project) that wait for approval. */
export function usePendingApprovals(org: string, project?: string): Deployment[] {
  const pending = useQuery(q.pendingApprovals(org))
  return (pending.data?.items ?? []).filter((d) => !project || d.project_id === project)
}

/** The list of deployments that wait for approval, each row linking to its page. */
export function PendingApprovals({ org, project }: { org: string; project?: string }) {
  const r = useReleaseText()
  const lang = useLang()
  const items = usePendingApprovals(org, project)
  const services = useQuery({ ...q.services(org, project ?? ''), enabled: !!project })
  const projects = useQuery({ ...q.projects(org), enabled: !project })
  if (items.length === 0) return <p className="font-desc text-sm text-description">{r.pending.empty}</p>
  const label = (d: Deployment) => {
    const svc = services.data?.items.find((s) => s.id === d.service_id)?.name
    const prj = projects.data?.items.find((p) => p.id === d.project_id)?.name
    return svc ?? prj ?? ''
  }
  return (
    <ul className="divide-y divide-border-light" data-testid="pending-approvals">
      {items.map((d) => (
        <li key={d.id}>
          <Link
            to="/o/$org/services/$service/deployments/$deployment"
            params={{ org, service: d.service_id, deployment: d.id }}
            className="-mx-2 flex min-w-0 flex-col gap-0.5 rounded-md px-2 py-3 transition-colors duration-100 ease-out hover:bg-fill-weak sm:flex-row sm:items-center sm:justify-between sm:gap-4"
          >
            <span className="min-w-0">
              <span className="block truncate text-base font-medium text-title">{d.commit_message || d.image || shortId(d.id)}</span>
              <span className="block truncate font-desc text-xs text-description">{[label(d), shortId(d.id)].filter(Boolean).join(' · ')}</span>
            </span>
            <span className="shrink-0 font-desc text-xs text-description" title={fmtDateTime(lang, d.awaiting_since ?? d.created_at)}>
              {r.approvals.since(relTime(lang, d.awaiting_since ?? d.created_at))}
            </span>
          </Link>
        </li>
      ))}
    </ul>
  )
}

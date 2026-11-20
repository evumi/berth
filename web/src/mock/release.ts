// Autoscaling and release controls mock: scale, scale events, release policies, approvals and the
// freeze / approval gate of deploy and rollback.
//   ?release=enforce → deploys and rollbacks of prj_shop production obey its policy
//                      (default: the policy is shown, a deploy is not held back, so other flows keep working)
//   ?release=frozen  → enforce, with a one-off freeze that is open now
import * as F from './fixtures'
import { isFrozenNow } from './release-time'
import type { Deployment, ReleasePolicy, ScaleEvent } from '@/lib/types'
import { autoscaleBlock } from '@/lib/autoscale'

type Handler = (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>
export interface ReleaseHooks {
  on: (method: string, pattern: string, h: Handler) => void
  json: (status: number, body: unknown) => Response
  err: (status: number, code: string, message: string, field?: string) => Response
  role: () => string
  me: string
  flag: (name: string, fallback: string) => string
  /** Starts the deployment simulator for a deployment that may now run. */
  start: (d: Deployment) => void
  /** Cancels a queued deployment. */
  cancel: (d: Deployment, message: string) => void
}

const PROJECT = 'prj_shop'
const ORG = 'org_harbor'

interface Decision { user_id: string; user_name?: string; decision: 'approved' | 'rejected'; comment?: string; at: string }

export function installReleaseMock(h: ReleaseHooks) {
  const { on, json, err } = h
  const mode = h.flag('release', 'demo')
  const enforce = mode === 'enforce' || mode === 'frozen'
  const iso = (minAgo: number) => F.ago(minAgo)
  const nameOf = (id: string) => F.users.find((u) => u.id === id)?.name
  const rank = (r: string) => ({ viewer: 1, member: 2, owner: 3 })[r as 'owner'] ?? 1

  // ---------- seeds ----------
  const policies = new Map<string, ReleasePolicy>()
  policies.set(PROJECT, {
    project_id: PROJECT,
    deployers: 'member',
    required_approvals: 1,
    approvers: 'owner',
    forbid_self_approval: false,
    rollback_needs_approval: false,
    approval_timeout_hours: 24,
    freezes: [
      { name: '周日维护窗口', kind: 'weekly', start_day: 0, start_time: '02:00', end_day: 0, end_time: '04:00', timezone: 'Asia/Shanghai' },
      ...(mode === 'frozen'
        ? [{ name: 'Year-end freeze', kind: 'once' as const, start: new Date(Date.now() - 3_600_000).toISOString(), end: new Date(Date.now() + 2 * 3_600_000).toISOString() }]
        : []),
    ],
    updated_by: 'usr_lin',
    updated_at: iso(60 * 24 * 2),
  })
  let orgPolicy: ReleasePolicy | null = null
  const decisions = new Map<string, Decision[]>()

  const api = F.services.find((s) => s.id === 'svc_api')!
  api.autoscale = { min: 2, max: 6, cpu_percent: 70, qps_per_replica: 200 }
  api.replicas = 3
  const events: ScaleEvent[] = []
  const prod = 'env_shop_prod'
  const addEvent = (e: Omit<ScaleEvent, 'id' | 'service_id' | 'environment_id'> & { service?: string }) => {
    const { service, ...rest } = e
    events.unshift({ id: `sev_${events.length + 1}`, service_id: service ?? 'svc_api', environment_id: prod, ...rest })
    events.sort((a, b) => b.at.localeCompare(a.at))
  }
  const scaleDep = (service: string, actor: string, minAgo: number, status: Deployment['status']): Deployment => {
    const s = F.services.find((x) => x.id === service)!
    const at = iso(minAgo)
    const d: Deployment = { id: F.newDepId(), org_id: ORG, project_id: s.project_id, service_id: service, environment_id: prod, status, trigger: 'scale', created_by: actor, created_at: at, started_at: at, finished_at: at, image: s.source.type === 'git' ? `berth/${s.id}:scale` : s.source.image }
    F.deployments.push(d)
    F.events.set(d.id, [{ deployment_id: d.id, at, status: 'queued', message: 'Scale queued' }, { deployment_id: d.id, at, status: 'superseded', message: 'Replica count changed' }])
    return d
  }
  const d1 = scaleDep('svc_api', 'autoscale', 95, 'superseded')
  const d2 = scaleDep('svc_api', 'autoscale', 41, 'superseded')
  addEvent({ deployment_id: d1.id, from: 2, to: 3, actor: 'autoscale', reason: 'CPU 82% is above the 70% target', at: iso(95) })
  addEvent({ deployment_id: d2.id, from: 3, to: 5, actor: 'autoscale', reason: '260 requests/s per replica is above the 200 target', at: iso(41) })
  addEvent({ from: 5, to: 6, actor: 'autoscale', blocked: true, reason: 'No node has room for another replica of 1 GB', at: iso(38) })
  const d3 = scaleDep('svc_api', 'autoscale', 12, 'superseded')
  addEvent({ deployment_id: d3.id, from: 5, to: 3, actor: 'autoscale', reason: 'Load stayed below targets for 10 minutes', at: iso(12) })
  const d4 = scaleDep('svc_api', 'usr_chen', 300, 'superseded')
  addEvent({ deployment_id: d4.id, from: 2, to: 2, actor: 'usr_chen', reason: 'Autoscaling turned on', at: iso(300) })

  // One production deployment of the worker waits for approval (created by someone else).
  const w = F.services.find((s) => s.id === 'svc_worker')!
  const waiting: Deployment = {
    id: F.newDepId(), org_id: ORG, project_id: PROJECT, service_id: w.id, environment_id: prod, status: 'queued', trigger: 'manual',
    image: w.source.type === 'image' ? w.source.image : undefined, created_by: 'usr_chen', created_at: iso(25), awaiting_approval: true, awaiting_since: iso(25),
  }
  F.deployments.push(waiting)
  F.events.set(waiting.id, [{ deployment_id: waiting.id, at: waiting.created_at, status: 'queued', message: 'Waiting for 1 approval' }])

  // ---------- helpers ----------
  const effective = (project: string) => policies.get(project) ?? orgPolicy
  const frozenOf = (p: ReleasePolicy | null | undefined) => (p ? isFrozenNow(p.freezes) : null)
  // Like the real server: the stamps and scope ids in a body are ignored, never stored.
  const withStamp = (b: any, project?: string): ReleasePolicy => ({
    deployers: b.deployers,
    required_approvals: b.required_approvals,
    approvers: b.approvers,
    forbid_self_approval: !!b.forbid_self_approval,
    rollback_needs_approval: !!b.rollback_needs_approval,
    approval_timeout_hours: b.approval_timeout_hours,
    freezes: b.freezes ?? [],
    ...(project ? { project_id: project } : {}),
    updated_by: h.me,
    updated_at: new Date().toISOString(),
  })
  const validate = (p: any): Response | undefined => {
    if (!p || typeof p !== 'object') return err(422, 'invalid', 'a policy is required')
    if (!['member', 'owner'].includes(p.deployers)) return err(422, 'invalid', 'deployers must be member or owner', 'deployers')
    if (!['member', 'owner'].includes(p.approvers)) return err(422, 'invalid', 'approvers must be owner or member', 'approvers')
    if (!Number.isInteger(p.required_approvals) || p.required_approvals < 0 || p.required_approvals > 3) return err(422, 'invalid', 'required approvals must be 0 to 3', 'required_approvals')
    if (!Number.isInteger(p.approval_timeout_hours) || p.approval_timeout_hours < 1 || p.approval_timeout_hours > 168) return err(422, 'invalid', 'approval timeout must be 1 to 168 hours', 'approval_timeout_hours')
    const freezes: any[] = p.freezes ?? []
    for (const [i, f] of freezes.entries()) {
      if (!f.name?.trim()) return err(422, 'invalid', 'a freeze window needs a name', `freezes[${i}].name`)
      if (f.kind === 'once') {
        if (!(Date.parse(f.end) > Date.parse(f.start))) return err(422, 'invalid', 'the freeze must end after it starts', `freezes[${i}].end`)
      } else if (f.kind === 'weekly') {
        for (const k of ['start_time', 'end_time']) if (!/^([01]\d|2[0-3]):[0-5]\d$/.test(f[k] ?? '')) return err(422, 'invalid', 'time must be HH:MM', `freezes[${i}].${k}`)
        for (const k of ['start_day', 'end_day']) if (!Number.isInteger(f[k]) || f[k] < 0 || f[k] > 6) return err(422, 'invalid', 'day must be 0 to 6', `freezes[${i}].${k}`)
      } else return err(422, 'invalid', 'kind must be once or weekly', `freezes[${i}].kind`)
    }
    return undefined
  }
  const ownerOnly = () => (h.role() === 'owner' ? undefined : err(403, 'forbidden', 'owner role required'))

  /**
   * The release policy's say over a deploy or rollback of production. A Response refuses it;
   * `awaiting` holds it for approvals; `override` records an owner's reason.
   */
  function gate(project: string, envId: string, kind: 'deploy' | 'rollback', body: { override_reason?: string } | undefined): { response?: Response; awaiting?: boolean; override?: string } {
    const env = F.environments.find((e) => e.id === envId)
    const p = effective(project)
    if (!enforce || !p || env?.kind !== 'production') return {}
    const reason = (body?.override_reason ?? '').trim()
    if (reason && h.role() !== 'owner') return { response: err(403, 'forbidden', 'only owners can release past the release policy', 'override_reason') }
    if (reason.length > 500) return { response: err(422, 'invalid', 'the override reason is limited to 500 characters', 'override_reason') }
    if (p.deployers === 'owner' && h.role() !== 'owner') return { response: err(403, 'forbidden', 'this project lets only owners release to production') }
    const frozen = frozenOf(p)
    if (frozen && !reason) return { response: err(409, 'release_frozen', `Releases are frozen by "${frozen.name}" until ${new Date(frozen.until).toLocaleString()}`) }
    const needs = p.required_approvals > 0 && (kind === 'deploy' || p.rollback_needs_approval)
    if (reason) return { override: reason }
    return needs ? { awaiting: true } : {}
  }

  const view = (d: Deployment) => {
    const p = effective(d.project_id)
    const required = p?.required_approvals ?? 1
    const list = decisions.get(d.id) ?? []
    const approved = list.filter((x) => x.decision === 'approved').length
    let reason: string | undefined
    if (!p) reason = 'No release policy applies.'
    else if (rank(h.role()) < rank(p.approvers)) reason = p.approvers === 'owner' ? 'Only owners can approve releases of this project.' : 'Only members can approve releases of this project.'
    else if (p.forbid_self_approval && d.created_by === h.me) reason = "This project's release policy has someone else approve a release: you created this one."
    else if (list.some((x) => x.user_id === h.me)) reason = 'You already decided on this deployment.'
    return { required, approved, approvals: list, can_approve: !reason, ...(reason ? { reason } : {}) }
  }
  const pending = (id: string) => {
    const d = F.deployments.find((x) => x.id === id)
    return d?.awaiting_approval ? d : undefined
  }

  // ---------- scale ----------
  on('POST', '/orgs/:org/services/:s/scale', (m, b) => {
    if (rank(h.role()) < 2) return err(403, 'forbidden', 'member role required')
    const s = F.services.find((x) => x.id === m[2])
    if (!s) return err(404, 'not_found', 'service not found')
    const env = b?.environment_id ? F.environments.find((e) => e.id === b.environment_id) : undefined
    if (env && env.kind !== 'production') return err(422, 'invalid', 'in-place scaling applies to production only', 'environment_id')
    const n = b?.replicas
    if (!Number.isInteger(n) || n < 1 || n > 20) return err(422, 'invalid', 'replicas must be 1 to 20', 'replicas')
    if (s.paused) return err(409, 'service_paused', 'the service is paused; resume it first')
    if (s.autoscale) return err(409, 'conflict', 'automatic scaling is on: turn it off to set the replica count')
    if (autoscaleBlock(s)) return err(409, 'conflict', 'this service cannot scale in place; deploy it with the new replica count')
    const live = F.deployments.some((d) => d.service_id === s.id && d.environment_id === prod && d.status === 'live')
    if (!live) return err(409, 'conflict', 'nothing is live yet; deploy first')
    const busy = F.deployments.some((d) => d.service_id === s.id && d.environment_id === prod && !['live', 'failed', 'superseded', 'cancelled', 'rolled_back'].includes(d.status))
    if (busy) return err(409, 'conflict', 'a deployment is in progress; wait for it to finish')
    const from = s.replicas
    const d = scaleDep(s.id, h.me, 0, 'starting')
    d.finished_at = undefined
    setTimeout(() => {
      d.status = 'superseded'
      d.finished_at = new Date().toISOString()
    }, 1500)
    s.replicas = n
    addEvent({ service: s.id, deployment_id: d.id, from, to: n, actor: h.me, reason: 'Set by hand', at: new Date().toISOString() })
    return json(202, d)
  })
  on('GET', '/orgs/:org/services/:s/scale-events', (m, _b, url) => {
    const limit = Number(url.searchParams.get('limit') ?? 50)
    return json(200, { items: events.filter((e) => e.service_id === m[2]).slice(0, limit), next: '' })
  })

  // ---------- policies ----------
  on('GET', '/orgs/:org/release-policy', () => json(200, { policy: orgPolicy, frozen: frozenOf(orgPolicy) }))
  on('PUT', '/orgs/:org/release-policy', (_m, b) => {
    const e = ownerOnly() ?? validate(b)
    if (e) return e
    orgPolicy = withStamp(b)
    return json(200, { policy: orgPolicy, frozen: frozenOf(orgPolicy) })
  })
  on('DELETE', '/orgs/:org/release-policy', () => {
    const e = ownerOnly()
    if (e) return e
    orgPolicy = null
    return json(204, undefined)
  })
  const projectView = (p: string) => {
    const own = policies.get(p) ?? null
    const eff = effective(p) ?? null
    return { policy: own, effective: eff, source: own ? 'project' : eff ? 'org' : 'none', frozen: frozenOf(eff) }
  }
  on('GET', '/orgs/:org/projects/:p/release-policy', (m) => (F.projects.some((x) => x.id === m[2]) ? json(200, projectView(m[2]!)) : err(404, 'not_found', 'project not found')))
  on('PUT', '/orgs/:org/projects/:p/release-policy', (m, b) => {
    const e = ownerOnly() ?? validate(b)
    if (e) return e
    policies.set(m[2]!, withStamp(b, m[2]))
    return json(200, projectView(m[2]!))
  })
  on('DELETE', '/orgs/:org/projects/:p/release-policy', (m) => {
    const e = ownerOnly()
    if (e) return e
    policies.delete(m[2]!)
    return json(204, undefined)
  })

  // ---------- approvals ----------
  on('GET', '/orgs/:org/approvals', () => json(200, { items: F.deployments.filter((d) => d.awaiting_approval), next: '' }))
  on('GET', '/orgs/:org/deployments/:d/approvals', (m) => {
    const d = F.deployments.find((x) => x.id === m[2])
    return d ? json(200, view(d)) : err(404, 'not_found', 'deployment not found')
  })
  const decide = (decision: 'approved' | 'rejected'): Handler => (m, b) => {
    const d = F.deployments.find((x) => x.id === m[2])
    if (!d) return err(404, 'not_found', 'deployment not found')
    if (!pending(d.id)) return err(409, 'conflict', 'this deployment is not waiting for approval')
    const v = view(d)
    if (!v.can_approve) return err(403, 'forbidden', v.reason ?? 'you cannot decide on this deployment')
    const comment = (b?.comment ?? '').trim()
    if (comment.length > 500) return err(422, 'invalid', 'the comment is limited to 500 characters', 'comment')
    decisions.set(d.id, [...(decisions.get(d.id) ?? []), { user_id: h.me, user_name: nameOf(h.me), decision, ...(comment ? { comment } : {}), at: new Date().toISOString() }])
    if (decision === 'rejected') {
      d.awaiting_approval = false
      h.cancel(d, 'Rejected')
    } else if (v.approved + 1 >= v.required) {
      // The last approval during a freeze keeps the release waiting; the sweep deploys it when the freeze ends.
      const frozen = frozenOf(effective(d.project_id))
      if (frozen) {
        const list = F.events.get(d.id) ?? []
        list.push({ deployment_id: d.id, at: new Date().toISOString(), status: 'queued', message: `Approved. It deploys when the freeze ends ("${frozen.name}")` })
        F.events.set(d.id, list)
      } else {
        d.awaiting_approval = false
        h.start(d)
      }
    }
    return json(200, d)
  }
  on('POST', '/orgs/:org/deployments/:d/approve', decide('approved'))
  on('POST', '/orgs/:org/deployments/:d/reject', decide('rejected'))

  return { gate }
}

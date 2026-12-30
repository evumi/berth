import { MESH_STEPS, runningOperation, setupCancellable, validMeshDomain, type MeshOperation, type MeshOperationKind, type MeshReason, type MeshStatus } from '@/lib/mesh'
import type { BerthNode } from '@/lib/types'

type Hooks = {
  on: (method: string, pattern: string, handler: (match: RegExpMatchArray, body: any, url: URL) => Response) => void
  json: (status: number, body: unknown) => Response
  err: (status: number, code: string, message: string, field?: string) => Response
  admin: () => boolean
  flag: (name: string, fallback: string) => string
  nodes: BerthNode[]
}

const DAY = 86_400_000
const STEP_MS = 1_500
const TARGET = '0.29.9'

/**
 * ?mesh=managed (default: up to date, nothing to do) | upgrade | blocked | issues | drift | rolledback | missing |
 *       external | shared (cannot be adopted) | conflict | down | refused | overwritten | unread | disabled | private | notready
 * disabled and notready also leave only one node. Operations walk through their steps on a clock.
 */
export function installMeshMock({ on, json, err, admin, flag, nodes }: Hooks) {
  const mode = flag('mesh', 'managed')
  const at = (days: number) => new Date(Date.now() + days * DAY).toISOString()
  const ref = (id: string) => ({ id, name: nodes.find((n) => n.id === id)?.name ?? id })
  const off: MeshStatus = {
    mode: 'disabled', config_source: '', private_network: false, login_server: '', container: 'berth-headscale',
    health: 'unknown', health_since: null, health_error: '', version: '', nodes_online: 0, nodes_total: 0, memory_mb: null, checked_at: null,
    certificates: [], cert_mode: '', cert_berth_blocked: null, api_key: { prefix: '', expires_at: null, source: '', rotates: false, error: '' },
    adoption: null, drift: null, managed_at: null,
    upgrade: { available: false, target: TARGET, blocked: [], relayed_nodes: [], previous: '', previous_until: null },
    operation: null, issues: [],
    setup: { domain: 'mesh.example.com', public_ip: '203.0.113.10', dns_managed: false, blocked: [], tailscale_command: '' },
  }
  const managed: MeshStatus = {
    ...off, mode: 'managed', config_source: 'flags', login_server: 'https://mesh.example.com', health: 'ok', health_since: at(-12),
    version: TARGET, nodes_online: 3, nodes_total: 4, memory_mb: 48, checked_at: at(0), cert_mode: 'files',
    certificates: [{ host: 'mesh.example.com', not_after: at(71.5), issuer: "Let's Encrypt", error: '', restart_needed: false }],
    api_key: { prefix: 'hskey-api-1f2e', expires_at: at(88.5), source: 'database', rotates: true, error: '' },
    managed_at: at(-20), setup: null,
    upgrade: { ...off.upgrade, blocked: [{ code: 'already_current', message: 'already at the target version' }], relayed_nodes: [ref('node_home')] },
  }
  const external: MeshStatus = {
    ...managed, mode: 'external', version: '0.29.6', cert_mode: '', managed_at: null, api_key: { ...managed.api_key, source: 'environment', rotates: false },
    adoption: { available: true, reasons: [], checked_at: at(0) }, upgrade: { ...managed.upgrade, blocked: [] },
  }
  const old: MeshStatus = { ...managed, version: '0.29.6', upgrade: { ...managed.upgrade, available: true, blocked: [] } }
  const ended = (over: Partial<MeshOperation>): MeshOperation => ({
    id: 'mop_last', kind: 'upgrade', state: 'done', step: 'commit', from: '0.29.6', to: TARGET, error: '', started_at: at(-0.1), finished_at: at(-0.1), missing_nodes: [], ...over,
  })
  const kept = { previous: '0.29.6', previous_until: at(6) }
  const insecure = { code: 'insecure_version', severity: 'warning' as const, message: 'Headscale 0.29.6 lacks security fixes', params: { version: '0.29.6', min_version: '0.29.7' } }
  const hold = { code: 'hold_tailscale', severity: 'info' as const, message: 'do not upgrade Tailscale', params: { version: '0.29.6', min_version: '0.29.8' } }

  let s: MeshStatus = (() => {
    switch (mode) {
      case 'upgrade': return { ...old, issues: [insecure, hold] }
      case 'blocked': return { ...old, upgrade: { ...old.upgrade, blocked: [{ code: 'agents_updating', message: 'agents are being updated' }, { code: 'agent_offline', message: 'the agent is offline' }] } }
      case 'issues': return {
        ...managed, api_key: { ...managed.api_key, source: 'environment', rotates: false, expires_at: at(9.5) }, certificates: [{ ...managed.certificates![0]!, not_after: at(2.5), restart_needed: true }],
        cert_berth_blocked: { code: 'derp_host', message: 'the DERP host is separate' },
        issues: [
          { code: 'cert_restart', severity: 'warning', message: 'restart needed', params: { host: 'mesh.example.com' } },
          { code: 'cert_expiring', severity: 'critical', message: 'certificate expires', params: { host: 'mesh.example.com', days: '2' } },
          { code: 'api_key_expiring', severity: 'warning', message: 'API key expires', params: { days: '9' } },
        ],
      }
      case 'drift': return { ...old, drift: { code: 'drift', message: 'The container was changed outside Berth.' } }
      case 'rolledback': return {
        ...old, operation: ended({ state: 'rolled_back', step: 'verify', error: 'version check: got 0.29.6 after 60s' }),
        issues: [{ code: 'upgrade_failed', severity: 'critical', message: 'upgrade failed', params: { from: '0.29.6', to: TARGET, state: 'rolled_back' } }],
      }
      case 'missing': return {
        ...managed, upgrade: { ...managed.upgrade, ...kept }, operation: ended({ missing_nodes: [ref('node_sg1')] }),
        issues: [{ code: 'nodes_missing', severity: 'warning', message: 'nodes did not come back', nodes: [ref('node_sg1')] }],
      }
      case 'external': return external
      case 'shared': return {
        ...external, adoption: { available: false, checked_at: at(0), reasons: [
          { code: 'foreign_users', message: 'other users' }, { code: 'unknown_image', message: 'unknown image', params: { image: 'headscale/headscale:0.29.3' } }, { code: 'not_sqlite', message: 'not SQLite' },
        ] },
      }
      case 'conflict': return {
        ...external, issues: [
          { code: 'version_conflict', severity: 'critical', message: 'version conflict', params: { version: '0.29.6', min_version: '0.29.8' }, nodes: [ref('node_tokyo2')] },
          { code: 'old_tailscale', severity: 'warning', message: 'old Tailscale', params: { min_version: '1.80' }, nodes: [ref('node_home')] },
        ],
      }
      case 'down': return {
        ...managed, health: 'down', health_since: at(-0.01), health_error: 'GET /health: dial tcp 127.0.0.1:8085: connection refused',
        issues: [{ code: 'control_down', severity: 'critical', message: 'Headscale is down', params: { since: at(-0.01) } }],
      }
      case 'refused': return {
        ...managed, nodes_online: 0, nodes_total: 0, api_key: { ...managed.api_key, expires_at: null, error: "Headscale refuses the panel's API key" },
        issues: [{ code: 'api_key_refused', severity: 'critical', message: 'API key refused' }],
      }
      case 'overwritten': return {
        ...managed, cert_mode: 'berth', issues: [{ code: 'cert_overwritten', severity: 'warning', message: 'certificate overwritten', params: { host: 'mesh.example.com' } }],
      }
      case 'unread': return { ...external, health: 'unknown', version: '', nodes_online: 0, nodes_total: 0, memory_mb: null, checked_at: null, certificates: [{ host: 'mesh.example.com', not_after: null, issuer: '', error: 'i/o timeout', restart_needed: false }], api_key: { ...external.api_key, expires_at: null }, adoption: { available: false, reasons: [{ code: 'not_found', message: 'no container' }], checked_at: null } }
      case 'disabled': return off
      case 'private': return { ...off, private_network: true, setup: { ...off.setup!, blocked: [{ code: 'private_network', message: 'The nodes already reach each other over a private network.' }] } }
      case 'notready': return { ...off, setup: { ...off.setup!, domain: '', blocked: [{ code: 'tailscale_missing', message: 'no Tailscale' }, { code: 'port_in_use', message: 'port in use', params: { port: '8085' } }], tailscale_command: 'curl -fsSL https://tailscale.com/install.sh | sudo TAILSCALE_VERSION=1.104.7 sh' } }
      default: return managed
    }
  })()
  if (mode === 'disabled' || mode === 'notready') {
    nodes.splice(1)
    nodes[0]!.backend_ip = '127.0.0.1'
  }

  let after: (() => void) | null = null
  let cancelledAt = 0
  /** 409 with the reason the page translates. */
  const refuse = (reason: MeshReason) => json(409, { error: { code: 'conflict', message: reason.message, reason } })
  const start = (kind: MeshOperationKind, done: () => void, over: Partial<MeshOperation> = {}) => {
    after = done
    s = { ...s, health: kind === 'setup' ? s.health : 'unknown', operation: ended({ id: `mop_${Date.now()}`, kind, state: 'running', step: MESH_STEPS[kind][0]!, from: '', to: '', started_at: new Date().toISOString(), finished_at: null, ...over }) }
    return json(202, s)
  }
  /** Moves the running operation to where the clock says it is. */
  const tick = () => {
    const op = runningOperation(s)
    if (!op) return
    if (op.cancelling) {
      // It is taken back first; then there is no operation left.
      if (Date.now() - cancelledAt >= STEP_MS) s = { ...s, operation: null }
      return
    }
    const steps = MESH_STEPS[op.kind]
    const i = Math.floor((Date.now() - Date.parse(op.started_at)) / STEP_MS)
    if (i < steps.length) {
      s = { ...s, operation: { ...op, step: steps[i]! } }
      // The panel is away while the set-up restarts it.
      if (op.kind === 'setup' && steps[i] === 'restart') throw new TypeError('Failed to fetch')
      return
    }
    after?.()
    s = { ...s, operation: { ...op, step: steps.at(-1)!, state: 'done', finished_at: new Date().toISOString() } }
  }
  const guard = (needs?: MeshStatus['mode']) => {
    if (!admin()) return err(403, 'forbidden', 'platform admin required')
    tick()
    if (needs && s.mode !== needs) return refuse(needs === 'managed' ? { code: 'not_managed', message: 'Berth does not manage this Headscale.' } : { code: 'already_configured', message: 'This platform already has a mesh.' })
    if (needs && runningOperation(s)) return refuse({ code: 'operation_running', message: 'Another operation on Headscale is running.' })
    return null
  }
  const post = (path: string, needs: MeshStatus['mode'], run: () => Response) => on('POST', `/platform/mesh${path}`, () => guard(needs) ?? run())

  on('GET', '/platform/mesh', () => guard() ?? json(200, s))
  on('POST', '/platform/mesh/check', () => guard() ?? json(200, (s = { ...s, checked_at: s.checked_at && new Date().toISOString() })))
  on('POST', '/platform/mesh/adopt', () => {
    const g = guard()
    if (g) return g
    if (!s.drift && !s.adoption?.available) return refuse(s.adoption?.reasons?.[0] ?? { code: 'already_managed', message: 'Berth already manages this Headscale.' })
    s = { ...s, mode: 'managed', drift: null, adoption: null, cert_mode: s.cert_mode || 'files', managed_at: new Date().toISOString(), upgrade: { ...s.upgrade, available: s.version !== TARGET } }
    return json(200, s)
  })
  post('/release', 'managed', () => json(200, (s = { ...s, mode: 'external', cert_mode: '', drift: null, managed_at: null, adoption: { available: true, reasons: [], checked_at: at(0) }, upgrade: { ...s.upgrade, available: false } })))
  post('/restart', 'managed', () => start('restart', () => { s = { ...s, health: 'ok', issues: (s.issues ?? []).filter((i) => i.code !== 'cert_restart' && i.code !== 'control_down') } }))
  post('/upgrade', 'managed', () => {
    const from = s.version
    return start('upgrade', () => { s = { ...s, health: 'ok', version: TARGET, issues: [], upgrade: { ...managed.upgrade, ...kept, previous: from } } }, { from, to: TARGET })
  })
  post('/rollback', 'managed', () => {
    const to = s.upgrade.previous
    return start('rollback', () => { s = { ...s, health: 'ok', version: to, upgrade: { ...old.upgrade } } }, { from: s.version, to })
  })
  post('/api-key/rotate', 'managed', () => json(200, (s = { ...s, api_key: { ...s.api_key, prefix: 'hskey-api-9c0d', source: 'database', rotates: true, expires_at: at(90), error: '' }, issues: (s.issues ?? []).filter((i) => !i.code.startsWith('api_key')) })))
  on('PUT', '/platform/mesh/certificate', (_m, body) => {
    const g = guard('managed')
    if (g) return g
    if (body?.mode !== 'files' && body?.mode !== 'berth') return err(422, 'invalid', 'mode must be files or berth', 'mode')
    return start('certificate', () => { s = { ...s, health: 'ok', cert_mode: body.mode, issues: (s.issues ?? []).filter((i) => i.code !== 'cert_overwritten') } })
  })
  on('POST', '/platform/mesh/setup', (_m, body) => {
    const g = guard('disabled')
    if (g) return g
    if (!validMeshDomain(String(body?.domain ?? ''))) return err(422, 'invalid', 'domain must be a full domain name', 'domain')
    if (s.setup?.blocked?.length) return refuse(s.setup.blocked[0]!)
    const domain = String(body.domain)
    return start('setup', () => {
      s = { ...managed, config_source: 'database', login_server: `https://${domain}`, cert_mode: 'berth', nodes_online: 1, nodes_total: 1, upgrade: { ...managed.upgrade, relayed_nodes: [] }, certificates: [{ ...managed.certificates![0]!, host: domain }] }
    }, { dns: { type: 'A', name: domain, value: s.setup!.public_ip } })
  })
  on('POST', '/platform/mesh/setup/cancel', () => {
    const g = guard()
    if (g) return g
    if (!setupCancellable(s.operation)) return refuse({ code: 'not_cancellable', message: 'No set-up is running that could be cancelled.' })
    cancelledAt = Date.now()
    s = { ...s, operation: { ...s.operation!, cancelling: true } }
    return json(202, s)
  })
}

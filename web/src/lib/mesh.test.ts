import { describe, expect, it } from 'vitest'
import { zh } from '@/i18n/zh'
import { en } from '@/i18n/en'
import { ja } from '@/i18n/ja'
import { es } from '@/i18n/es'
import {
  MESH_POLL_IDLE,
  MESH_POLL_RUNNING,
  MESH_STEPS,
  compareVersions,
  daysUntil,
  fillText,
  issueText,
  joinVia,
  meshActions,
  meshIssues,
  meshPollInterval,
  meshRestarting,
  meshUpgradeState,
  nodeMeshIssues,
  nodesOnlineText,
  reasonText,
  rollbackVersion,
  setupCancellable,
  setupView,
  unresolvedOperation,
  upgradeBlockers,
  validMeshDomain,
  validPrivateIP,
  type MeshIssue,
  type MeshOperation,
  type MeshStatus,
} from './mesh'

const NOW = Date.parse('2026-12-30T12:00:00Z')
const status = (over: Partial<MeshStatus> = {}): MeshStatus => ({
  mode: 'managed', config_source: 'flags', private_network: false, login_server: 'https://mesh.example.com', container: 'berth-headscale',
  health: 'ok', health_since: null, health_error: '', version: '0.29.6', nodes_online: 3, nodes_total: 4, memory_mb: 48, checked_at: '2026-12-30T11:59:00Z',
  certificates: [], cert_mode: 'files', cert_berth_blocked: null, api_key: { prefix: 'k', expires_at: null, source: 'database', rotates: true, error: '' },
  adoption: null, drift: null, managed_at: null,
  upgrade: { available: true, target: '0.29.9', blocked: [], relayed_nodes: [], previous: '', previous_until: null },
  operation: null, issues: [], setup: null, ...over,
})
const op = (over: Partial<MeshOperation> = {}): MeshOperation => ({
  id: 'op1', kind: 'upgrade', state: 'running', step: 'pull', from: '0.29.6', to: '0.29.9', error: '', started_at: '', finished_at: null, missing_nodes: [], ...over,
})
const upgrade = (over: Partial<MeshStatus['upgrade']>) => ({ ...status().upgrade, ...over })
const drift = { code: 'drift', message: 'changed' }

describe('meshActions', () => {
  const adoption = (available: boolean) => ({ available, reasons: [], checked_at: null })
  it.each([
    ['disabled', status({ mode: 'disabled' }), ['setup']],
    ['disabled, on a private network', status({ mode: 'disabled', setup: { domain: '', public_ip: '', dns_managed: false, tailscale_command: '', blocked: [{ code: 'private_network', message: '' }] } }), []],
    ['external, adoptable', status({ mode: 'external', adoption: adoption(true) }), ['recheck', 'adopt']],
    ['external, not adoptable', status({ mode: 'external', adoption: adoption(false) }), ['recheck']],
    ['external, not checked', status({ mode: 'external' }), ['recheck']],
    ['managed', status(), ['recheck', 'restart', 'certificate', 'rotate_key', 'release']],
    ['managed, key from the flags', status({ api_key: { ...status().api_key, source: 'environment' } }), ['recheck', 'restart', 'certificate', 'keep_key', 'release']],
    ['managed, changed outside', status({ drift }), ['recheck', 'adopt', 'release']],
    ['running', status({ operation: op() }), []],
    ['last operation failed', status({ operation: op({ state: 'failed' }) }), ['recheck', 'restart', 'certificate', 'rotate_key', 'release']],
  ])('%s', (_name, s, want) => expect(meshActions(s)).toEqual(want))
})

describe('polling', () => {
  it('is fast only while an operation runs', () => {
    expect(meshPollInterval(undefined)).toBe(MESH_POLL_IDLE)
    expect(meshPollInterval(status())).toBe(MESH_POLL_IDLE)
    expect(meshPollInterval(status({ operation: op({ state: 'failed' }) }))).toBe(MESH_POLL_IDLE)
    expect(meshPollInterval(status({ operation: op() }))).toBe(MESH_POLL_RUNNING)
  })
  it('expects the panel to be away only around the set-up’s own restart', () => {
    const at = (o: Partial<MeshOperation>) => status({ operation: op({ kind: 'setup', ...o }) })
    expect(meshRestarting(at({ step: 'restart' }), true)).toBe(true)
    // The last answer may come from just before that step.
    expect(meshRestarting(at({ step: 'api_key' }), true)).toBe(true)
    expect(meshRestarting(at({ step: 'install' }), true)).toBe(true)
    expect(meshRestarting(at({ step: 'restart' }), false)).toBe(false)
    expect(meshRestarting(at({ step: 'dns' }), true)).toBe(false)
    expect(meshRestarting(at({ step: 'restart', state: 'done' }), true)).toBe(false)
    expect(meshRestarting(status({ operation: op({ kind: 'restart', step: 'restart' }) }), true)).toBe(false)
    expect(meshRestarting(undefined, true)).toBe(false)
  })
})

describe('upgrade and rollback', () => {
  it('compares versions with or without a leading v', () => {
    expect(compareVersions('0.29.6', 'v0.29.9')).toBe(-1)
    expect(compareVersions('0.29.10', '0.29.9')).toBe(1)
    expect(compareVersions('v0.29.9', '0.29.9')).toBe(0)
    expect(compareVersions('', '0.29.9')).toBeNull()
  })
  it.each([
    [status(), 'available'],
    [status({ mode: 'external', upgrade: upgrade({ available: false }) }), 'available'],
    [status({ version: '0.29.9', upgrade: upgrade({ available: false }) }), 'current'],
    [status({ version: '0.30.0', upgrade: upgrade({ available: false }) }), 'ahead'],
    [status({ version: '', upgrade: upgrade({ available: false }) }), 'unknown'],
    [status({ operation: op() }), 'running'],
    [status({ operation: op({ kind: 'restart', step: 'restart' }) }), 'available'],
  ])('state %#', (s, want) => expect(meshUpgradeState(s)).toBe(want))
  it('does not count "already current" as an obstacle', () => {
    expect(upgradeBlockers(status({ upgrade: upgrade({ blocked: [{ code: 'already_current', message: '' }, { code: 'agent_offline', message: '' }] }) })).map((r) => r.code)).toEqual(['agent_offline'])
    expect(upgradeBlockers(status({ upgrade: upgrade({ blocked: null }) }))).toEqual([])
  })
  it('offers the rollback until its date, on a managed container nothing is running on', () => {
    const kept = upgrade({ previous: '0.29.6', previous_until: '2027-01-06T00:00:00Z' })
    expect(rollbackVersion(status({ upgrade: kept }), NOW)).toBe('0.29.6')
    expect(rollbackVersion(status({ upgrade: kept }), Date.parse('2027-01-07T00:00:00Z'))).toBe('')
    expect(rollbackVersion(status({ upgrade: kept, mode: 'external' }), NOW)).toBe('')
    expect(rollbackVersion(status({ upgrade: kept, drift }), NOW)).toBe('')
    expect(rollbackVersion(status({ upgrade: kept, operation: op() }), NOW)).toBe('')
    expect(rollbackVersion(status(), NOW)).toBe('')
  })
  it('keeps an operation in view while it needs a look', () => {
    const kept = upgrade({ previous: '0.29.6', previous_until: null })
    const missing = [{ id: 'n1', name: 'hk-1' }]
    expect(unresolvedOperation(status({ operation: op() }))).toBeNull()
    expect(unresolvedOperation(status({ operation: op({ state: 'rolled_back' }) }))?.state).toBe('rolled_back')
    expect(unresolvedOperation(status({ operation: op({ state: 'done' }) }))).toBeNull()
    const done = op({ state: 'done', missing_nodes: [...missing, { id: 'n2', name: 'back again' }] })
    const issues: MeshIssue[] = [{ code: 'nodes_missing', severity: 'warning', message: '', nodes: missing }]
    expect(unresolvedOperation(status({ operation: done, upgrade: kept, issues }))?.missing_nodes).toEqual(missing)
    expect(unresolvedOperation(status({ operation: done, upgrade: kept }))).toBeNull()
    expect(unresolvedOperation(status({ operation: done, issues }))).toBeNull()
  })
  it('forgets a failure after a week, like the server', () => {
    const failed = status({ operation: op({ state: 'failed', finished_at: '2026-12-24T00:00:00Z' }) })
    expect(unresolvedOperation(failed, NOW)?.state).toBe('failed')
    expect(unresolvedOperation(failed, NOW + 86_400_000)).toBeNull()
  })
})

describe('set-up', () => {
  it('can be cancelled until the panel restarts', () => {
    const cancellable = MESH_STEPS.setup.filter((step) => setupCancellable(op({ kind: 'setup', step })))
    expect(cancellable).toEqual(['preflight', 'dns', 'certificate', 'install', 'api_key'])
    expect(setupCancellable(op())).toBe(false)
    expect(setupCancellable(op({ kind: 'setup', step: 'dns', state: 'failed' }))).toBe(false)
  })
  it('shows the finish only for the set-up it followed', () => {
    const s = (o: Partial<MeshOperation>) => status({ operation: op({ kind: 'setup', ...o }) })
    expect(setupView(status(), '')).toBe('form')
    expect(setupView(s({}), '')).toBe('progress')
    expect(setupView(s({ state: 'done' }), 'op1')).toBe('done')
    expect(setupView(s({ state: 'done' }), '')).toBe('form')
    expect(setupView(s({ state: 'failed' }), 'op1')).toBe('form')
  })
  it('checks the domain and the private address', () => {
    for (const ok of ['mesh.example.com', ' Mesh.Example.com ', 'a-b.co']) expect(validMeshDomain(ok), ok).toBe(true)
    for (const bad of ['', 'mesh', 'mesh..com', '-a.com', 'https://mesh.example.com', '203.0.113.10', 'mesh.example.com:443']) expect(validMeshDomain(bad), bad).toBe(false)
    for (const ok of ['10.10.0.11', '172.16.0.1', '192.168.1.2', 'fd00::1', 'fd12:3456:789a:1:2:3:4:5']) expect(validPrivateIP(ok), ok).toBe(true)
    for (const bad of ['', '203.0.113.10', '172.32.0.1', '10.0.0.256', '10.0.0.1; reboot', '127.0.0.1', 'fd00::1 --x', '2001:db8::1', 'fd00:1', 'fd00::::', 'fd00::1::2', 'fd00:1:2:3:4:5:6:7:8']) expect(validPrivateIP(bad), bad).toBe(false)
  })
  it('asks how the first extra machine is reached, and nothing otherwise', () => {
    expect(joinVia(status({ mode: 'disabled' }), 1)).toBe('ask')
    // More nodes and no mesh: they use a private network, and so must the next one.
    expect(joinVia(status({ mode: 'disabled' }), 2)).toBe('private')
    expect(joinVia(status({ mode: 'external' }), 1)).toBe('mesh')
    expect(joinVia(undefined, 1)).toBe('mesh')
  })
})

describe('texts', () => {
  const issue = (code: string, params?: Record<string, string>, over: Partial<MeshIssue> = {}): MeshIssue => ({ code, message: `server: ${code}`, severity: 'warning', params, ...over })
  it('fills every placeholder or gives up', () => {
    expect(fillText('port {port}', { port: '3478' })).toBe('port 3478')
    expect(fillText('port {port}', {})).toBeNull()
  })
  it('falls back to the server’s message for an unknown code or a missing param', () => {
    expect(reasonText(zh.mesh, { code: 'port_in_use', message: 'x', params: { port: '3478' } })).toBe('端口 3478 已被占用')
    expect(reasonText(zh.mesh, { code: 'port_in_use', message: 'a port is in use' })).toBe('a port is in use')
    expect(reasonText(zh.mesh, { code: 'brand_new', message: 'something new' })).toBe('something new')
    expect(reasonText(zh.mesh, { code: 'constructor', message: 'something new' })).toBe('something new')
    expect(reasonText(zh.mesh, { code: 'brand_new', message: '' })).toBe('brand_new')
  })
  it('says expired instead of a negative number of days', () => {
    const cert = (days: string) => issueText(en.mesh, issue('cert_expiring', { host: 'mesh.example.com', days })).title
    expect(cert('9')).toBe('Certificate of mesh.example.com: 9 days left')
    expect(cert('1')).toContain('1 day left')
    expect(cert('0')).toContain('less than a day left')
    expect(cert('-2')).toBe('The certificate of mesh.example.com has expired')
    expect(issueText(en.mesh, issue('api_key_expiring', { days: '-1' })).title).toBe(en.mesh.issues.api_key_expired!.title)
    expect(issueText(en.mesh, issue('brand_new'))).toEqual({ title: 'server: brand_new', fix: '' })
  })
  it('keeps issues about nodes apart from those of the whole mesh', () => {
    const s = status({ issues: [
      issue('old_tailscale', {}, { nodes: [{ id: 'n1', name: 'a' }, { id: 'n2', name: 'b' }] }), issue('hold_tailscale', {}, { severity: 'info' }), issue('control_down', {}, { severity: 'critical' }), issue('cert_restart', {}, { nodes: [] }),
    ] })
    expect(meshIssues(s).map((i) => i.code)).toEqual(['control_down', 'cert_restart', 'hold_tailscale'])
    expect([...nodeMeshIssues(s)].map(([id, list]) => [id, list.map((i) => i.code)])).toEqual([['n1', ['old_tailscale']], ['n2', ['old_tailscale']]])
    expect(meshIssues(status({ issues: null }))).toEqual([])
  })
  it('does not turn what is unknown into a number', () => {
    expect(nodesOnlineText(status())).toBe('3 / 4')
    expect(nodesOnlineText(status({ checked_at: null }))).toBeNull()
    expect(nodesOnlineText(status({ health: 'unknown', nodes_online: 0, nodes_total: 0 }))).toBeNull()
    // The key is refused: Headscale runs, but told nothing.
    expect(nodesOnlineText(status({ nodes_online: 0, nodes_total: 0, api_key: { ...status().api_key, error: 'refused' } }))).toBeNull()
    expect(nodesOnlineText(status({ nodes_online: 0, nodes_total: 0 }))).toBe('0 / 0')
    expect(daysUntil(null, NOW)).toBeNull()
    expect(daysUntil('0001-01-01T00:00:00Z', NOW)).toBeNull()
    expect(daysUntil('2026-12-31T13:00:00Z', NOW)).toBe(1)
    expect(daysUntil('2026-12-30T11:00:00Z', NOW)).toBe(-1)
  })
})

describe('catalogs', () => {
  const REASONS = ['not_found', 'not_running', 'not_same_instance', 'identity_unknown', 'agent_offline', 'agent_too_old', 'agent_not_root', 'podman', 'foreign_users', 'foreign_nodes', 'unsupported_container', 'mesh_address_port', 'not_sqlite', 'policy_not_database', 'key_missing', 'paths_outside_mounts', 'unknown_image', 'check_failed', 'derp_host', 'single_file_mount', 'no_acme', 'dns_not_here', 'already_current', 'operation_running', 'panel_updating', 'agents_updating', 'panel_moving', 'drift', 'no_control_node', 'not_ingress', 'no_public_ip', 'no_tun', 'port_in_use', 'address_range_in_use', 'container_exists', 'directory_exists', 'tailscale_missing', 'flags_set', 'private_network',
    // Only in refusals (error.reason).
    'already_configured', 'domain_used', 'not_cancellable', 'not_managed', 'already_managed', 'no_previous', 'rotate_failed']
  // meshadmin/types.go Issue*, and the two "expired" variants of this page.
  const ISSUES = ['control_down', 'version_conflict', 'hold_tailscale', 'insecure_version', 'old_tailscale', 'unverified_version', 'cert_expiring', 'cert_expired', 'cert_restart', 'api_key_expiring', 'api_key_expired', 'api_key_refused', 'upgrade_failed', 'rollback_failed', 'nodes_missing', 'cert_overwritten', 'env_api_key_unused']
  const holes = (text: string) => [...text.matchAll(/\{\w+\}/g)].map((x) => x[0]).sort()
  it.each([['zh', zh], ['en', en], ['ja', ja], ['es', es]] as const)('%s knows every code and step, with the same placeholders', (_lang, d) => {
    expect(Object.keys(d.mesh.reasons).sort()).toEqual([...REASONS].sort())
    expect(Object.keys(d.mesh.issues).sort()).toEqual([...ISSUES].sort())
    for (const c of REASONS) expect(holes(d.mesh.reasons[c]!), c).toEqual(holes(zh.mesh.reasons[c]!))
    for (const c of ISSUES) for (const k of ['title', 'fix'] as const) expect(holes(d.mesh.issues[c]![k]), `${c}.${k}`).toEqual(holes(zh.mesh.issues[c]![k]))
    for (const [kind, steps] of Object.entries(MESH_STEPS)) {
      expect(Object.keys(d.mesh.op.steps[kind]!), kind).toEqual(steps)
      expect(d.mesh.op.running[kind] && d.mesh.op.failed[kind], kind).toBeTruthy()
    }
    expect(d.mesh.setup.points).toHaveLength(zh.mesh.setup.points.length)
  })
})

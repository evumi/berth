import { describe, expect, it } from 'vitest'
import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { zh } from '@/i18n/zh'
import { ApiError } from '@/lib/api'
import type { MeshOperation, MeshStatus } from '@/lib/mesh'
import { MeshCardView, type MeshCardViewProps } from './mesh-card'
import { meshErrorText } from './mesh-parts'
import { MeshUpgradeView } from './mesh-upgrade'

// The SSR snapshot of the language store is Chinese, so the markup is checked against zh.
const m = zh.mesh
const noop = () => {}
const base: MeshStatus = {
  mode: 'managed', config_source: 'flags', private_network: false, login_server: 'https://mesh.example.com', container: 'berth-headscale',
  health: 'ok', health_since: null, health_error: '', version: '0.29.6', nodes_online: 3, nodes_total: 4, memory_mb: 48, checked_at: '2026-12-30T11:59:00Z',
  certificates: [{ host: 'mesh.example.com', not_after: '2099-01-01T00:00:00Z', issuer: '', error: '', restart_needed: false }],
  cert_mode: 'files', cert_berth_blocked: null, api_key: { prefix: 'k', expires_at: '2099-01-01T00:00:00Z', source: 'database', rotates: true, error: '' },
  adoption: null, drift: null, managed_at: null,
  upgrade: { available: true, target: '0.29.9', blocked: [], relayed_nodes: [], previous: '', previous_until: null },
  operation: null, issues: [], setup: null,
}
const op = (over: Partial<MeshOperation>): MeshOperation => ({ id: 'op1', kind: 'upgrade', state: 'running', step: 'pull', from: '0.29.6', to: '0.29.9', error: '', started_at: '', finished_at: null, missing_nodes: null, ...over })
const card = (over: Partial<MeshStatus> = {}, props: Partial<MeshCardViewProps> = {}) =>
  renderToStaticMarkup(createElement(MeshCardView, { status: { ...base, ...over }, onAction: noop, onRollback: noop, ...props }))
const updates = (over: Partial<MeshStatus> = {}) => renderToStaticMarkup(createElement(MeshUpgradeView, { status: { ...base, ...over }, onAsk: noop }))
const disabled = (html: string, testid: string) => new RegExp(`<button[^>]*disabled=""[^>]*data-testid="${testid}"`).test(html)

describe('MeshCardView', () => {
  it('disabled: one sentence and the set-up, or why a private network needs none', () => {
    const html = card({ mode: 'disabled' })
    expect(html).toContain(m.disabled)
    expect(html).toContain('data-testid="mesh-setup"')
    expect(html).not.toContain('data-testid="mesh-facts"')
    expect(html).not.toContain(m.recovery)
    const lan = card({ mode: 'disabled', private_network: true, setup: { domain: '', public_ip: '', dns_managed: false, tailscale_command: '', blocked: [{ code: 'private_network', message: '' }] } })
    expect(lan).toContain(m.reasons.private_network)
    expect(lan).not.toContain('data-testid="mesh-setup"')
  })
  it('external: takes it over, or says why not', () => {
    const can = card({ mode: 'external', adoption: { available: true, reasons: null, checked_at: null } })
    expect(can).toContain('data-testid="mesh-adopt"')
    expect(can).not.toContain('data-testid="mesh-restart"')
    const reasons = ['podman', 'not_sqlite', 'foreign_users'].map((code) => ({ code, message: code }))
    const two = card({ mode: 'external', adoption: { available: false, reasons: reasons.slice(0, 2), checked_at: null } })
    expect(two).not.toContain('data-testid="mesh-adopt"')
    expect(two).toContain(m.reasons.podman)
    expect(two).not.toContain('<details')
    expect(card({ mode: 'external', adoption: { available: false, reasons, checked_at: null } })).toContain('<details')
  })
  it('shows unknown, never zero, for what could not be read', () => {
    const html = card({ health: 'unknown', version: '', nodes_online: 0, nodes_total: 0, memory_mb: null, checked_at: null, certificates: null, api_key: { ...base.api_key, expires_at: null } })
    expect(html.split(`>${m.unknown}<`).length - 1).toBe(6)
    expect(html).not.toContain('0 / 0')
  })
  it('a running operation shows its steps and no buttons', () => {
    const html = card({ operation: op({}) })
    expect(html).toContain('0.29.6 → 0.29.9')
    expect(html).toMatch(new RegExp(`aria-current="step"[^]*?${m.op.steps.upgrade!.pull}`))
    expect(html).not.toContain('<button')
  })
  it('says the current step in the live region', () => {
    expect(card({ operation: op({}) })).toMatch(new RegExp(`role="status"[^]*?sr-only">${m.op.steps.upgrade!.pull}<[^]*?<ol`))
  })
  it('a refused API key is an issue, and leaves the node count unknown', () => {
    const html = card({ nodes_online: 0, nodes_total: 0, api_key: { ...base.api_key, error: 'refused in English' }, issues: [{ code: 'api_key_refused', severity: 'critical', message: '' }] })
    expect(html).toContain(m.issues.api_key_refused!.title)
    expect(html).not.toContain('0 / 0')
    expect(html).not.toContain('refused in English')
  })
  it('the panel’s own restart is not an error', () => {
    const html = card({ mode: 'disabled', operation: op({ kind: 'setup', step: 'api_key', from: '', to: '' }) }, { restarting: true })
    expect(html).toContain(m.restarting)
    expect(html).toMatch(new RegExp(`aria-current="step"[^]*?${m.op.steps.setup!.restart}`))
    expect(html).not.toContain(m.unreachable)
  })
  it('a failed upgrade is said once, with the nodes and the way back', () => {
    const html = card({
      operation: op({ state: 'done', step: 'commit', missing_nodes: [{ id: 'n1', name: 'hk-1' }] }), issues: [{ code: 'nodes_missing', severity: 'warning', message: '', nodes: [{ id: 'n1', name: 'hk-1' }] }], upgrade: { ...base.upgrade, previous: '0.29.6', previous_until: '2099-01-01T00:00:00Z' },
    })
    expect(html).toContain(m.op.missing('hk-1'))
    expect(html).toContain(`>${m.updates.rollback}</button>`)
    const back = card({
      operation: op({ state: 'rolled_back', error: 'no answer' }), issues: [{ code: 'upgrade_failed', severity: 'critical', message: '', params: { from: '0.29.6', to: '0.29.9', state: 'rolled_back' } }],
    })
    expect(back).toContain('no answer')
    expect(back).not.toContain('data-testid="mesh-issues"')
  })
  it('a container changed outside only leaves looking, taking over and handing back', () => {
    const html = card({ drift: { code: 'not_same_instance', message: '' } })
    expect(html).toContain(m.reasons.not_same_instance)
    for (const id of ['recheck', 'adopt', 'release']) expect(html, id).toContain(`data-testid="mesh-${id}"`)
    for (const id of ['restart', 'certificate', 'rotate_key']) expect(html, id).not.toContain(`data-testid="mesh-${id}"`)
    expect(html.split('data-testid="mesh-adopt"').length - 1).toBe(1)
  })
})

describe('meshErrorText', () => {
  const refusal = (code: string, params?: Record<string, string>) => new ApiError(409, 'conflict', 'server says', undefined, undefined, true, undefined, undefined, { code, message: 'server says', params })
  it('translates the reason, and shows the server’s sentence for one it does not know', () => {
    expect(meshErrorText(zh, refusal('dns_not_here'))).toBe(m.reasons.dns_not_here)
    expect(meshErrorText(zh, refusal('rotate_failed', { detail: 'timeout' }))).toContain('timeout')
    for (const e of [refusal('invalid'), refusal('rotate_failed'), new ApiError(409, 'conflict', 'server says')]) expect(meshErrorText(zh, e)).toContain('server says')
  })
})

describe('MeshUpgradeView', () => {
  it('is not there without a mesh', () => expect(updates({ mode: 'disabled' })).toBe(''))
  it('offers the upgrade, or says what is in the way', () => {
    expect(disabled(updates(), 'mesh-upgrade-start')).toBe(false)
    const html = updates({ upgrade: { ...base.upgrade, blocked: [{ code: 'panel_moving', message: '' }] } })
    expect(disabled(html, 'mesh-upgrade-start')).toBe(true)
    expect(html).toContain(m.reasons.panel_moving)
  })
  it('external: versions and the manual steps only', () => {
    const html = updates({ mode: 'external' })
    expect(html).toContain('DEPLOYMENT.zh-CN.md#84')
    expect(html).not.toContain('<button')
  })
  it('keeps the way back until its date', () => {
    const kept = { ...base.upgrade, available: false, previous: '0.29.6', previous_until: '2099-01-01T00:00:00Z' }
    expect(updates({ version: '0.29.9', upgrade: kept })).toContain('data-testid="mesh-rollback"')
    expect(updates({ version: '0.29.9', upgrade: { ...kept, previous_until: '2020-01-01T00:00:00Z' } })).not.toContain('data-testid="mesh-rollback"')
  })
})

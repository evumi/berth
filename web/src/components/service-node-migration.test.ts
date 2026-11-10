import { describe, expect, it } from 'vitest'
import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { zh } from '@/i18n/zh'
import type { ServiceMigration, ServiceMigrationsView } from '@/lib/types'
import { isMoving, NodeMigrationView, sourceNote, type NodeMigrationViewProps } from './service-node-migration'

// The SSR snapshot of the language store is Chinese, so the markup is checked against zh.
const m = zh.nodeMigration
const unset = '0001-01-01T00:00:00Z'
const noop = () => {}
const fmt = (iso: string) => `at ${iso}`
const escape = (s: string) => s.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;').replace(/'/g, '&#x27;')

function view(over: Partial<ServiceMigrationsView> = {}): ServiceMigrationsView {
  return {
    environment_id: 'env_p', has_volumes: true, volume_node_id: 'nod_us', retention_hours: 72, migrations: [],
    nodes: [
      { id: 'nod_us', name: 'us-1', region: 'us-west', current: true, eligible: false },
      { id: 'nod_hk', name: 'hk-1', region: 'hk', current: false, eligible: true },
      { id: 'nod_sg', name: 'sg-1', region: '', current: false, eligible: false },
    ],
    ...over,
  }
}
function mig(over: Partial<ServiceMigration> = {}): ServiceMigration {
  return {
    id: 'mig_1', service_id: 'svc', environment_id: 'env_p', from_node_id: 'nod_us', to_node_id: 'nod_hk', state: 'done', phase: 'switched', reason: '',
    volumes: ['berth-a-data'], created_at: '2026-11-10T12:00:00Z', finished_at: '2026-11-10T12:05:00Z', source_cleanup_at: '2026-11-13T12:05:00Z', source_removed_at: unset, ...over,
  }
}
function render(p: Partial<NodeMigrationViewProps> = {}) {
  return renderToStaticMarkup(createElement(NodeMigrationView, {
    serviceName: 'analytics', view: view(), target: '', confirm: '', formatTime: fmt, onTarget: noop, onConfirm: noop, onStart: noop, ...p,
  }))
}
const startDisabled = (html: string) => /<button[^>]*disabled=""[^>]*data-testid="node-migration-start"/.test(html)

describe('NodeMigrationView', () => {
  it('says where the volumes are, that the service stops, and how long the old copy is kept', () => {
    const html = render()
    expect(html).toContain(escape(m.current('us-1', 'us-west')))
    expect(html).toContain(m.downtimeTitle)
    expect(html).toContain(m.downtime)
    expect(html).toContain(escape(m.retention(72)))
    expect(m.retention(72)).toContain('3 天')
    expect(html).not.toContain('data-testid="node-migration-history"')
  })
  it('starts only with a destination and the exact service name', () => {
    expect(startDisabled(render())).toBe(true)
    expect(startDisabled(render({ target: 'nod_hk' }))).toBe(true)
    expect(startDisabled(render({ target: 'nod_hk', confirm: 'Analytics' }))).toBe(true)
    expect(startDisabled(render({ confirm: 'analytics' }))).toBe(true)
    expect(startDisabled(render({ target: 'nod_hk', confirm: 'analytics' }))).toBe(false)
  })
  it('shows how much of the volumes has been copied while the copy runs', () => {
    const copying = render({ view: view({ migrations: [mig({ state: 'moving', phase: 'copying', copied_bytes: 5 * 1024 ** 3 })] }) })
    expect(copying).toContain('data-testid="node-migration-copied"')
    expect(copying).toContain(escape(m.copied('5.0 GiB')))
    // nothing before the first bytes, and not on a finished move
    expect(render({ view: view({ migrations: [mig({ state: 'moving', phase: 'copying', copied_bytes: 0 })] }) })).not.toContain('node-migration-copied')
    expect(render({ view: view({ migrations: [mig({ copied_bytes: 5 * 1024 ** 3 })] }) })).not.toContain('node-migration-copied')
  })
  it('disables a node of another architecture than the image and says why', () => {
    const nodes = [...view().nodes, { id: 'nod_arm', name: 'arm-1', region: 'hk', current: false, eligible: false, reason: 'arch_mismatch', arch: 'arm64' }]
    const html = render({ view: view({ image_arch: 'amd64', nodes }) })
    expect(html).toMatch(/<option[^>]*disabled=""[^>]*value="nod_arm"|<option[^>]*value="nod_arm"[^>]*disabled=""/)
    expect(html).toContain(escape(m.archMismatch('arm64', 'amd64')))
    expect(html).toContain('data-testid="node-migration-arch"')
    expect(html).toContain(escape(m.archMismatchNote('arm-1', 'amd64')))
    // another reason keeps the generic label, and no note without a mismatch
    expect(html).toContain(`sg-1 · ${m.noRegion} · ${m.unavailable}`)
    expect(render()).not.toContain('data-testid="node-migration-arch"')
  })
  it('offers no move without another available worker, or before the service has volumes anywhere', () => {
    const none = render({ view: view({ nodes: view().nodes.filter((n) => n.id !== 'nod_hk') }) })
    expect(none).toContain(m.noTargets)
    expect(none).not.toContain('data-testid="node-migration-start"')
    const fresh = render({ view: view({ volume_node_id: '', nodes: view().nodes.map((n) => ({ ...n, current: false })) }) })
    expect(fresh).toContain(m.notDeployed)
    expect(fresh).not.toContain('data-testid="node-migration-start"')
  })
  it('a running move shows its step and blocks a second one', () => {
    const v = view({ migrations: [mig({ state: 'moving', phase: 'copying', finished_at: unset, source_cleanup_at: unset })] })
    expect(isMoving(v)).toBe(true)
    const html = render({ view: v, target: 'nod_hk', confirm: 'analytics' })
    expect(html).toContain(m.phases.copying)
    expect(html).toContain(m.states.moving)
    expect(html).toContain(escape(m.route('us-1', 'hk-1')))
    expect(startDisabled(html)).toBe(true)
  })
  it('a failed move shows why', () => {
    const html = render({ view: view({ migrations: [mig({ state: 'failed', phase: 'copying', reason: 'volume transfer failed; source data retained', source_cleanup_at: unset })] }) })
    expect(html).toContain(m.states.failed)
    expect(html).toContain('volume transfer failed; source data retained')
    expect(isMoving(view({ migrations: [mig({ state: 'failed' })] }))).toBe(false)
  })
})

describe('DNS after the move', () => {
  it('names the hostnames that would be served across regions from the chosen node', () => {
    const nodes = view().nodes.map((n) => (n.id === 'nod_hk' ? { ...n, dns_cross_region: ['shop.example.com'], dns_recommended: ['hk-1'] } : n))
    const html = render({ view: view({ nodes }), target: 'nod_hk' })
    expect(html).toContain(escape(m.dnsCrossRegion('shop.example.com', 'hk-1')))
    // Not before a node is chosen, and not for a node whose move changes nothing for DNS.
    expect(render({ view: view({ nodes }) })).not.toContain('data-testid="node-migration-dns"')
    expect(render({ target: 'nod_hk' })).not.toContain('data-testid="node-migration-dns"')
  })
})

describe('sourceNote', () => {
  it('tells what became of the volumes on the old node', () => {
    expect(sourceNote(m, mig(), fmt)).toBe(m.keptUntil('at 2026-11-13T12:05:00Z'))
    expect(sourceNote(m, mig({ source_removed_at: '2026-11-13T12:10:00Z' }), fmt)).toBe(m.sourceRemoved)
    expect(sourceNote(m, mig({ source_cleanup_at: unset }), fmt)).toBe(m.sourceKept)
    // Failed before the switch: the old node still has the only data, nothing was left behind.
    expect(sourceNote(m, mig({ state: 'failed', phase: 'copying', source_cleanup_at: unset }), fmt)).toBeNull()
    // Failed after it: the destination has the data and the old copy is not removed for the admin.
    expect(sourceNote(m, mig({ state: 'failed', phase: 'switched', source_cleanup_at: unset }), fmt)).toBe(m.sourceKept)
    expect(sourceNote(m, mig({ state: 'moving', phase: 'copying', source_cleanup_at: unset }), fmt)).toBeNull()
  })
})

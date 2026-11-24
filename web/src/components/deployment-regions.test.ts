import { describe, expect, it } from 'vitest'
import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { zh } from '@/i18n/zh'
import { initRegions, regionsReducer, type RegionsAction } from '@/lib/regions'
import type { PlacementPlan, RegionOption } from '@/lib/types'
import { RegionsView, type RegionsViewProps } from './deployment-regions'

// The SSR snapshot of the language store is Chinese, so the markup is checked against zh.
const r = zh.regions
const options: RegionOption[] = [
  { region: 'hk', workers: 2, available: true },
  { region: 'sg', workers: 0, available: false },
  { region: 'us-west', workers: 1, available: true },
]
const noop = () => {}
const engineOptions: RegionOption[] = [
  { region: 'hk', workers: 2, available: true, engines: ['podman', 'docker'] },
  { region: 'sg', workers: 0, available: false, engines: ['podman'] },
  { region: 'us-west', workers: 1, available: true },
]
const escape = (s: string) => s.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;').replace(/'/g, '&#x27;')

function render(p: Partial<RegionsViewProps> & { saved?: string[]; actions?: RegionsAction[] } = {}) {
  const state = p.state ?? (p.actions ?? []).reduce(regionsReducer, initRegions(p.saved ?? []))
  return renderToStaticMarkup(createElement(RegionsView, {
    title: r.title, description: r.description, state, options, canWrite: true, readonlyNote: r.readonly,
    onToggle: noop, onAuto: noop, onReset: noop, onSave: noop, ...p,
  }))
}
function plan(over: Partial<PlacementPlan>): PlacementPlan {
  return {
    environment_id: 'env_p', mode: 'selected', deployment_regions: ['hk'], replicas: 1, requirement: 'none',
    regions: [{ region: 'hk', selected: true, available: true, instances: 1 }],
    instances: [{ id: 'ins_1', state: 'healthy', node_name: 'hk-1', region: 'hk', in_selection: true }],
    volume: null, conflicts: [], warnings: [], ...over,
  }
}
const checked = (html: string, testid: string) => new RegExp(`aria-checked="true"[^>]*data-testid="${testid}"`).test(html)
const unchecked = (html: string, testid: string) => new RegExp(`aria-checked="false"[^>]*data-testid="${testid}"`).test(html)

describe('RegionsView', () => {
  it('shows the engines of each region under its name as visible text, only when the panel reports them', () => {
    const html = render({ options: engineOptions })
    expect(html).toContain(`data-testid="region-engines-hk">${r.enginesHint('Docker · Podman')}<`)
    expect(html).toContain(`data-testid="region-engines-sg">${r.enginesHint('Podman')}<`)
    expect(html).not.toMatch(/title="[^"]*Podman/)
    expect(html).not.toContain('region-engines-us-west')
    expect(render()).not.toContain('region-engines-')
  })
  it('names the engine of the volume node', () => {
    const p = plan({ volume: { node_name: 'hk-1', region: 'hk', in_selection: true, container_engine: 'podman' } })
    expect(render({ saved: ['hk'], current: p })).toContain(escape(r.volume('hk-1', 'hk', 'Podman')))
  })
  it('shows Auto (Berth schedules) selected by default, with its explanation and no order', () => {
    const html = render()
    expect(checked(html, 'regions-auto')).toBe(true)
    expect(html).toContain(r.auto)
    expect(html).toContain(r.autoHint)
    for (const o of options) expect(unchecked(html, `region-option-${o.region}`)).toBe(true)
    expect(html).not.toContain('data-testid="regions-order"')
  })
  it('a cleared selection is Auto again', () => {
    const html = render({ saved: ['hk'], actions: [{ type: 'toggle', region: 'hk' }] })
    expect(checked(html, 'regions-auto')).toBe(true)
  })
  it('selecting regions unselects Auto and numbers them in the order picked', () => {
    const html = render({ actions: [{ type: 'toggle', region: 'us-west' }, { type: 'toggle', region: 'hk' }] })
    expect(unchecked(html, 'regions-auto')).toBe(true)
    expect(checked(html, 'region-option-us-west')).toBe(true)
    expect(checked(html, 'region-option-hk')).toBe(true)
    expect(unchecked(html, 'region-option-sg')).toBe(true)
    const chips = [...html.matchAll(/data-testid="regions-order-chip"><span[^>]*>(\d+)<\/span>([^<]+)</g)].map((m) => `${m[1]} ${m[2]}`)
    expect(chips).toEqual(['1 us-west', '2 hk'])
  })
  it('marks each region available or without a schedulable worker, never node details', () => {
    const html = render()
    expect(html).toMatch(new RegExp(`data-testid="region-availability-hk" data-available="true">${r.available}<`))
    expect(html).toMatch(new RegExp(`data-testid="region-availability-sg" data-available="false">${r.unavailable}<`))
    expect(html).not.toContain('workers')
  })
  it('shows the current placement: replicas, per-region counts, members and instances outside', () => {
    const current = plan({
      deployment_regions: ['hk'], replicas: 2,
      regions: [{ region: 'hk', selected: true, available: true, instances: 1 }, { region: 'sg', selected: false, available: false, instances: 1 }],
      instances: [{ id: 'a', state: 'healthy', node_name: 'hk-1', region: 'hk', in_selection: true, member: 1, role: 'replica' }, { id: 'b', state: 'healthy', node_name: 'sg-1', region: 'sg', in_selection: false, member: 0, role: 'primary' }],
      requirement: 'replication',
    })
    const html = render({ saved: ['hk'], current, envName: 'production' })
    expect(html).toContain(r.replicas(2))
    expect(html).toContain(`hk · 1 ${r.roles.replica}`)
    expect(html).toContain(`sg · 1 ${r.roles.primary}`)
    expect(html).toContain(r.outside)
    expect(html).toContain(r.someOutside)
  })
  it('check result: redeploy needed to apply', () => {
    const html = render({ actions: [{ type: 'toggle', region: 'hk' }], check: plan({ requirement: 'redeploy' }) })
    expect(html).toContain('data-requirement="redeploy"')
    expect(html).toContain(r.requirement.redeployTitle)
  })
  it('check result: replication move explains the primary switchover and that old volumes stay', () => {
    const html = render({ actions: [{ type: 'toggle', region: 'hk' }], check: plan({ requirement: 'replication' }) })
    expect(html).toContain(r.requirement.replicationTitle)
    expect(html).toContain(escape(r.requirement.replication))
    expect(r.requirement.replication).toContain('主节点')
    expect(r.requirement.replication).toContain('数据卷会保留')
  })
  it('check result: data migration required lists kind, environment, node and region, and blocks saving', () => {
    const conflicts = [
      { environment_id: 'env_p', environment_name: 'production', kind: 'volume', node_name: 'hk-1', region: 'hk', message: 'volumes are on node hk-1 (region hk)' },
      { environment_id: 'env_p', environment_name: 'production', kind: 'external_access', node_name: 'hk-1', region: 'hk', message: 'port' },
    ]
    const html = render({ saved: ['hk'], actions: [{ type: 'toggle', region: 'hk' }, { type: 'toggle', region: 'us-west' }], check: plan({ requirement: 'data_migration_required', conflicts }) })
    expect(html).toContain(r.requirement.migrationTitle)
    expect(html).toContain(escape(r.conflict(r.conflictKinds.volume!, 'production', 'hk-1', 'hk')))
    expect(html).toContain(escape(r.conflict(r.conflictKinds.external_access!, 'production', 'hk-1', 'hk')))
    expect(html).toMatch(/<button[^>]*disabled=""[^>]*data-testid="regions-save"/)
  })
  it('warns when replicas are fewer than regions and when volumes pin a service to one region', () => {
    const check = plan({
      deployment_regions: ['hk', 'us-west', 'sg'], replicas: 1,
      regions: [{ region: 'hk', selected: true, available: true, instances: 1 }, { region: 'us-west', selected: true, available: true, instances: 0 }, { region: 'sg', selected: true, available: false, instances: 0 }],
      warnings: [
        { code: 'replicas_below_regions', message: 'x' },
        { code: 'volume_single_region', message: 'y' },
        { code: 'region_unschedulable', message: 'region sg' },
        { code: 'region_unschedulable', message: 'region sg' },
      ],
    })
    const html = render({ actions: [{ type: 'toggle', region: 'hk' }, { type: 'toggle', region: 'us-west' }, { type: 'toggle', region: 'sg' }], check })
    expect(html).toContain(escape(r.warnings.replicas_below_regions(1, 3)))
    expect(html).toContain(escape(r.warnings.volume_single_region))
    expect(html.match(/data-testid="regions-warning-region_unschedulable"/g)).toHaveLength(1)
    expect(html).toContain(escape(r.warnings.region_unschedulable('sg')))
  })
  it('names the selected regions whose workers cannot run the current image', () => {
    const check = plan({
      deployment_regions: ['hk', 'sg'], image_arch: 'amd64',
      regions: [{ region: 'hk', selected: true, available: true, instances: 1, arch_mismatch: true }, { region: 'sg', selected: true, available: true, instances: 0 }],
      warnings: [{ code: 'region_arch_mismatch', message: 'server text' }],
    })
    const html = render({ actions: [{ type: 'toggle', region: 'hk' }, { type: 'toggle', region: 'sg' }], check })
    expect(html).toContain('data-testid="regions-warning-region_arch_mismatch"')
    expect(html).toContain(escape(r.warnings.region_arch_mismatch('hk', 'amd64')))
    expect(html).not.toContain('server text')
  })
  it('says which hostnames point to an ingress in another region, for a saved list and for a draft', () => {
    const dns = [{ host: 'shop.example.com', points_to: ['hk-1 (hk)'], recommended: ['us-1 (us-west)'] }, { host: 'www.example.com', points_to: ['hk-1 (hk)'], recommended: ['us-1 (us-west)'] }]
    const warned = plan({ deployment_regions: ['us-west'], dns, warnings: [{ code: 'dns_cross_region', message: 'm' }] })
    const text = escape(r.warnings.dns_cross_region('shop.example.com, www.example.com', 'hk-1 (hk)', 'us-1 (us-west)'))
    expect(render({ saved: ['us-west'], current: warned })).toContain(text)
    expect(render({ actions: [{ type: 'toggle', region: 'us-west' }], check: warned })).toContain(text)
    // A panel that sends the code without the list still shows its message.
    expect(render({ saved: ['us-west'], current: plan({ deployment_regions: ['us-west'], warnings: [{ code: 'dns_cross_region', message: 'from the server' }] }) })).toContain('from the server')
  })
  it('a 409 on save shows the conflicts and keeps the selection', () => {
    const conflict = { environment_id: 'env_p', environment_name: 'production', kind: 'volume', node_name: 'singapore-1', region: 'sg', message: 'm' }
    const html = render({ saved: ['sg'], actions: [{ type: 'toggle', region: 'sg' }, { type: 'toggle', region: 'hk' }, { type: 'conflicts', conflicts: [conflict] }] })
    expect(html).toContain(r.saveFailedTitle)
    expect(html).toContain('data-testid="regions-save-conflicts"')
    expect(html).toContain(escape(r.conflict(r.conflictKinds.volume!, 'production', 'singapore-1', 'sg')))
    expect(checked(html, 'region-option-hk')).toBe(true)
    expect(unchecked(html, 'region-option-sg')).toBe(true)
  })
  it('keeps the volume warning after the save: a saved list that moves nothing still says the service stays on its volume node', () => {
    const volume = { node_name: 'hk-1', region: 'hk', in_selection: true }
    const current = plan({
      deployment_regions: ['us-west', 'hk'], volume,
      warnings: [{ code: 'volume_single_region', message: 'y' }, { code: 'region_unschedulable', message: 'region sg' }],
    })
    const html = render({ saved: ['us-west', 'hk'], current })
    expect(html).toContain(escape(r.warnings.volume_single_region))
    expect(html).toContain('data-testid="regions-warning-region_unschedulable"')
    // Not a check of an unsaved list: no "nothing to move" verdict next to the warning.
    expect(html).not.toContain(r.requirement.none)
    expect(html).toContain(r.saveHintVolume)
    expect(html).not.toContain(r.saveHint)
  })
  it('a saved list without warnings stays quiet, and a service without volumes keeps the plain hint', () => {
    const html = render({ saved: ['hk'], current: plan({}) })
    expect(html).not.toContain('data-testid="regions-plan"')
    expect(html).toContain(r.saveHint)
  })
  it('never promises that a deployment moves a volume into the selection', () => {
    const current = plan({
      deployment_regions: ['us-west'],
      instances: [{ id: 'ins_1', state: 'healthy', node_name: 'hk-1', region: 'hk', in_selection: false }],
      volume: { node_name: 'hk-1', region: 'hk', in_selection: false },
    })
    const html = render({ saved: ['us-west'], current })
    expect(html).toContain(escape(r.someOutsideVolume))
    expect(html).not.toContain(r.someOutside)
    // Stateless instances outside the selection are still replaced by the next deployment.
    const stateless = render({ saved: ['us-west'], current: plan({ deployment_regions: ['us-west'], instances: [{ id: 'ins_1', state: 'healthy', node_name: 'hk-1', region: 'hk', in_selection: false }] }) })
    expect(stateless).toContain(r.someOutside)
  })
  it('offers "save and deploy" only for an unsaved list whose check says a deployment applies it', () => {
    const toggle: RegionsAction[] = [{ type: 'toggle', region: 'hk' }]
    const withHandler = (check: PlacementPlan | undefined, actions = toggle) => render({ actions, check, onSaveAndDeploy: noop })
    expect(withHandler(plan({ requirement: 'redeploy' }))).toContain('data-testid="regions-save-deploy"')
    expect(withHandler(plan({ requirement: 'replication' }))).toContain(r.saveAndDeploy)
    expect(withHandler(plan({ requirement: 'none' }))).not.toContain('data-testid="regions-save-deploy"')
    // Volumes outside the selection: nothing can be saved, so nothing is deployed either.
    expect(withHandler(plan({ requirement: 'data_migration_required' }))).not.toContain('data-testid="regions-save-deploy"')
    expect(withHandler(undefined)).not.toContain('data-testid="regions-save-deploy"')
    expect(withHandler(plan({ requirement: 'redeploy' }), [])).not.toContain('data-testid="regions-save-deploy"')
    // Views without a deploy action (the project Valkey deploys itself) never show it.
    expect(render({ actions: toggle, check: plan({ requirement: 'redeploy' }) })).not.toContain('data-testid="regions-save-deploy"')
  })
  it('after saving, a list that needs a deployment says "redeploy to apply" with the deploy link', () => {
    const html = render({
      actions: [{ type: 'toggle', region: 'hk' }, { type: 'saved', saved: ['hk'], requirement: 'redeploy' }],
      current: plan({ requirement: 'redeploy' }),
      applyAction: createElement('a', { href: '/deploy' }, 'deploy-link'),
    })
    expect(html).toContain(r.applyTitle)
    expect(html).toContain(r.apply)
    expect(html).toContain('deploy-link')
  })
  it('right after saving, "redeploy to apply" shows even before the placement refreshes', () => {
    const html = render({ actions: [{ type: 'toggle', region: 'hk' }, { type: 'saved', saved: ['hk'], requirement: 'replication' }], current: plan({ mode: 'auto', deployment_regions: [] }) })
    expect(html).toContain(r.applyTitle)
    expect(html).not.toContain(r.requirement.replicationTitle)
    expect(render({ actions: [{ type: 'toggle', region: 'hk' }, { type: 'saved', saved: ['hk'], requirement: 'none' }], current: plan({}) })).not.toContain(r.applyTitle)
  })
  it('viewers see the state read-only: every option disabled, no save bar', () => {
    const html = render({ saved: ['hk'], canWrite: false })
    expect(html).toMatch(/aria-checked="false" disabled=""[^>]*data-testid="regions-auto"/)
    expect(html).toMatch(/aria-checked="true" disabled=""[^>]*data-testid="region-option-hk"/)
    expect(html).not.toContain('data-testid="regions-save"')
    expect(html).toContain(r.readonly)
  })
})

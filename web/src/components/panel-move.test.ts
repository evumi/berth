import { describe, expect, it } from 'vitest'
import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { zh } from '@/i18n/zh'
import type { BerthNode, PanelMove, PanelMoveNode, PanelMoveStatus } from '@/lib/types'
import { moveTargets, PanelMoveView, type PanelMoveViewProps } from './panel-move'

// The SSR snapshot of the language store is Chinese, so the markup is checked against zh.
const m = zh.panelMove
const noop = () => {}
const node = (over: Partial<BerthNode>): BerthNode => ({ id: 'nod_hk', name: 'hk-1', status: 'online', backend_ip: '100.64.0.9', region: 'hk', ...over }) as BerthNode
const nodes = [node({}), node({ id: 'nod_ctl', name: 'control', backend_ip: '127.0.0.1' }), node({ id: 'nod_down', name: 'down-1', status: 'offline' })]
const move = (over: Partial<PanelMove> = {}): PanelMove => ({
  id: 'pmv_1', target_node_id: 'nod_hk', target_node_name: 'hk-1', grpc_endpoint: '100.64.0.9:7001', http_backend: 'http://100.64.0.9:7000',
  phase: 'prepared', created_at: '2026-11-10T12:00:00Z', switched_at: '0001-01-01T00:00:00Z', promoted_at: '0001-01-01T00:00:00Z', ...over,
})
const moveNode = (over: Partial<PanelMoveNode> = {}): PanelMoveNode => ({ id: 'nod_us', name: 'us-1', connected: true, knows_new_panel: true, endpoints_supported: true, epoch_supported: true, ...over })
const status = (over: Partial<PanelMoveStatus> = {}): PanelMoveStatus => ({ move: null, nodes: [], blockers: [], warnings: [], ...over })
function render(p: Partial<PanelMoveViewProps> = {}) {
  return renderToStaticMarkup(createElement(PanelMoveView, {
    status: status(), nodes, target: '', confirm: '', force: false,
    onTarget: noop, onConfirm: noop, onForce: noop, onStart: noop, onSwitch: noop, onCancel: noop, onComplete: noop, ...p,
  }))
}
const disabled = (html: string, testid: string) => new RegExp(`<button[^>]*disabled=""[^>]*data-testid="${testid}"`).test(html)

describe('moveTargets', () => {
  it('offers online nodes on the mesh, never the panel’s own machine or a node that is down', () => {
    expect(moveTargets(nodes).map((n) => n.id)).toEqual(['nod_hk'])
    expect(moveTargets([node({ offline_state: 'moving' as BerthNode['offline_state'] })])).toEqual([])
    expect(moveTargets([node({ backend_ip: '' })])).toEqual([])
  })
})

describe('PanelMoveView', () => {
  it('without a move: choose a destination, and say what stays on this machine', () => {
    const html = render()
    expect(html).toContain(m.scope)
    expect(html).toContain('data-testid="panel-move-target"')
    expect(disabled(html, 'panel-move-start')).toBe(true)
    expect(disabled(render({ target: 'nod_hk' }), 'panel-move-start')).toBe(false)
    expect(render({ nodes: [nodes[1]!] })).toContain(m.noTargets)
  })
  it('a prepared move shows how far the node got by itself; nothing is typed on the node', () => {
    const waiting = status({ move: move(), role: 'source', standby: 'standby', target_step: 'waiting', nodes: [moveNode()] })
    const html = render({ status: waiting })
    expect(html).toContain(m.targetStep(m.targetSteps.waiting!))
    expect(html).toContain(m.ready)
    // No command, token or file path for the admin to copy.
    expect(html).not.toContain('move-in')
    expect(html).not.toContain('token')
    expect(html).not.toContain('<pre')
    const failed = render({ status: status({ move: move(), role: 'source', standby: 'unreachable', target_step: 'failed', target_error: 'no space left', blockers: ['x'] }) })
    expect(failed).toContain(m.targetSteps.failed)
    expect(failed).toContain('no space left')
    expect(render({ status: status({ move: move(), role: 'source' }) })).toContain(m.targetStep(m.targetSteps['']!))
  })
  it('says what does not move with the panel, before starting and before the switch', () => {
    const warnings = ['The image registry stays on this machine.']
    for (const st of [status({ warnings }), status({ move: move(), role: 'source', standby: 'standby', warnings })]) {
      const html = render({ status: st })
      expect(html).toContain(m.warnings)
      expect(html).toContain(warnings[0])
    }
    expect(render()).not.toContain('data-testid="panel-move-warnings"')
  })
  it('the switch needs the destination’s name, and the checks or an explicit override', () => {
    const ready = status({ move: move(), role: 'source', standby: 'standby', nodes: [moveNode()] })
    expect(disabled(render({ status: ready }), 'panel-move-switch')).toBe(true)
    expect(disabled(render({ status: ready, confirm: 'HK-1' }), 'panel-move-switch')).toBe(true)
    expect(disabled(render({ status: ready, confirm: 'hk-1' }), 'panel-move-switch')).toBe(false)
    expect(render({ status: ready })).not.toContain('data-testid="panel-move-force"')

    const blocked = status({
      move: move(), role: 'source', standby: 'unreachable',
      nodes: [moveNode({ knows_new_panel: false }), moveNode({ id: 'n2', name: 'old-1', epoch_supported: false }), moveNode({ id: 'n3', name: 'off-1', connected: false })],
      blockers: ['node us-1 has not saved the new panel address yet'],
    })
    const html = render({ status: blocked, confirm: 'hk-1' })
    expect(html).toContain(m.blockers)
    expect(html).toContain('node us-1 has not saved the new panel address yet')
    expect(html).toContain(m.nodeWaiting)
    expect(html).toContain(m.nodeOld)
    expect(html).toContain(m.nodeOffline)
    expect(html).toContain(m.standby(m.standbyStates.unreachable!))
    expect(disabled(html, 'panel-move-switch')).toBe(true)
    expect(disabled(render({ status: blocked, confirm: 'hk-1', force: true }), 'panel-move-switch')).toBe(false)
  })
  it('shows the image registry being copied to the destination, and on the new panel what did not arrive', () => {
    const reg = { state: 'copying' as const, stage: 'prep' as const, repositories: 2, tags: 7, blobs_copied: 12, bytes_copied: 5 * (1 << 20), tags_skipped: 0 }
    const copying = render({ status: status({ move: move(), role: 'source', standby: 'standby', registry: reg, blockers: ['the image registry is still being copied to node hk-1'] }) })
    expect(copying).toContain('data-testid="panel-move-registry" data-state="copying"')
    expect(copying).toContain(m.registry(m.registryStates.copying!, 7, '5.0'))
    expect(copying).toContain('the image registry is still being copied to node hk-1')
    expect(copying).not.toContain(m.ready)
    const done = render({ status: status({ move: move(), role: 'source', standby: 'standby', registry: { ...reg, state: 'done' } }) })
    expect(done).toContain(m.registry(m.registryStates.done!, 7, '5.0'))
    expect(done).toContain(m.ready)
    expect(done).not.toContain('panel-move-registry-left-behind')
    const broken = render({ status: status({ move: move(), role: 'source', standby: 'standby', registry: { ...reg, state: 'done', images_left_behind: ['org_a/svc_web:dep_gone: blob sha256:ab: the blob is missing'], images_left_behind_count: 1 } }) })
    expect(broken).toContain('data-testid="panel-move-registry-left-behind"')
    expect(broken).toContain(m.registryLeftBehind(1))
    expect(broken).toContain('org_a/svc_web:dep_gone')
    expect(broken).toContain(m.ready)
    // A panel without a registry shows no line for it.
    expect(render({ status: status({ move: move(), role: 'source', standby: 'standby' }) })).not.toContain('data-testid="panel-move-registry"')
    expect(m.scope).not.toContain('镜像仓库留在这里')
    const missing = 'Not every image of the old panel’s registry was copied here.'
    const after = render({ status: status({ move: move({ phase: 'promoted' }), role: 'destination', warnings: [missing] }) })
    expect(after).toContain(m.afterMove)
    expect(after).toContain(missing)
  })
  it('says before a move is started when the switch would cut the mesh’s control plane off, and that Headscale stays', () => {
    const blocker = 'The mesh’s public names are served by this machine’s ingress.'
    const html = render({ status: status({ blockers: [blocker] }), target: 'nod_hk' })
    expect(html).toContain(m.blockersBefore)
    expect(html).toContain('data-testid="panel-move-blockers-before"')
    expect(html).toContain(blocker)
    // Preparing is still allowed (it changes nothing that cannot be cancelled); the switch is what is refused.
    expect(disabled(html, 'panel-move-start')).toBe(false)
    expect(render()).not.toContain('data-testid="panel-move-blockers-before"')
    // Headscale goes with the panel; what stays the admin's to do is said up front.
    expect(m.scope).toContain('Headscale')
    expect(m.scope).toContain('一起迁到目标节点')
    expect(m.scope).toContain('DNS')
    expect(m.scope).toContain('才可以下线')
    expect(m.scope).not.toContain('留在这里')
    // With a move the same reason is among the checks, and the switch needs the override.
    const prepared = status({ move: move(), role: 'source', standby: 'standby', blockers: [blocker] })
    const sw = render({ status: prepared, confirm: 'hk-1' })
    expect(sw).toContain(blocker)
    expect(disabled(sw, 'panel-move-switch')).toBe(true)
  })
  it('a move that takes Headscale along shows how far the destination is with it, and a move without it says nothing', () => {
    const base = { role: 'source' as const, standby: 'standby', target_step: 'waiting' }
    const loading = render({ status: status({ ...base, move: move({ headscale: 'berth-headscale' }), headscale: { state: 'image' }, blockers: ['node hk-1 is still loading Headscale’s image'] }) })
    expect(loading).toContain('data-testid="panel-move-headscale"')
    expect(loading).toContain('data-state="image"')
    expect(loading).toContain(m.headscale(m.headscaleStates.image!))
    expect(disabled(render({ status: status({ ...base, move: move({ headscale: 'berth-headscale' }), headscale: { state: 'image' }, blockers: ['x'] }), confirm: 'hk-1' }), 'panel-move-switch')).toBe(true)
    const ready = render({ status: status({ ...base, move: move({ headscale: 'berth-headscale' }), headscale: { state: 'ready' } }), confirm: 'hk-1' })
    expect(ready).toContain(m.headscale(m.headscaleStates.ready!))
    expect(ready).toContain(m.ready)
    expect(disabled(ready, 'panel-move-switch')).toBe(false)
    const failed = render({ status: status({ ...base, move: move({ headscale: 'berth-headscale' }), headscale: { state: 'failed', error: 'a container named berth-headscale already exists on this node' }, blockers: ['x'] }) })
    expect(failed).toContain(m.headscaleStates.failed)
    expect(failed).toContain('a container named berth-headscale already exists on this node')
    // The destination has not said anything yet: that is shown, not hidden.
    expect(render({ status: status({ ...base, move: move({ headscale: 'berth-headscale' }) }) })).toContain(m.headscale(m.headscaleStates['']!))
    expect(render({ status: status({ ...base, move: move() }) })).not.toContain('data-testid="panel-move-headscale"')
  })
  it('a switch that left Headscale stopped is an alarm of its own, not one more reason in the list', () => {
    const down = 'Headscale (container berth-headscale) was stopped on this machine for a switch that did not happen.'
    const html = render({ status: status({ move: move({ headscale: 'berth-headscale' }), role: 'source', standby: 'standby', headscale_down: down, blockers: ['Headscale is stopped on this machine and is being started again'] }), confirm: 'hk-1' })
    expect(html).toContain(m.headscaleDown)
    expect(html).toContain('data-testid="panel-move-headscale-down"')
    expect(html).toContain(down)
    expect(disabled(html, 'panel-move-switch')).toBe(true)
    expect(render({ status: status({ move: move({ headscale: 'berth-headscale' }), role: 'source', standby: 'standby' }) })).not.toContain('data-testid="panel-move-headscale-down"')
  })
  it('on the new panel: where the mesh’s names still point is listed until the move is finished', () => {
    const still = 'DNS: mesh.example.com points at node tokyo-1 (203.0.113.10).'
    const html = render({ status: status({ move: move({ phase: 'promoted', headscale: 'berth-headscale' }), role: 'destination', warnings: [still] }) })
    expect(html).toContain(m.afterMove)
    expect(html).toContain(still)
    expect(m.promoted).toContain('mesh 域名')
    expect(m.promoted).toContain('不能下线')
  })
  it('on the new panel: nothing to switch or cancel, only the finish', () => {
    const st = status({ move: move({ phase: 'promoted' }), role: 'destination', nodes: [moveNode(), moveNode({ id: 'n2', connected: false })] })
    const html = render({ status: st })
    expect(html).toContain(m.promotedTitle)
    expect(html).toContain(m.reconnected(1, 2))
    expect(html).toContain('data-testid="panel-move-complete"')
    expect(html).not.toContain('data-testid="panel-move-switch"')
    expect(html).not.toContain('data-testid="panel-move-cancel"')
  })
})

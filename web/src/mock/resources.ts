// Resource scenarios for local UI acceptance; this module never ships in production.
import type { BerthNode, NodeResourceList, NodeResources, Org, OrgQuota, ResourceAmounts } from '@/lib/types'
import { cpuRequest } from '@/lib/resources'
import * as F from './fixtures'

export function seedCapacityScenario(scenario: string) {
  if (scenario === 'default') return
  F.orgs[0]!.max_memory_mb = 0
  F.orgs[0]!.max_cpu_milli = 0
  if (scenario === 'none') { F.nodes.splice(0); return }
  const one: BerthNode = { ...F.nodes[0]!, name: 'worker-node-1', cpu_milli: 2000, memory_mb: 3482, capacity_reported_at: new Date().toISOString() }
  const two: BerthNode = { ...one, id: 'node_two', name: 'worker-node-2', cpu_milli: 3000, memory_mb: 3379 }
  if (scenario === 'single' || scenario === 'custom') F.nodes.splice(0, F.nodes.length, one)
  if (scenario === 'mixed') F.nodes.splice(0, F.nodes.length, one, two,
    { ...one, id: 'node_offline', name: 'offline-worker', status: 'offline', memory_mb: 8192 },
    { ...one, id: 'node_pending', name: 'pending-worker', status: 'pending', cpu_milli: 0, memory_mb: 0, last_seen: '0001-01-01T00:00:00Z', capacity_reported_at: undefined },
    { ...one, id: 'node_ingress', name: 'ingress-only', worker: false },
    { ...one, id: 'node_excluded', name: 'excluded-worker' },
  )
}

const zero = (): ResourceAmounts => ({ cpu_milli: 0, memory_mb: 0 })
export function mockNodeResources(): NodeResourceList {
  const items = F.nodes.map((n): NodeResources => {
    const known = n.cpu_milli > 0 && n.memory_mb > 0
    const schedulable = n.worker && n.status === 'online' && known && n.id !== 'node_excluded'
    const hardware = { cpu_milli: n.cpu_milli || null, memory_mb: n.memory_mb || null }
    const reserved = { cpu_milli: known ? Math.ceil(n.cpu_milli / 10) : null, memory_mb: known ? Math.ceil(n.memory_mb / 10) : null }
    const allocatable = { cpu_milli: known ? n.cpu_milli - reserved.cpu_milli! : null, memory_mb: known ? n.memory_mb - reserved.memory_mb! : null }
    const allocated = F.instances.filter((i) => i.node_id === n.id && ['starting', 'healthy', 'draining'].includes(i.state)).reduce((sum, i) => {
      const svc = F.services.find((s) => s.id === i.service_id)
      if (svc) { sum.cpu_milli += cpuRequest(svc.resources); sum.memory_mb += svc.resources.memory_mb }
      return sum
    }, zero())
    const cpuLimit = F.instances.filter((i) => i.node_id === n.id && ['starting', 'healthy', 'draining'].includes(i.state)).reduce((total, i) => total + (F.services.find((s) => s.id === i.service_id)?.resources.cpu_milli || 0), 0)
    return { cpu_limit_milli: cpuLimit, id: n.id, name: n.name, status: n.status, ingress: n.ingress, worker: n.worker, schedulable,
      reason: n.status !== 'online' ? n.status : !n.worker ? 'not_worker' : !known ? 'unknown_capacity' : n.id === 'node_excluded' ? 'excluded' : '',
      hardware, reserved, allocatable, allocated,
      available: schedulable ? { cpu_milli: Math.max(0, allocatable.cpu_milli! - allocated.cpu_milli), memory_mb: Math.max(0, allocatable.memory_mb! - allocated.memory_mb) } : known ? zero() : { cpu_milli: null, memory_mb: null },
      last_seen: n.last_seen.startsWith('0001-') ? null : n.last_seen,
      capacity_reported_at: n.capacity_reported_at ?? null,
      disk_total_mb: n.usage?.disk_total_mb || null, disk_free_mb: n.usage?.disk_total_mb ? n.usage.disk_free_mb : null,
    }
  })
  const summary: NodeResourceList['summary'] = { cpu_limit_milli: 0, hardware: zero(), reserved: zero(), allocatable: zero(), allocated: zero(), available: zero(), eligible_nodes: 0, unknown_nodes: 0, planning: { cpu_milli: 0, memory_mb: 0 }, planning_nodes: 0, reserve_percent: 10 }
  for (const n of items) {
    if (n.hardware.cpu_milli == null || n.hardware.memory_mb == null) summary.unknown_nodes++
    // Planning keeps in-service workers whatever their connection state (as the panel does).
    else if (n.worker && n.status !== 'pending' && n.id !== 'node_excluded') {
      summary.planning_nodes!++
      summary.planning!.cpu_milli += n.allocatable.cpu_milli ?? 0
      summary.planning!.memory_mb += n.allocatable.memory_mb ?? 0
    }
    if (!n.schedulable) continue
    summary.eligible_nodes++
    summary.cpu_limit_milli! += n.cpu_limit_milli || 0
    for (const group of ['hardware', 'reserved', 'allocatable', 'allocated', 'available'] as const) {
      summary[group].cpu_milli! += n[group].cpu_milli ?? 0
      summary[group].memory_mb! += n[group].memory_mb ?? 0
    }
  }
  return { at: new Date().toISOString(), summary, items, next: '' }
}

export function mockOrgQuota(org: Org, scenario: string): OrgQuota {
  const snapshot = mockNodeResources()
  const { allocated: _allocated, available: _available, cpu_limit_milli: _limits, ...capacity } = snapshot.summary
  const defaults = {
    max_services: 50,
    max_static_sites: 100,
    max_previews: 10,
    max_public_ports: 5,
    max_sandboxes: 10,
    max_sandbox_cpu_milli: 8000,
    max_sandbox_memory_mb: 8192,
    max_cpu_milli: capacity.planning!.cpu_milli,
    max_memory_mb: capacity.planning!.memory_mb,
  }
  if (scenario === 'custom') { defaults.max_memory_mb = 6144; defaults.max_cpu_milli = 2750 }
  const services = F.services.filter((s) => s.org_id === org.id)
  const usage = services.reduce(
    (u, s) => s.kind === 'static' ? { ...u, static_sites: u.static_sites + 1 } : ({
      ...u,
      services: u.services + 1,
      cpu_request_milli: u.cpu_request_milli + Math.max(1, s.replicas) * cpuRequest(s.resources),
      cpu_milli: u.cpu_milli + Math.max(1, s.replicas) * s.resources.cpu_milli,
      memory_mb: u.memory_mb + Math.max(1, s.replicas) * s.resources.memory_mb,
    }),
    {
      services: 0,
      static_sites: 0,
      cpu_request_milli: 0,
      cpu_milli: 0,
      memory_mb: 0,
      previews: F.environments.filter((e) => e.org_id === org.id && e.kind === 'preview' && e.status !== 'deleted').length,
      public_ports: 0,
      sandboxes: 1,
      sandbox_cpu_milli: 1000,
      sandbox_memory_mb: 512,
    },
  )
  return {
    cpu_accounting: org.max_cpu_milli > 0 || scenario === 'custom' ? 'limits' : 'requests',
    defaults,
    usage,
    capacity: { ...capacity, at: snapshot.at },
    limits: {
      max_services: org.max_services || defaults.max_services,
      max_static_sites: org.max_static_sites || defaults.max_static_sites,
      max_previews: org.max_previews || defaults.max_previews,
      max_public_ports: org.max_public_ports || defaults.max_public_ports,
      max_sandboxes: org.max_sandboxes || defaults.max_sandboxes,
      max_sandbox_cpu_milli: org.max_sandbox_cpu_milli || defaults.max_sandbox_cpu_milli,
      max_sandbox_memory_mb: org.max_sandbox_memory_mb || defaults.max_sandbox_memory_mb,
      max_cpu_milli: org.max_cpu_milli || defaults.max_cpu_milli,
      max_memory_mb: org.max_memory_mb || defaults.max_memory_mb,
    },
  }
}

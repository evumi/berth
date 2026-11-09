// Deployment regions mock (API.md "Deployment regions"): GET /regions, placement, check, the
// PATCH guard (422 / 409 data_migration_required) and the project Valkey's region list.
import type { PlacementConflict, PlacementInstance, PlacementPlan, PlacementRegion, PlacementRequirement, PlacementWarning, RegionOption, Service } from '@/lib/types'

type Handler = (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>
interface MockNode { id: string; name: string; region?: string; status: string; worker: boolean; cordoned?: boolean }
interface MockInstance { id: string; service_id: string; environment_id: string; node_id: string; state: string }
interface MockEnv { id: string; project_id: string; name: string; kind: string }
interface MockValkey { status: string; node_id?: string; members: number; member_status?: { node_id: string; role: string; ordinal: number }[] }

export interface RegionsHooks {
  on: (method: string, pattern: string, h: Handler) => void
  json: (status: number, body: unknown) => Response
  err: (status: number, code: string, message: string, field?: string) => Response
  role: () => string
  services: () => Service[]
  nodes: () => MockNode[]
  instances: () => MockInstance[]
  environments: () => MockEnv[]
  /** Node of a service's external-access port, if it has one. */
  externalNode: (service: string) => string | undefined
  valkey: (project: string) => MockValkey | undefined
  capView: (project: string) => unknown
}

// The fixture nodes carry no region label; these stand in (a label set through PATCH /nodes wins).
// singapore-1 is offline and cordoned, so sg has no schedulable worker.
const DEFAULT_REGION: Record<string, string> = { node_tokyo1: 'hk', node_tokyo2: 'us-west', node_sg1: 'sg' }
const RE = /^[a-z][a-z0-9-]{0,31}$/
const LIVE = new Set(['starting', 'healthy', 'draining'])

export function installRegionsMock(h: RegionsHooks) {
  const { on, json, err } = h
  const valkeyRegions = new Map<string, string[]>()
  const regionOf = (nodeID: string | undefined) => {
    const n = h.nodes().find((x) => x.id === nodeID)
    return n ? (n.region ?? DEFAULT_REGION[n.id] ?? '') : ''
  }
  const nodeName = (nodeID: string | undefined) => h.nodes().find((x) => x.id === nodeID)?.name ?? nodeID ?? ''
  const options = (): RegionOption[] => {
    const m = new Map<string, number>()
    for (const n of h.nodes()) {
      const r = n.region ?? DEFAULT_REGION[n.id] ?? ''
      if (!r) continue
      const ok = n.status === 'online' && n.worker && !n.cordoned
      m.set(r, (m.get(r) ?? 0) + (ok ? 1 : 0))
    }
    return [...m.entries()].sort(([a], [b]) => a.localeCompare(b)).map(([region, workers]) => ({ region, workers, available: workers > 0 }))
  }
  const available = (r: string) => options().some((o) => o.region === r && o.available)

  /** API validation: lowercase labels, ≤ 16, duplicates dropped, new ones must be a node's label. */
  function validate(list: unknown, saved: readonly string[]): string[] | Response {
    if (!Array.isArray(list)) return err(422, 'invalid', 'deployment_regions must be an array', 'deployment_regions')
    const out: string[] = []
    const known = new Set(options().map((o) => o.region))
    for (const [i, r] of list.entries()) {
      if (typeof r !== 'string' || !RE.test(r)) return err(422, 'invalid', 'a region is lowercase letters, digits and dashes', `deployment_regions[${i}]`)
      if (!known.has(r) && !saved.includes(r)) return err(422, 'invalid', `no node has region ${r}`, `deployment_regions[${i}]`)
      if (!out.includes(r)) out.push(r)
    }
    if (out.length > 16) return err(422, 'invalid', 'at most 16 regions', 'deployment_regions')
    return out
  }

  const replicated = (s: Service) => s.source.type === 'database' && ['postgres', 'mysql', 'redis'].includes(s.source.database_kind ?? '') && s.replicas > 1
  const membersOnly = (s: Service) => s.source.type === 'database' && ['mongodb', 'libsql'].includes(s.source.database_kind ?? '') && s.replicas > 1
  const hasVolume = (s: Service) => (s.volumes?.length ?? 0) > 0 && !replicated(s) && !membersOnly(s)

  function envPlan(s: Service, list: string[], envID: string) {
    const inSel = (r: string) => !list.length || list.includes(r)
    const ins = h.instances().filter((i) => i.service_id === s.id && i.environment_id === envID && LIVE.has(i.state))
    const db = s.source.type === 'database'
    const instances: PlacementInstance[] = ins.map((i, n) => ({
      id: i.id,
      state: i.state,
      node_name: nodeName(i.node_id),
      region: regionOf(i.node_id),
      in_selection: inSel(regionOf(i.node_id)),
      ...(db ? { member: n, role: n === 0 ? 'primary' : 'replica' } : {}),
    }))
    const volNode = hasVolume(s) || (db && !replicated(s) && !membersOnly(s)) ? ins[0]?.node_id : undefined
    const volume = volNode ? { node_name: nodeName(volNode), region: regionOf(volNode), in_selection: inSel(regionOf(volNode)) } : null
    const regions: PlacementRegion[] = list.map((r) => ({ region: r, selected: true, available: available(r), instances: instances.filter((i) => i.region === r).length }))
    for (const i of instances) if (!regions.some((x) => x.region === i.region)) regions.push({ region: i.region, selected: false, available: available(i.region), instances: instances.filter((x) => x.region === i.region).length })
    return { instances, volume, regions }
  }

  function plan(s: Service, list: string[], envID: string): PlacementPlan {
    const envs = h.environments().filter((e) => e.project_id === s.project_id)
    const conflicts: PlacementConflict[] = []
    const req: { v: PlacementRequirement } = { v: 'none' }
    const bump = (r: PlacementRequirement) => {
      const rank = { none: 0, redeploy: 1, replication: 2, data_migration_required: 3 }
      if (rank[r] > rank[req.v]) req.v = r
    }
    let outsideMembers = 0
    if (list.length) {
      for (const e of envs) {
        const p = envPlan(s, list, e.id)
        const out = p.instances.filter((i) => !i.in_selection)
        const ext = h.externalNode(s.id)
        if (e.kind === 'production' && ext && !list.includes(regionOf(ext))) {
          conflicts.push({ environment_id: e.id, environment_name: e.name, kind: 'external_access', node_name: nodeName(ext), region: regionOf(ext), message: `the external access port is on node ${nodeName(ext)} (region ${regionOf(ext)})` })
        }
        if (p.volume && !p.volume.in_selection) {
          conflicts.push({ environment_id: e.id, environment_name: e.name, kind: 'volume', node_name: p.volume.node_name, region: p.volume.region, message: `volumes are on node ${p.volume.node_name} (region ${p.volume.region})` })
        } else if (out.length && membersOnly(s)) {
          const i = h.instances().find((x) => x.id === out[0]!.id)
          conflicts.push({ environment_id: e.id, environment_name: e.name, kind: 'database_members', node_name: nodeName(i?.node_id), region: out[0]!.region, message: 'members are outside the selected regions' })
        } else if (out.length && replicated(s)) {
          bump('replication')
          outsideMembers = Math.max(outsideMembers, out.length)
        } else if (out.length) bump('redeploy')
      }
    }
    if (conflicts.length) bump('data_migration_required')
    const here = envPlan(s, list, envID)
    const warnings: PlacementWarning[] = []
    if (list.length) {
      // Same codes and order as the API (placement.go): the volume note, then too few replicas.
      if (hasVolume(s) && list.length > 1) warnings.push({ code: 'volume_single_region', message: 'every copy runs on the volume node' })
      if (s.replicas < list.length) warnings.push({ code: 'replicas_below_regions', message: `${s.replicas} replicas for ${list.length} selected regions` })
      for (const r of list) if (!available(r)) warnings.push({ code: 'region_unschedulable', message: `region ${r} has no schedulable worker` })
      if (req.v === 'replication' && s.replicas + outsideMembers > 5) warnings.push({ code: 'replication_member_limit', message: 'more than five members at once' })
    }
    return { environment_id: envID, mode: list.length ? 'selected' : 'auto', deployment_regions: list, replicas: s.replicas, requirement: req.v, regions: here.regions, instances: here.instances, volume: here.volume, conflicts, warnings }
  }

  const find = (m: RegExpMatchArray) => h.services().find((x) => x.org_id === m[1] && x.id === m[2])
  const prodOf = (s: Service) => h.environments().find((e) => e.project_id === s.project_id && e.kind === 'production')?.id ?? ''
  /** An environment named in the request must be one of the service's project (else 404). */
  const envOf = (s: Service, id: string | null | undefined) => {
    if (!id) return prodOf(s)
    const e = h.environments().find((x) => x.id === id)
    return e && e.project_id === s.project_id && (e as { status?: string }).status !== 'deleted' ? id : undefined
  }
  /** As the API's JSON decoding: null is the same as [] (Auto) for a service. */
  const listOf = (v: unknown) => (v === null ? [] : v)

  on('GET', '/orgs/:org/regions', () => json(200, { items: options(), next: '' }))
  on('GET', '/orgs/:org/services/:s/placement', (m, _b, url) => {
    const s = find(m)
    if (!s) return err(404, 'not_found', 'service not found')
    const env = envOf(s, url.searchParams.get('environment'))
    if (env === undefined) return err(404, 'not_found', 'environment not found')
    return json(200, plan(s, s.deployment_regions ?? [], env))
  })
  on('POST', '/orgs/:org/services/:s/placement/check', (m, b) => {
    const s = find(m)
    if (!s) return err(404, 'not_found', 'service not found')
    if (h.role() === 'viewer') return err(403, 'forbidden', 'member role required')
    const list = validate(listOf(b?.deployment_regions), s.deployment_regions ?? [])
    if (list instanceof Response) return list
    const env = envOf(s, b?.environment_id)
    if (env === undefined) return err(404, 'not_found', 'environment not found')
    return json(200, plan(s, list, env))
  })
  on('PUT', '/orgs/:org/projects/:project/capabilities/valkey/regions', (m, b) => {
    if (h.role() !== 'owner') return err(403, 'forbidden', 'owners only')
    const v = h.valkey(m[2]!)
    if (!v) return err(404, 'not_found', 'project not found')
    const saved = valkeyRegions.get(m[2]!) ?? []
    const list = validate(b?.deployment_regions, saved)
    if (list instanceof Response) return list
    // A one-member Valkey keeps its data on its node: moving it out needs a data migration.
    if (list.length && v.members <= 1 && v.node_id && !list.includes(regionOf(v.node_id))) {
      const env = h.environments().find((e) => e.project_id === m[2] && e.kind === 'production')
      return dataMigration([{ environment_id: env?.id ?? '', environment_name: env?.name ?? 'production', kind: 'volume', node_name: nodeName(v.node_id), region: regionOf(v.node_id), message: `volumes are on node ${nodeName(v.node_id)} (region ${regionOf(v.node_id)})` }])
    }
    valkeyRegions.set(m[2]!, list)
    return json(200, h.capView(m[2]!))
  })

  const dataMigration = (conflicts: PlacementConflict[]) =>
    json(409, { error: { code: 'data_migration_required', field: 'deployment_regions', message: "the service's data is on a node outside the selected regions", conflicts } })

  return {
    /** For PATCH /services/:s: a 422 or 409 to answer instead, else the validated list to save. */
    patch(s: Service, body: any): Response | string[] | undefined {
      if (body?.deployment_regions === undefined) return undefined
      const list = validate(listOf(body.deployment_regions), s.deployment_regions ?? [])
      if (list instanceof Response) return list
      const p = plan(s, list, prodOf(s))
      if (p.requirement === 'data_migration_required') return dataMigration(p.conflicts)
      return list
    },
    valkeyRegions: (project: string) => valkeyRegions.get(project) ?? [],
    plan,
    options,
  }
}

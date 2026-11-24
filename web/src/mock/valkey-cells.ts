// Regional Valkey cells for the mock backend (docs/API.md "Project capabilities and KV").
// prj_edge is regional: hk (home, ready) and sg, which is provisioning and becomes ready after a
// few reads of the capabilities. prj_shop is a single project that can be switched.
//   ?cells=failed → sg fails to start (retry it from the console).
import * as F from './fixtures'

/** The region label of the fixture nodes (the regions mock uses the same). */
const NODE_REGION: Record<string, string> = { node_tokyo1: 'hk', node_tokyo2: 'us-west', node_sg1: 'sg', node_home: 'hk' }
export const nodeRegion = (id: string | undefined): string => (id ? (NODE_REGION[id] ?? '') : '')

/** A region can get a new cell when an online, schedulable worker carries its label. */
export function regionAvailable(region: string): boolean {
  return F.nodes.some((n) => nodeRegion(n.id) === region && n.status === 'online' && n.worker && !n.cordoned)
}

/** Reads of the capabilities before a new cell is ready. */
export const POLLS_TO_READY = 4

export const homeRegionOf = (project: string): string => nodeRegion(F.capsOf(project).valkey.node_id)
export const isRegionalProject = (project: string): boolean => F.capsOf(project).valkey.mode === 'regional'
export const otherCells = (project: string): F.MockCell[] => (F.valkeyCells[project] ??= [])

/** Every cell's region, home first, in fallback order. */
export function cellRegions(project: string): string[] {
  const home = homeRegionOf(project)
  return [home, ...(F.capsOf(project).regions ?? []).filter((r) => r !== home)]
}

/** One read of the capabilities: cells being created get closer to ready (or fail, with ?cells=failed). */
export function advance(project: string, failing: boolean) {
  for (const c of otherCells(project)) {
    if (c.status !== 'provisioning') continue
    c.polls++
    if (failing && c.polls >= 2) Object.assign(c, { status: 'failed', error: `no worker in ${c.region} has 64 MB of free memory for the Valkey container`, updated_at: new Date().toISOString() })
    else if (c.polls >= POLLS_TO_READY) Object.assign(c, { status: 'ready', used_bytes: 262_144, node_id: 'node_sg1', updated_at: new Date().toISOString() })
  }
}

const memberStatus = (members: number, region: string) =>
  members === 1 ? [] : Array.from({ length: members }, (_, ordinal) => ({ ordinal, role: ordinal ? ('replica' as const) : ('primary' as const), node_id: `node_${region}${ordinal + 1}`, running: true }))

/** The `cells` of the API: home first (one entry while single). */
export function cellViews(project: string) {
  const c = F.capsOf(project)
  const home = {
    region: homeRegionOf(project),
    home: true,
    status: c.valkey.status,
    error: c.valkey.error,
    memory_limit_mb: c.valkey.memory_limit_mb,
    used_bytes: c.valkey.used_bytes,
    node_id: c.valkey.node_id,
    node_ids: c.valkey.node_id ? [c.valkey.node_id] : [],
    members: c.valkey.members,
    member_status: c.valkey.member_status,
    updated_at: c.valkey.updated_at,
  }
  if (!isRegionalProject(project)) return [home]
  const byRegion = new Map(otherCells(project).map((x) => [x.region, x]))
  return [
    home,
    ...cellRegions(project)
      .slice(1)
      .flatMap((r) => {
        const x = byRegion.get(r)
        if (!x) return []
        return [{ region: r, home: false, status: x.status, error: x.error, memory_limit_mb: 64, used_bytes: x.used_bytes, node_id: x.node_id, node_ids: x.node_id ? [x.node_id] : [], members: x.members, member_status: memberStatus(x.members, r), updated_at: x.updated_at }]
      }),
  ]
}

/** What a `?region=` names: the home cell ('') or one of the cells, else a 404 for the caller. */
export function resolveCell(project: string, region: string | null): { region: string; status: string } | undefined {
  const home = homeRegionOf(project)
  const v = F.capsOf(project).valkey
  if (!region || region === home) return { region: '', status: v.status }
  const c = isRegionalProject(project) ? otherCells(project).find((x) => x.region === region) : undefined
  return c ? { region: c.region, status: c.status } : undefined
}

/** Drops cells and their data. */
export function dropCells(project: string, regions: string[]) {
  const drop = new Set(regions)
  F.valkeyCells[project] = otherCells(project).filter((c) => !drop.has(c.region))
  for (const e of F.environments.filter((x) => x.project_id === project)) {
    for (const r of regions) {
      delete F.kvData[`${e.id}@${r}`]
      delete F.queueCells[`${e.id}@${r}`]
    }
  }
}

export const validMembers = (n: unknown): n is 1 | 3 | 5 => n === 1 || n === 3 || n === 5

export { memberStatus }

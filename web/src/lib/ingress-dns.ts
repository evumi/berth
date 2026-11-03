type DNSCandidate = { host: string; type: string; value: string }

// Group only direct children of an explicitly suggested wildcard. Do not invent
// broader wildcards for custom domains or assume coverage across DNS delegations.
export function groupIngressDNS<T extends DNSCandidate>(records: T[]) {
  const groups = records.map((record) => ({ record, covered: [] as T[] }))
  const wildcards = new Map(
    groups
      .filter(({ record }) => record.host.startsWith('*.'))
      .map((group) => [key(group.record), group]),
  )
  return groups.filter((group) => {
    const { record } = group
    if (record.host.startsWith('*.')) return true
    const dot = record.host.indexOf('.')
    if (dot < 0) return true
    const parent = wildcards.get(
      key({ ...record, host: `*${record.host.slice(dot)}` }),
    )
    if (!parent) return true
    parent.covered.push(record)
    return false
  })
}

function key(record: DNSCandidate) {
  return `${record.host.toLowerCase().replace(/\.$/, '')}|${record.type}|${record.value}`
}

// Backend verification (GET /nodes/{node}/ingress): whether the node reached every routed
// instance behind a hostname. "Ingress ready" is the node itself; a hostname can be switched
// only when its backend state is served (or partial, with a warning).
export type BackendState = 'served' | 'partial' | 'unserved' | 'unchecked'

export type BackendReason =
  | 'loopback_on_node'
  | 'unreachable'
  | 'unhealthy'
  | 'agent_unavailable'

export type IngressInstance = {
  org_id: string
  service_id: string
  service: string
  environment_id: string
  instance_id: string
  node: string
  node_name?: string
  addr: string
  ok: boolean
  reason?: BackendReason | string
  detail?: string
  hint?: string
  /** How the migrate-backend action would recreate it: rolling (no downtime), restart (stops once), or absent. */
  migrate?: 'rolling' | 'restart' | ''
}

export type BackendRecord = {
  host: string
  backend: BackendState
  checked_at?: string
  instances: IngressInstance[]
  /** Wildcards: the covered hostnames that keep the group out of the switchable list. */
  blocking?: string[]
}

export function switchable(state: BackendState) {
  return state === 'served' || state === 'partial'
}

/** A migration the operator can start from a hostname: one entry per service. */
export type MigrationTarget = {
  org_id: string
  service_id: string
  service: string
  environment_id: string
  mode: 'rolling' | 'restart'
}

export function migrationTargets(records: BackendRecord[]): MigrationTarget[] {
  const seen = new Map<string, MigrationTarget>()
  for (const record of records) {
    for (const i of record.instances) {
      if (i.migrate !== 'rolling' && i.migrate !== 'restart') continue
      const k = `${i.org_id}|${i.service_id}|${i.environment_id}`
      if (!seen.has(k)) {
        seen.set(k, {
          org_id: i.org_id,
          service_id: i.service_id,
          service: i.service,
          environment_id: i.environment_id,
          mode: i.migrate,
        })
      }
    }
  }
  return [...seen.values()]
}

/**
 * The hostnames that block a wildcard group: what the API named plus any covered record
 * that cannot be switched (a hostname that appeared after the last check).
 */
export function blockingMembers<T extends BackendRecord>(group: {
  record: T
  covered: T[]
}): string[] {
  const out = new Set(group.record.blocking ?? [])
  for (const child of group.covered) {
    if (!switchable(child.backend)) out.add(child.host)
  }
  return [...out].sort()
}

/** The latest checked_at across records, for the "checked at" line. */
export function lastChecked(records: BackendRecord[]): string | undefined {
  let latest: string | undefined
  for (const r of records) {
    if (r.checked_at && (!latest || r.checked_at > latest)) latest = r.checked_at
  }
  return latest
}

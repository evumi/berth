import type { Service } from './types'

export function isClusteredDatabase(s: Pick<Service, 'source'>): boolean {
  return s.source.type === 'database' && ['postgres', 'mysql', 'redis', 'mongodb'].includes(s.source.database_kind ?? '')
}

/** The project's D2 database: libSQL that runs one primary plus replicas when replicas > 1. */
export function isD2Database(s: Pick<Service, 'source' | 'd2'>): boolean {
  return !!s.d2 && s.source.type === 'database' && s.source.database_kind === 'libsql'
}

/** Databases whose replica count the user sets (1–5, rolling deployments). */
export function isReplicableDatabase(s: Pick<Service, 'source' | 'd2'>): boolean {
  return isClusteredDatabase(s) || isD2Database(s)
}

/** Databases with a primary and replicas to show: a single D2 runs libSQL's standalone server. */
export function hasDatabaseMembers(s: Pick<Service, 'source' | 'd2' | 'replicas'>): boolean {
  return isClusteredDatabase(s) || (isD2Database(s) && s.replicas > 1)
}

/**
 * The first deployment region is where a replicated database's primary belongs. When the
 * placement plan shows the primary elsewhere, returns both regions so the page can say so.
 */
export function primaryOutsidePreferred(
  plan: { instances: readonly { role?: string; region: string }[] } | undefined,
  regions: readonly string[] | undefined,
): { primary: string; preferred: string } | null {
  const preferred = regions?.[0]
  const primary = plan?.instances.find((i) => i.role === 'primary')
  if (!preferred || !primary || primary.region === preferred) return null
  return { primary: primary.region, preferred }
}

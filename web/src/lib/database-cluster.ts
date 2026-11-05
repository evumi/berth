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

import type { Service } from './types'

export function isClusteredDatabase(s: Pick<Service, 'source'>): boolean {
  return s.source.type === 'database' && ['postgres', 'mysql', 'redis', 'mongodb'].includes(s.source.database_kind ?? '')
}

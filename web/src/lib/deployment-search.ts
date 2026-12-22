// The routes validate their search params with these; kept out of the deployment components so
// that validation does not put them in the first load.
import type { DeployStatus } from '@/lib/types'

/** Status filter groups of the deployments list and the API statuses each one asks for. */
export const STATUS_GROUPS = {
  all: [],
  active: ['queued', 'dispatching', 'waiting_runner', 'artifact_ready', 'building', 'staging', 'starting', 'healthy', 'switching'],
  live: ['live'],
  failed: ['failed'],
  superseded: ['superseded', 'rolled_back'],
  cancelled: ['cancelled'],
} as const satisfies Record<string, readonly DeployStatus[]>
export type StatusGroup = keyof typeof STATUS_GROUPS

export function parseStatusGroup(v: unknown): Exclude<StatusGroup, 'all'> | undefined {
  return typeof v === 'string' && v !== 'all' && Object.hasOwn(STATUS_GROUPS, v) ? (v as Exclude<StatusGroup, 'all'>) : undefined
}

/** The deployments list's own search params (?env comes from the service layout). */
export interface DeploymentsSearch {
  status?: Exclude<StatusGroup, 'all'>
}

/**
 * The detail page's: what its back link restores. `all` = the list showed every environment
 * (else it showed the deployment's), `status` = its status filter.
 */
export interface DeploymentDetailSearch extends DeploymentsSearch {
  all?: true
}

export function parseDetailSearch(s: Record<string, unknown>): DeploymentDetailSearch {
  const status = parseStatusGroup(s.status)
  return { ...(s.all === true || s.all === 'true' || s.all === '1' ? { all: true as const } : {}), ...(status ? { status } : {}) }
}

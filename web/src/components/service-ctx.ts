import { getRouteApi } from '@tanstack/react-router'
import { useSuspenseQuery } from '@tanstack/react-query'
import { q } from '@/lib/queries'
import type { Environment, Service } from '@/lib/types'
import { visibleEnvs } from './preview'

const serviceRoute = getRouteApi('/o/$org/services/$service')

export function useServiceParams() {
  return serviceRoute.useParams()
}

export function useServiceSearch() {
  return serviceRoute.useSearch()
}

/** The service and the environment the service pages look at (?env=, else production); `envs` excludes deleted previews. */
export function useServiceEnv(): { org: string; svc: Service; env: Environment; envs: Environment[] } {
  const { org, service } = serviceRoute.useParams()
  const search = serviceRoute.useSearch()
  const { data: svc } = useSuspenseQuery(q.service(org, service))
  const { data: envs } = useSuspenseQuery(q.environments(org, svc.project_id))
  // Deleted previews are gone for the UI; a stale link falls back to production.
  const shown = visibleEnvs(envs.items)
  const env = shown.find((e) => e.id === search.env) ?? shown.find((e) => e.kind === 'production') ?? envs.items[0]!
  return { org, svc, env, envs: shown }
}

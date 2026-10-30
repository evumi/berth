import * as F from './fixtures'

export function capabilityScope(project: string, id?: string | null) {
  const prod = F.environments.find(e => e.project_id === project && e.kind === 'production')
  if (!prod) return undefined
  if (!id || id === 'production' || id === prod.id) return prod
  const env = F.environments.find(e => e.project_id === project && e.id === id && e.status !== 'deleted')
  if (id !== 'preview' && !env) return undefined
  return { ...prod, id: `env_resources_${project}`, name: `env_resources_${project}`, dns_code: 'pvwabc', capability_scope: true, kind: 'preview' as const }
}

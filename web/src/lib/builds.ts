import type { Deployment, Environment, Service } from './types'

/** Redeploy always reuses the current live artifact; only rebuild may pin a historical SHA. */
export function deploymentRequest(dep: Deployment, svc: Service, env: Environment | undefined, mode: 'rebuild' | 'redeploy') {
  const ref = mode === 'rebuild' && svc.source.type === 'git' && env?.kind === 'production' && dep.commit_sha && /^[0-9a-f]{7,40}$/.test(dep.commit_sha) ? dep.commit_sha : undefined
  return { environment_id: dep.environment_id, mode, ...(ref ? { ref } : {}) }
}

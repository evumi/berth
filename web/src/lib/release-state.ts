import type { ServiceEnvStatus } from './types'

/**
 * The last deployment failed but the version before it still serves: a release problem, not an
 * outage. Static sites run no instances, so a live deployment is enough.
 */
export function servingAfterFailedDeploy(env: ServiceEnvStatus | undefined, isStatic: boolean): boolean {
  return env?.status === 'failed' && !!env.live_deployment_id && !env.runtime_status && (isStatic || env.instances > 0)
}

/** Nothing serves. A service that scaled to zero (sleeping) runs nothing on purpose. */
export function isDown(env: ServiceEnvStatus, isStatic: boolean, sleeping: boolean): boolean {
  if (env.runtime_status === 'unhealthy' || !env.live_deployment_id) return true
  return !isStatic && !sleeping && !env.runtime_status && env.instances === 0
}

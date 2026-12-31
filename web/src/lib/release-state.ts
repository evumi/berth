import type { ServiceEnvStatus } from './types'

/**
 * The last deployment failed but the version before it still serves: a release problem, not an
 * outage. Static sites run no instances, so a live deployment is enough.
 */
export function servingAfterFailedDeploy(env: ServiceEnvStatus | undefined, isStatic: boolean): boolean {
  return env?.status === 'failed' && !!env.live_deployment_id && !env.runtime_status && (isStatic || env.instances > 0)
}

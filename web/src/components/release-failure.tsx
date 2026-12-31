import { Link } from '@tanstack/react-router'
import { fmtDateTime, relTime, useLang, useT } from '@/i18n'
import { isDown } from '@/lib/release-state'
import type { ServiceEnvStatus } from '@/lib/types'
import { Button } from './ui/button'
import { Callout } from './ui/feedback'

/**
 * Why and when the last deployment failed. A warning while something still serves; danger when
 * the service is down.
 */
export function ReleaseFailureNotice({ org, service, env, envSearch, isStatic, sleeping }: {
  org: string
  service: string
  env: ServiceEnvStatus | undefined
  envSearch: { env?: string }
  isStatic: boolean
  /** Scaled to zero: it runs nothing on purpose. */
  sleeping?: boolean
}) {
  const t = useT()
  const lang = useLang()
  const failure = env?.last_failure
  if (!failure) return null
  const down = isDown(env, isStatic, !!sleeping)
  return (
    <Callout
      tone={down ? 'danger' : 'warn'}
      title={t.releaseFailure.short}
      action={
        <Button asChild size="sm" variant="ghost">
          <Link to="/o/$org/services/$service/deployments/$deployment" params={{ org, service, deployment: failure.deployment_id }} search={envSearch}>
            {t.releaseFailure.view}
          </Link>
        </Button>
      }
    >
      {failure.reason && <span className="line-clamp-3 text-title [overflow-wrap:anywhere]">{failure.reason}</span>}
      <span className="block text-description" title={fmtDateTime(lang, failure.at)}>{relTime(lang, failure.at)}</span>
    </Callout>
  )
}

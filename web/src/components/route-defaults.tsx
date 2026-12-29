import { ErrorState } from './error-state'
import { RouteSkeleton } from './page-skeleton'
import { useAssetRecovery } from './app-recovery'
import { useT } from '@/i18n'

function PageError({ error, reset }: { error: unknown; reset: () => void }) {
  const t = useT()
  const { assetError, retry } = useAssetRecovery(error, reset)
  return <ErrorState error={assetError ? new Error(t.common.assetLoadFailed) : error} onRetry={retry} />
}

/** Spread into child routes of /o/$org: skeleton while loading, friendly error otherwise. */
export const pageDefaults = {
  pendingComponent: RouteSkeleton,
  errorComponent: PageError,
}

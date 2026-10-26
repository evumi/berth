import { ErrorState } from './common'
import { PageSkeleton } from './shell'

/** Spread into child routes of /o/$org: skeleton while loading, friendly error otherwise. */
export const pageDefaults = {
  pendingComponent: PageSkeleton,
  errorComponent: ({ error, reset }: { error: unknown; reset: () => void }) => (
    <ErrorState error={error} onRetry={reset} />
  ),
}

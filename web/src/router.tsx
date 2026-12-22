import { createRouter } from '@tanstack/react-router'
import { MutationCache, QueryCache, QueryClient } from '@tanstack/react-query'
import { routeTree } from './routeTree.gen'
import { ApiError } from './lib/api'
import { applyCspNonce } from './lib/csp'
import { installAssetRecovery } from './lib/app-recovery'
import { PageSkeleton } from './components/page-skeleton'
import { toast } from './components/ui/feedback'
import { getT, loadActiveLang, onLangLoadError } from './i18n'

const langLoadFailed = () => toast(getT().common.assetLoadFailed, 'danger')

// Start awaits this before it renders or hydrates, so the catalog is there for the first frame.
export async function getRouter() {
  await loadActiveLang()
  onLangLoadError(langLoadFailed)
  applyCspNonce()
  // A 401 anywhere means the session is gone: drop every cached query and mutation (another
  // account may sign in next on this tab) and go to the login page.
  const onAuthError = (err: unknown) => {
    if (!(err instanceof ApiError) || err.status !== 401 || typeof window === 'undefined') return
    if (['/login', '/setup', '/register', '/invite', '/reset-password'].includes(location.pathname)) {
      // A query of the page we just left can still fail after the redirect; it must not leave
      // that team's data (or its error) in the cache for whoever signs in next.
      queryClient.removeQueries({ predicate: (q) => q.queryKey[0] === 'org' })
      return
    }
    // Stop requests in flight first: one that settles after the clear would put the team's data
    // (or a pending entry) back. Sweep again once the login page is shown, for anything the old
    // page started on its way out.
    void queryClient.cancelQueries()
    queryClient.clear()
    queryClient.setQueryData(['me'], null)
    const dropOrg = () => queryClient.removeQueries({ predicate: (q) => q.queryKey[0] === 'org' })
    void router.navigate({ to: '/login', search: { next: location.pathname + location.search } }).then(dropOrg, dropOrg)
  }
  const queryClient: QueryClient = new QueryClient({
    queryCache: new QueryCache({ onError: onAuthError }),
    mutationCache: new MutationCache({ onError: onAuthError }),
    defaultOptions: {
      queries: {
        staleTime: 30_000,
        refetchOnWindowFocus: false,
        retry: (count, err) => {
          if (err instanceof ApiError && err.status < 500) return false
          return count < 2
        },
      },
    },
  })
  // The mock screenshot suite inspects the caches; never exposed in a real build.
  if (import.meta.env.VITE_MOCK === '1' && typeof window !== 'undefined')
    (window as unknown as { __berthQueryClient: QueryClient }).__berthQueryClient = queryClient
  const router = createRouter({
    routeTree,
    context: { queryClient },
    scrollRestoration: true,
    defaultPreload: 'intent',
    defaultPreloadDelay: 30,
    // A page without its own pendingComponent loads inside the shell (sidebar and header stay).
    // Without a default its pending state reached the org layout's full-page skeleton, which
    // replaced the whole shell and looked like a reload when switching pages.
    defaultPendingComponent: PageSkeleton,
    // Query owns caching; loaders only warm it.
    defaultPreloadStaleTime: 0,
  })
  installAssetRecovery(() => router.state.isLoading)
  return router
}

declare module '@tanstack/react-router' {
  interface Register {
    router: Awaited<ReturnType<typeof getRouter>>
  }
}

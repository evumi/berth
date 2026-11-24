// Leaving the panel for GitHub (create the app, install it, authorize). In the mock backend
// (VITE_MOCK=1) GitHub is simulated: the mock decides where GitHub would send the browser back.
const MOCK = import.meta.env.VITE_MOCK === '1'

export async function goToGitHub(url: string) {
  if (MOCK) {
    const m = await import('../mock/server')
    const back = m.simulateGitHub(url)
    if (back) {
      window.location.assign(back)
      return
    }
  }
  window.location.assign(url)
}

/** Outcome of a GitHub round trip, as the panel's redirect puts it in the URL. */
export type GitHubReturn =
  | { github: 'connected' }
  | { github: 'updated' }
  | { github: 'requested' }
  | { github: 'error'; reason?: string }

export interface GitHubReturnSearch {
  github?: 'connected' | 'updated' | 'requested' | 'error'
  /** The GitHub App creation (manifest flow) came back here. */
  github_app?: 'created' | 'error'
  reason?: string
}

/** validateSearch helper for pages GitHub sends the browser back to. */
export function githubReturnSearch(s: Record<string, unknown>): GitHubReturnSearch {
  const g = s.github
  return {
    ...(g === 'connected' || g === 'updated' || g === 'requested' || g === 'error' ? { github: g } : {}),
    ...(s.github_app === 'created' || s.github_app === 'error' ? { github_app: s.github_app } : {}),
    ...(typeof s.reason === 'string' && s.reason ? { reason: s.reason.slice(0, 64) } : {}),
  }
}

export function toReturn(s: GitHubReturnSearch): GitHubReturn | null {
  if (!s.github) return null
  return s.github === 'error' ? { github: 'error', reason: s.reason } : { github: s.github }
}

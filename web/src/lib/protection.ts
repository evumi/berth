import type { Environment, Project, ProjectProtection, ProjectToolbar, ShareLink } from './types'

// Server defaults (docs/API.md "Projects"): previews are protected and show the toolbar,
// production is open and has no toolbar.
export const DEFAULT_PROTECTION: ProjectProtection = { previews: true, production: false, forward_user: false }
export const DEFAULT_TOOLBAR: ProjectToolbar = { previews: true, production: false }

export function protectionOf(p: Pick<Project, 'protection'>): ProjectProtection {
  return { ...DEFAULT_PROTECTION, ...p.protection }
}

export function toolbarOf(p: Pick<Project, 'toolbar'>): ProjectToolbar {
  return { ...DEFAULT_TOOLBAR, ...p.toolbar }
}

/** Whether visiting the environment needs a Berth login (or a share link). */
export function envProtected(p: Pick<Project, 'protection'>, env: Pick<Environment, 'kind'>): boolean {
  const pr = protectionOf(p)
  return env.kind === 'production' ? pr.production : pr.previews
}

export type ShareLinkState = 'active' | 'expired' | 'revoked'

export function shareLinkState(l: Pick<ShareLink, 'expires_at' | 'revoked_at'>, now = Date.now()): ShareLinkState {
  if (l.revoked_at) return 'revoked'
  const exp = Date.parse(l.expires_at)
  return Number.isNaN(exp) || exp <= now ? 'expired' : 'active'
}

/** Lifetimes offered when creating a link; the API accepts 1..168 hours. */
export const SHARE_TTLS = [1, 24, 72, 168] as const

/**
 * Where to go after signing in. Only same-origin paths ('/x', never '//host' or '/\host', which
 * browsers treat as another host). `full` means a server route (the preview gate), which the
 * SPA router cannot render, so it needs a real page load.
 */
export function loginNext(next: unknown): { href: string; full: boolean } | undefined {
  if (typeof next !== 'string' || !next.startsWith('/') || next.startsWith('//') || /[\x00-\x1f\\]/.test(next)) return undefined
  return { href: next, full: next.startsWith('/gate/') }
}

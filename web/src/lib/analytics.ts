import { readCookie } from './api'

const CSRF_COOKIE = 'berth_csrf'
const CSRF_HEADER = 'X-Berth-CSRF'

/** The SDK's transport: same-origin session cookies, plus the CSRF header on every mutating call. */
export function analyticsFetch(input: string, init?: RequestInit): Promise<Response> {
  if (input.endsWith('/connect') && typeof init?.body === 'string') init = { ...init, body: withTimezone(localReturnTo(init.body)) }
  const headers = new Headers(init?.headers)
  if ((init?.method ?? 'GET').toUpperCase() !== 'GET') {
    const csrf = readCookie(CSRF_COOKIE)
    if (csrf) headers.set(CSRF_HEADER, csrf)
  }
  if (import.meta.env.VITE_MOCK === '1') {
    return import('../mock/server').then(({ mockFetch }) => mockFetch(input, { ...init, headers }))
  }
  return fetch(input, { ...init, headers, credentials: 'same-origin' })
}

export function analyticsBase(org: string, service: string) {
  return `/api/v1/orgs/${encodeURIComponent(org)}/services/${encodeURIComponent(service)}/analytics`
}

/**
 * The SDK sends the page's absolute URL as `returnTo`; the panel accepts only a path on itself,
 * so a same-origin address becomes its path. Another origin is left for the panel to reject.
 */
export function localReturnTo(body: string, origin = window.location.origin): string {
  let parsed: { returnTo?: unknown }
  try {
    parsed = JSON.parse(body)
  } catch {
    return body
  }
  if (typeof parsed?.returnTo !== 'string' || parsed.returnTo.startsWith('/')) return body
  let url: URL
  try {
    url = new URL(parsed.returnTo)
  } catch {
    return body
  }
  if (url.origin !== origin) return body
  return JSON.stringify({ ...parsed, returnTo: url.pathname + url.search + url.hash })
}

/** The browser's IANA zone: a site Berth creates in Evumi is reported in it, not in UTC. */
export function browserTimezone(): string {
  try {
    return Intl.DateTimeFormat().resolvedOptions().timeZone ?? ''
  } catch {
    return ''
  }
}

/** Adds the browser's zone to a JSON body the SDK sends; a body that is not an object is left alone. */
export function withTimezone(body: string, timezone = browserTimezone()): string {
  if (!timezone) return body
  let parsed: unknown
  try {
    parsed = JSON.parse(body)
  } catch {
    return body
  }
  if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return body
  return JSON.stringify({ ...parsed, timezone })
}

/**
 * The page address without the outcome Evumi's consent page came back with (`evumi_connect`,
 * `evumi_error`), and that outcome. The clean address is what goes out as the next `returnTo`.
 */
export function connectOutcome(href: string): { href: string; result: string | null } {
  const url = new URL(href)
  const result = url.searchParams.get('evumi_connect')
  url.searchParams.delete('evumi_connect')
  url.searchParams.delete('evumi_error')
  return { href: url.toString(), result }
}

import type { GitConnection, GitProvider } from './types'

/** A token that expires within this many days is flagged. */
export const EXPIRY_WARN_DAYS = 14
const DAY = 86_400_000

export type TokenExpiry =
  | { state: 'none' }
  | { state: 'ok'; days: number }
  | { state: 'soon'; days: number }
  | { state: 'expired'; days: number }

/** Where a connection's token stands: never expires / unknown, fine, within 14 days, or past. */
export function tokenExpiry(expiresAt: string | undefined, now = Date.now()): TokenExpiry {
  if (!expiresAt) return { state: 'none' }
  const at = Date.parse(expiresAt)
  if (Number.isNaN(at)) return { state: 'none' }
  const ms = at - now
  if (ms <= 0) return { state: 'expired', days: Math.floor(-ms / DAY) }
  const days = Math.ceil(ms / DAY)
  return { state: days <= EXPIRY_WARN_DAYS ? 'soon' : 'ok', days }
}

/** Connections of one provider, oldest first as the API lists them. */
export const connectionsOf = (list: GitConnection[], provider: GitProvider) => list.filter((c) => c.provider === provider)

/** Host of a connection for display: "gitlab.com" from https://gitlab.com. */
export function hostOf(baseUrl: string): string {
  try {
    return new URL(baseUrl).host
  } catch {
    return baseUrl.replace(/^https?:\/\//, '').replace(/\/+$/, '')
  }
}

/** A connection that cannot list repositories right now. */
export const usable = (c: GitConnection) => c.status === 'ok'

/**
 * The source the repository picker shows: the user's choice when it still exists, else GitHub
 * (when it has an installation), else the first usable connection. '' means nothing to pick from.
 */
export function pickSource(chosen: string, hasGitHub: boolean, connections: GitConnection[]): string {
  if (chosen === 'github' && hasGitHub) return 'github'
  if (chosen && connections.some((c) => c.id === chosen)) return chosen
  if (hasGitHub) return 'github'
  return (connections.find(usable) ?? connections[0])?.id ?? ''
}

export const MAX_TRUSTED_HOSTS = 100
const HOST_RE = /^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)*(?::\d{1,5})?$/
const IPV6_RE = /^\[[0-9a-f:.]+\](?::\d{1,5})?$/

export type HostCheck = { ok: true; host: string } | { ok: false; reason: 'empty' | 'invalid' | 'duplicate' | 'limit' }

/** Normalizes one trusted-host entry (host or host:port, lowercase) and checks it against the list. */
export function checkTrustedHost(input: string, existing: string[]): HostCheck {
  const host = input.trim().toLowerCase().replace(/^https?:\/\//, '').replace(/\/+$/, '')
  if (!host) return { ok: false, reason: 'empty' }
  const port = /:(\d+)$/.exec(host)?.[1]
  if (!(HOST_RE.test(host) || IPV6_RE.test(host)) || (port !== undefined && Number(port) > 65535)) return { ok: false, reason: 'invalid' }
  if (existing.includes(host)) return { ok: false, reason: 'duplicate' }
  if (existing.length >= MAX_TRUSTED_HOSTS) return { ok: false, reason: 'limit' }
  return { ok: true, host }
}

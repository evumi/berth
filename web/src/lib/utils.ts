import { clsx, type ClassValue } from 'clsx'
import { twMerge } from 'tailwind-merge'

export function cn(...inputs: ClassValue[]) {
  return twMerge(clsx(inputs))
}

export function shortSha(sha?: string) {
  return sha ? sha.slice(0, 7) : ''
}

export function shortId(id: string) {
  const i = id.indexOf('_')
  return i >= 0 ? id.slice(i + 1, i + 9) : id.slice(0, 8)
}

export function slugify(s: string): string {
  return s
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, '-')
    .replace(/^-+|-+$/g, '')
    .slice(0, 40)
}

/** Guesses a service name from a repo URL or image reference. */
export function guessName(src: string): string {
  const s = src.trim().replace(/\.git$/, '').replace(/\/+$/, '')
  const last = s.split('/').pop() ?? ''
  return slugify(last.split(':')[0]!.split('@')[0]!)
}

export function fmtBytes(n: number): string {
  if (!Number.isFinite(n)) return '—'
  const u = ['B', 'KB', 'MB', 'GB', 'TB']
  let i = 0
  while (n >= 1024 && i < u.length - 1) {
    n /= 1024
    i++
  }
  return `${n >= 10 || i === 0 ? Math.round(n) : n.toFixed(1)} ${u[i]}`
}

export function fmtMem(mb: number): string {
  return mb >= 1024 ? `${(mb / 1024).toFixed(mb % 1024 ? 1 : 0)} GB` : `${mb} MB`
}

export function fmtCpu(milli: number): string {
  const c = milli / 1000
  return String(Number(c.toFixed(c < 1 ? 2 : 1)))
}

/** Service slug exactly as the API derives it (internal/panel/api slugify: 32 chars max). */
export function serviceSlug(name: string): string {
  return slugify(name).slice(0, 32).replace(/-+$/, '')
}

/**
 * The platform hostname a public service gets in an environment; mirrors
 * api.GeneratedHostname (ARCHITECTURE §6): `<svc>-<env>.<org>.<base>` with a base domain, else
 * `<svc>-<env>-<org>.<ip>.sslip.io`.
 */
export function generatedHostname(svcSlug: string, envName: string, orgSlug: string, baseDomain: string, publicIp: string): string {
  const label = (s: string) => s.slice(0, 63).replace(/^-+|-+$/g, '')
  if (baseDomain) return `${label(`${svcSlug}-${envName}`)}.${label(orgSlug)}.${baseDomain.toLowerCase()}`
  return `${label(`${svcSlug}-${envName}-${orgSlug}`)}.${publicIp || '127.0.0.1'}.sslip.io`
}

export function sleep(ms: number) {
  return new Promise((r) => setTimeout(r, ms))
}

/** Accepts only http(s) URLs so dynamic links/redirects cannot invoke javascript: or data: URIs. */
export function safeHttpUrl(raw: string | undefined | null): string | undefined {
  if (!raw) return undefined
  try {
    const u = new URL(raw)
    return u.protocol === 'https:' || u.protocol === 'http:' ? u.href : undefined
  } catch {
    return undefined
  }
}

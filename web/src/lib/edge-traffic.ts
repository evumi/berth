import type { Domain, EdgeTrafficRange } from '@/lib/types'

export const EDGE_TRAFFIC_RANGES: readonly EdgeTrafficRange[] = ['today', '24h', '7d', '30d', '90d', '180d', '1y', '3y']

export type EdgeDomainInput =
  | string
  | Pick<
      Domain,
      'hostname' | 'generated' | 'cert_status' | 'state' | 'dns' | 'storage_endpoint' | 'storage_bucket' | 'storage_custom'
    >

export interface EdgeDomainScope {
  primary: string
  extraCount: number
  domains: string[]
  label: string
  title: string
}

interface NormalizedDomain {
  host: string
  generated: boolean
  active: boolean
}

function normalizeDisplayHost(raw: string): string {
  let s = raw.trim().toLowerCase()
  if (!s) return ''
  // Strip optional numeric :port without disturbing IPv6 literals.
  const colon = s.lastIndexOf(':')
  if (colon > 0 && s.indexOf(':') === colon && /^\d{1,5}$/.test(s.slice(colon + 1))) {
    s = s.slice(0, colon)
  }
  s = s.replace(/\.+$/, '')
  if (!s || s.startsWith('.')) return ''
  return s
}

function isStorageDomain(d: Exclude<EdgeDomainInput, string>): boolean {
  return Boolean(d.storage_endpoint || d.storage_bucket || d.storage_custom)
}

function isDomainServing(d: Exclude<EdgeDomainInput, string>): boolean {
  // Plain fixtures or domains without cert/state metadata default to active.
  if (!d.cert_status && !d.state) return true
  if (d.cert_status === 'issued' || d.state === 'certificate_active') return true
  // --no-acme mode: custom domain stays "pending" / "issuing_certificate" with no DNS check.
  if (!d.generated && d.state === 'issuing_certificate' && (!d.cert_status || d.cert_status === 'pending') && !d.dns) {
    return true
  }
  if (d.generated) {
    return d.cert_status !== 'failed' && d.state !== 'invalid_configuration' && d.state !== 'pending_dns'
  }
  return false
}

function isWwwSubdomain(host: string): boolean {
  return host.startsWith('www.') && host.slice(4).includes('.')
}

function isPreviewHost(host: string): boolean {
  if (host.startsWith('preview.') && host.slice(8).includes('.')) return true
  if (host.startsWith('preview-') && host.slice(8).includes('.')) return true
  return host.includes('.preview.')
}

function domainLabelCount(host: string): number {
  let count = 1
  for (let i = 0; i < host.length; i++) {
    if (host.charCodeAt(i) === 46) count++
  }
  return count
}

function asciiCompare(a: string, b: string): number {
  return a < b ? -1 : a > b ? 1 : 0
}

/**
 * Formats the aggregated domain scope shown in the Edge Traffic header.
 * Excludes non-edge storage hosts, prefers active custom apex domains over www/preview and
 * generated/sslip.io hosts, and renders "<primary> +N" when multiple domains belong to the environment.
 */
export function formatEdgeDomainScope(items: readonly EdgeDomainInput[]): EdgeDomainScope | null {
  const byHost = new Map<string, NormalizedDomain>()
  for (const item of items) {
    if (typeof item !== 'string' && isStorageDomain(item)) continue
    const host = normalizeDisplayHost(typeof item === 'string' ? item : item.hostname)
    if (!host) continue
    const generated = typeof item === 'string' ? host.endsWith('.sslip.io') : Boolean(item.generated || host.endsWith('.sslip.io'))
    const active = typeof item === 'string' ? true : isDomainServing(item)
    const prev = byHost.get(host)
    if (!prev) {
      byHost.set(host, { host, generated, active })
    } else {
      prev.generated = prev.generated && generated
      prev.active = prev.active || active
    }
  }
  if (byHost.size === 0) return null

  const all = [...byHost.values()]
  const activeOnly = all.filter((d) => d.active)
  const pool = activeOnly.length > 0 ? activeOnly : all

  const rank = (d: NormalizedDomain): number => {
    if (d.generated || d.host.endsWith('.sslip.io')) return 3
    if (isPreviewHost(d.host)) return 2
    if (isWwwSubdomain(d.host)) return 1
    return 0
  }

  const ordered = [...pool]
    .sort((a, b) => {
      const ra = rank(a) - rank(b)
      if (ra !== 0) return ra
      if (rank(a) === 0) {
        const la = domainLabelCount(a.host) - domainLabelCount(b.host)
        if (la !== 0) return la
      }
      if (a.host.length !== b.host.length) return a.host.length - b.host.length
      return asciiCompare(a.host, b.host)
    })
    .map((d) => d.host)

  const primary = ordered[0]!
  const extraCount = ordered.length - 1
  return {
    primary,
    extraCount,
    domains: ordered,
    label: extraCount > 0 ? `${primary} +${extraCount}` : primary,
    title: ordered.join(', '),
  }
}

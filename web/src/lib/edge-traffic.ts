export interface EdgeDomainScope {
  primary: string
  extraCount: number
  label: string
  title: string
}

/**
 * Formats the aggregated domain scope shown in the Edge Traffic header.
 * Prefers custom non-preview apex domains over www/preview/*.sslip.io hosts and
 * renders "<primary> +N" when multiple domains belong to the environment.
 */
export function formatEdgeDomainScope(hostnames: readonly string[]): EdgeDomainScope | null {
  const seen = new Set<string>()
  const unique: string[] = []
  for (const raw of hostnames) {
    const h = raw.trim().toLowerCase().replace(/\.+$/, '')
    if (!h || seen.has(h)) continue
    seen.add(h)
    unique.push(h)
  }
  if (unique.length === 0) return null
  const rank = (h: string) => {
    if (h.endsWith('.sslip.io')) return 3
    if (h.startsWith('preview.')) return 2
    if (h.startsWith('www.')) return 1
    return 0
  }
  const ordered = [...unique].sort((a, b) => {
    const ra = rank(a) - rank(b)
    if (ra !== 0) return ra
    if (a.length !== b.length) return a.length - b.length
    return a.localeCompare(b)
  })
  const primary = ordered[0]!
  const extraCount = ordered.length - 1
  return {
    primary,
    extraCount,
    label: extraCount > 0 ? `${primary} +${extraCount}` : primary,
    title: ordered.join(', '),
  }
}

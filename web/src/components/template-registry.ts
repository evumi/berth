import type { RegistryCredential } from '@/lib/types'

const dockerHubAliases = new Set(['docker.io', 'index.docker.io', 'registry-1.docker.io', 'registry.hub.docker.com'])

/**
 * Folds the spellings of one registry together like the backend (canonicalRegistry in
 * internal/panel/templates): case-insensitive, an explicit :443 dropped, Docker Hub aliases
 * as docker.io.
 */
export function canonicalRegistry(host: string): string {
  let h = host.trim().toLowerCase()
  if (h.endsWith(':443')) h = h.slice(0, -4)
  return dockerHubAliases.has(h) ? 'docker.io' : h
}

/** Canonical registry of an image; Docker Hub short references use the same rule as the backend. */
export function templateImageRegistry(image: string): string | undefined {
  const slash = image.indexOf('/')
  if (image.includes('$')) return undefined
  if (slash < 0) return 'docker.io'
  const rawHost = image.slice(0, slash)
  const host = rawHost.toLowerCase()
  return host.includes('.') || host.includes(':') || host === 'localhost' || rawHost !== host ? canonicalRegistry(host) : 'docker.io'
}

export function templateRegistryChoices(
  images: Record<string, string>,
  credentials: RegistryCredential[],
  overrides: Record<string, string>,
) {
  return Object.entries(images).map(([service, image]) => {
    const host = templateImageRegistry(image)
    const dynamic = host === undefined
    const matching = credentials.filter((credential) => dynamic || canonicalRegistry(credential.server) === host)
    let selected = overrides[service]
    if (!Object.hasOwn(overrides, service) && !dynamic) {
      if (matching.length === 1) selected = matching[0]!.id
      else if (matching.length === 0) selected = ''
    }
    return { service, image, host, dynamic, matching, selected }
  })
}

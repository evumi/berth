import type { RegistryCredential } from '@/lib/types'

/** Docker Hub short references use the same host as the backend matcher. */
export function templateImageRegistry(image: string): string | undefined {
  const slash = image.indexOf('/')
  if (image.includes('$')) return undefined
  if (slash < 0) return 'docker.io'
  const rawHost = image.slice(0, slash)
  const host = rawHost.toLowerCase()
  return host.includes('.') || host.includes(':') || host === 'localhost' || rawHost !== host ? host : 'docker.io'
}

export function templateRegistryChoices(
  images: Record<string, string>,
  credentials: RegistryCredential[],
  overrides: Record<string, string>,
) {
  return Object.entries(images).map(([service, image]) => {
    const host = templateImageRegistry(image)
    const dynamic = host === undefined
    const matching = credentials.filter((credential) => dynamic || credential.server.toLowerCase() === host)
    let selected = overrides[service]
    if (!Object.hasOwn(overrides, service) && !dynamic) {
      if (matching.length === 1) selected = matching[0]!.id
      else if (matching.length === 0) selected = ''
    }
    return { service, image, host, dynamic, matching, selected }
  })
}

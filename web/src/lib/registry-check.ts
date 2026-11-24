import * as React from 'react'
import { keepPreviousData, useQuery } from '@tanstack/react-query'
import { api } from '@/lib/api'
import { imageRegistryHost } from '@/lib/db-options'
import type { RegistryCheck } from '@/lib/types'

/** GitHub's token page with the one scope ghcr.io needs for pulls already ticked. */
export const GHCR_TOKEN_URL = 'https://github.com/settings/tokens/new?scopes=read:packages&description=Berth'

/** The registry an image pulls from: the host it names, else Docker Hub (the panel's check says docker.io). */
export function pullHost(image: string): string {
  return (imageRegistryHost(image.trim()) ?? 'docker.io').toLowerCase()
}

export const isGhcr = (host: string) => host.trim().toLowerCase() === 'ghcr.io'

/** Whether asking the panel is worth a request: an image with a namespace or a registry host.
 * "nginx:1.27" is a Docker Hub official image and always public. */
export function worthChecking(image: string): boolean {
  const ref = image.trim()
  return /^[a-z0-9][a-z0-9._\-/:@]*$/i.test(ref) && ref.includes('/') && !ref.endsWith('/') && !ref.endsWith(':')
}

/** The answer applies to what is typed now: a stale answer for another registry is not shown. */
export function checkApplies(check: RegistryCheck | undefined, image: string): check is RegistryCheck {
  return !!check && worthChecking(image) && check.host.toLowerCase() === pullHost(image)
}

/** A private image and nothing saved for its registry: the deployment would be refused. */
export function needsCredential(check: RegistryCheck | undefined, image: string): boolean {
  return checkApplies(check, image) && check.public === false && !check.has_credential
}

/** The deployment error says which registry refused a pull ("the registry ghcr.io refused access")
 * or could not find the image; the panel's wording in internal/panel/deploy/pullerror.go. */
export function registryPullFailure(error: string | undefined): { host: string; kind: 'refused' | 'not_found' } | null {
  const m = /the registry (\S+) (refused access|did not find)/.exec(error ?? '')
  return m ? { host: m[1]!.replace(/[,.;]$/, ''), kind: m[2] === 'refused access' ? 'refused' : 'not_found' } : null
}

function useDebounced<T>(value: T, ms: number): T {
  const [v, setV] = React.useState(value)
  React.useEffect(() => {
    const id = window.setTimeout(() => setV(value), ms)
    return () => window.clearTimeout(id)
  }, [value, ms])
  return v
}

/** The wizard's early warning. Debounced, keeps the last answer while typing, never throws:
 * a failed or slow check just shows nothing. */
export function useRegistryCheck(org: string, image: string) {
  const typed = useDebounced(image.trim(), 600)
  return useQuery({
    queryKey: ['org', org, 'registry-check', typed],
    queryFn: ({ signal }) => api.checkRegistryImage(org, typed, signal),
    enabled: worthChecking(typed),
    placeholderData: keepPreviousData,
    staleTime: 60_000,
    retry: false,
  })
}

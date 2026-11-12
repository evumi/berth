import type { DatabaseCatalog, DatabaseKind, DatabaseVersion } from './types'
import { RE } from './form'

/** The kind's versions from the catalog, or only the given fallback when it has none. */
export function catalogVersions(catalog: DatabaseCatalog | undefined, kind: DatabaseKind, fallback: DatabaseVersion): DatabaseVersion[] {
  const versions = catalog?.engines.find((e) => e.kind === kind)?.versions
  return versions && versions.length > 0 ? versions : [fallback]
}

/** Versions new databases may use: neither deprecated nor past upstream end of life. Falls back
 * to the list itself so a kind is never left without a choice. */
export function creatableVersions(versions: DatabaseVersion[], now: Date): DatabaseVersion[] {
  const ok = versions.filter((v) => !v.deprecated && eolState(v.eol, now) !== 'ended')
  return ok.length > 0 ? ok : versions
}

export function defaultVersionId(versions: DatabaseVersion[]): string {
  return (versions.find((v) => v.default) ?? versions[0])?.id ?? ''
}

/** "ended" when the upstream end-of-life month (YYYY-MM) is before now's month. */
export function eolState(eol: string | undefined, now: Date): 'none' | 'supported' | 'ended' {
  if (!eol || !/^\d{4}-\d{2}$/.test(eol)) return 'none'
  const month = `${now.getUTCFullYear()}-${String(now.getUTCMonth() + 1).padStart(2, '0')}`
  return eol < month ? 'ended' : 'supported'
}

/** Parses the size threshold field: '' is none (0); null when invalid. */
export function parseVolumeSize(input: string, min: number, max: number): number | null {
  const s = input.trim()
  if (s === '') return 0
  if (!/^\d+$/.test(s)) return null
  const n = Number(s)
  return n >= min && n <= max ? n : null
}

/** A custom image reference the panel accepts (same shape check as image services). */
export function validCustomImage(ref: string): boolean {
  const s = ref.trim()
  return s.length > 0 && s.length <= 255 && RE.image.test(s) && !s.startsWith('berth/')
}

/** Whether a registry credential's server is the registry host of ref (the panel refuses others). */
export function credentialMatches(ref: string, server: string): boolean {
  const host = imageRegistryHost(ref)
  return host !== null && host.toLowerCase() === server.toLowerCase()
}

/** The registry host an image reference names explicitly, by Docker's rule (core.ImageRegistryHost):
 * the first part is a host only with '.' or ':', as "localhost", or with upper case. "acme/app" is
 * Docker Hub's acme namespace: null. */
export function imageRegistryHost(ref: string): string | null {
  const slash = ref.indexOf('/')
  if (slash <= 0) return null
  const first = ref.slice(0, slash)
  return /[.:]/.test(first) || first === 'localhost' || first !== first.toLowerCase() ? first : null
}

/** A saved server Docker never treats as a registry (one label, not localhost): such a
 * credential matches no image and the panel refuses to save it, so it must be recreated. */
export function singleLabelServer(server: string): boolean {
  return !/[.:]/.test(server) && server !== 'localhost'
}

/** Usage share of the threshold in percent (null without a threshold or a measurement). */
export function usagePercent(used: number | null, sizeGB: number): number | null {
  if (used == null || sizeGB <= 0) return null
  return Math.round((used / (sizeGB * 1024 ** 3)) * 100)
}

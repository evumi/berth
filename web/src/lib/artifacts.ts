import { validStaticPath } from './static-pack'
import type { ArtifactKind, StaticManifest, ServiceWithStatus } from './types'
import { safeHttpUrl } from './utils'

export const kinds: ArtifactKind[] = ['site', 'doc', 'slides', 'data', 'diagram', 'gallery']
export const textLimit = 4 << 20
export type Draft = ReadonlyMap<string, string | null>

export function patchFiles(draft: Draft) {
  const upsert: { path: string; content: string }[] = []
  const removed: string[] = []
  for (const [path, content] of draft) {
    if (content === null) removed.push(path)
    else upsert.push({ path, content })
  }
  return { upsert, delete: removed }
}

// The server snapshot is immutable. Deleting a new file or undoing an edit
// removes the override instead of copying the saved content into the patch.
export function changeFile(
  draft: Draft,
  path: string,
  value: string | null,
  baseline?: string,
  existing = false,
): Draft {
  const next = new Map(draft)
  if (value === baseline || (value === null && !existing)) next.delete(path)
  else next.set(path, value)
  return next
}

export function editableFile(path: string, size = 0) {
  return (
    size <= textLimit && /\.(?:html?|css|[cm]?[tj]sx?|jsonc?|md|markdown|svg|[ct]sv|txt|xml|ya?ml)$/i.test(path)
  )
}

export function validNewFile(path: string, existing: string[]) {
  if (!editableFile(path) || !validStaticPath(path) || path.split('/').some((p) => p === '.git' || p === '.berth'))
    return false
  return !existing.some((p) => p === path || p.startsWith(path + '/') || path.startsWith(p + '/'))
}

export function decodeStaticText(buffer: ArrayBuffer) {
  const value = new TextDecoder('utf-8', { fatal: true, ignoreBOM: true }).decode(buffer)
  if (value.includes('\0')) throw new TypeError('binary file')
  return value
}

export function embedCode(raw: string | undefined) {
  const url = safeHttpUrl(raw)
  return url
    ? `<iframe src="${url.replaceAll('&', '&amp;').replaceAll('"', '&quot;')}" title="Berth" width="100%" height="600" sandbox="allow-scripts" loading="lazy" referrerpolicy="no-referrer"></iframe>`
    : ''
}

export function localAssetPath(page: string, ref: string) {
  // Absolute hosts, protocol-relative URLs and backslashes can never map
  // to snapshot files, even if a host resembles the placeholder origin.
  if (!ref || /^[a-z][\w+.-]*:|^\/\/|\\|^#/i.test(ref.trim())) return
  try {
    const root = new URL('https://preview.invalid')
    root.pathname = page
    const url = new URL(ref, root)
    if (url.origin === root.origin) return decodeURIComponent(url.pathname.slice(1))
  } catch {
    /* malformed URL */
  }
}

export function previewEntry(selected: string, paths: string[], draft: Draft) {
  const exists = (path: string) => draft.get(path) !== null
  if (exists(selected) && /\.(html?|svg|md|markdown|json|csv|tsv|txt)$/i.test(selected)) return selected
  const available = paths.filter(exists)
  return (
    available.find((p) => p === 'index.html') ??
    available.find((p) => /\.html?$/i.test(p)) ??
    (exists(selected) ? selected : undefined)
  )
}

export function initialFile(files: StaticManifest['files']) {
  return (
    (files.find((f) => f.path === 'index.html') ?? files.find((f) => editableFile(f.path, f.size)) ?? files[0])
      ?.path ?? ''
  )
}

export function production(s: ServiceWithStatus) {
  return s.environments?.find((env) => env.kind === 'production')
}
export function artifactMatches(
  s: ServiceWithStatus,
  filters: { kind: string; tag: string; query: string; expiry: string },
  now: number,
) {
  const cfg = s.static
  const deadline = cfg?.expires_at ? Date.parse(cfg.expires_at) : Infinity
  const terms = [s.name, cfg?.title, cfg?.description, ...(cfg?.tags ?? [])].join(' ').toLowerCase()
  return (
    s.kind === 'static' &&
    (!filters.kind || (cfg?.artifact_kind || 'site') === filters.kind) &&
    (!filters.tag || cfg?.tags?.includes(filters.tag)) &&
    terms.includes(filters.query.toLowerCase().trim()) &&
    (!filters.expiry ||
      (
        {
          expired: deadline <= now,
          active: deadline > now,
          scheduled: deadline !== Infinity,
          permanent: deadline === Infinity,
        } as Record<string, boolean>
      )[filters.expiry])
  )
}

// Exactly seven UTC buckets, oldest first. Missing data must never turn into
// an invented line. A flat zero week sits on the baseline.
export function sparklinePath(values: number[]) {
  if (values.length !== 7 || !values.every((n) => Number.isFinite(n) && n >= 0)) return
  const peak = Math.max(1, ...values)
  return values.map((n, i) => `${i * 20},${(26 - (n / peak) * 24).toFixed(2)}`)
}

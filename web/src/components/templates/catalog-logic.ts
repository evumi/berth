import type { DatabaseKind, Template, TemplateDatabase } from '@/lib/types'
import { resolveCategory, type TemplateCategory } from '@/lib/template-categories'

export type DbFilterValue = 'all' | 'none' | DatabaseKind
export type TemplateSort = 'featured' | 'az' | 'services'

/** Curated featured ranking: Berth's flagship built-in stacks and popular self-hosted apps surface first. */
const FEATURED_ORDER = [
  'evumi',
  'n8n',
  'open-webui',
  'vaultwarden',
  'uptime-kuma',
  'vaults3',
  'otel-lgtm',
  'sluice',
  'immich',
  'metabase',
  'umami',
  'gitea',
  'ghost',
  'memos',
  'blog',
  'imagegen',
  'sub2api',
  'magpie',
  'jaeger',
  'victoriatraces',
  'litellm',
  'authentik',
  'affine',
  'docmost',
  'pocketbase',
  'paperless-ngx',
  'flowise',
  'chatwoot',
  'grafana',
  'twenty',
  'librechat',
  'wordpress',
  'meilisearch',
  'qdrant',
  'jellyfin',
  'actual-budget',
  'listmonk',
  'glitchtip',
  'pocket-id',
  'directus',
  'miniflux',
  'nocodb',
  'outline',
  'plausible',
  'calcom',
  'excalidraw',
  'stirling-pdf',
  'vikunja',
]

const FEATURED_RANK = new Map(FEATURED_ORDER.map((id, index) => [id, index]))

export const DB_DISPLAY_NAME: Record<DatabaseKind, string> = {
  postgres: 'PostgreSQL',
  mysql: 'MySQL',
  redis: 'Redis',
  mongodb: 'MongoDB',
  libsql: 'LibSQL',
}

export const DB_SHORT_NAME: Record<DatabaseKind, string> = {
  postgres: 'PG',
  mysql: 'MySQL',
  redis: 'Redis',
  mongodb: 'Mongo',
  libsql: 'LibSQL',
}

/** Normalized managed databases declared by a template (handles both `databases` and legacy `database`). */
export function templateDatabases(tpl: Pick<Template, 'kind' | 'database' | 'databases'>): TemplateDatabase[] {
  if (tpl.databases && tpl.databases.length > 0) return tpl.databases
  if (tpl.database) {
    return [{ ...tpl.database, env_prefix: tpl.kind === 'git' ? '' : 'DB', bind: 'new' }]
  }
  return []
}

/** Distinct database kinds present in a template, preserving declaration order. */
export function templateDbKinds(tpl: Pick<Template, 'database' | 'databases'>): DatabaseKind[] {
  const seen = new Set<DatabaseKind>()
  const kinds: DatabaseKind[] = []
  for (const db of templateDatabases(tpl)) {
    if (!seen.has(db.kind)) {
      seen.add(db.kind)
      kinds.push(db.kind)
    }
  }
  return kinds
}

/** Total container/worker + managed database count displayed on catalog cards. */
export function templateServiceCount(tpl: Pick<Template, 'kind' | 'services' | 'database' | 'databases'>): number {
  const apps = tpl.services.length > 0 ? tpl.services.length : tpl.kind === 'git' ? 1 : 0
  return apps + templateDatabases(tpl).length
}

/** Count templates per known category for pill badges. */
export function countByCategory(items: (Pick<Template, 'category'> & { id?: string })[]): Partial<Record<TemplateCategory, number>> {
  const counts: Partial<Record<TemplateCategory, number>> = {}
  for (const item of items) {
    const c = resolveCategory(item)
    if (c) counts[c] = (counts[c] ?? 0) + 1
  }
  return counts
}

/** Database kinds actually used by at least one template in the catalog, in display order. */
export function usedDatabaseKinds(items: Pick<Template, 'database' | 'databases'>[]): DatabaseKind[] {
  const order: DatabaseKind[] = ['postgres', 'mysql', 'redis', 'mongodb', 'libsql']
  const present = new Set<DatabaseKind>()
  for (const item of items) {
    for (const kind of templateDbKinds(item)) present.add(kind)
  }
  return order.filter((k) => present.has(k))
}

export function cliInstallCommand(id: string): string {
  return `berth project install-template --project <project> --template ${id}`
}

export function mcpInstallCommand(id: string): string {
  return `berth_write({ command: "project install-template", args: { project: "<project>", template: "${id}" } })`
}

/** Filter and sort public templates by search query, category, database dependency, and sort mode. */
export function filterAndSortTemplates(
  items: Template[],
  opts: {
    query: string
    category: TemplateCategory | null
    db: DbFilterValue
    sort: TemplateSort
    categoryName: (c: TemplateCategory) => string
  },
): Template[] {
  const needle = opts.query.trim().toLowerCase()
  const filtered = items.filter((tpl) => {
    const cat = resolveCategory(tpl)
    if (opts.category && cat !== opts.category) return false
    const dbKinds = templateDbKinds(tpl)
    if (opts.db === 'none' && dbKinds.length > 0) return false
    if (opts.db !== 'all' && opts.db !== 'none' && !dbKinds.includes(opts.db)) return false
    if (!needle) return true
    const hay = [
      tpl.id,
      tpl.name,
      tpl.kind ?? '',
      tpl.duckdb ? 'duckdb' : '',
      tpl.description.zh ?? '',
      tpl.description.en ?? '',
      cat ? `${cat} ${opts.categoryName(cat)}` : '',
      ...dbKinds.map((k) => `${k} ${DB_DISPLAY_NAME[k]}`),
      ...tpl.services,
    ]
      .join(' ')
      .toLowerCase()
    return hay.includes(needle)
  })

  if (opts.sort === 'az') {
    return [...filtered].sort((a, b) => a.name.localeCompare(b.name))
  }
  if (opts.sort === 'services') {
    return [...filtered].sort(
      (a, b) => templateServiceCount(a) - templateServiceCount(b) || a.name.localeCompare(b.name),
    )
  }
  return [...filtered].sort((a, b) => {
    const ra = FEATURED_RANK.get(a.id) ?? Number.MAX_SAFE_INTEGER
    const rb = FEATURED_RANK.get(b.id) ?? Number.MAX_SAFE_INTEGER
    if (ra !== rb) return ra - rb
    return a.name.localeCompare(b.name)
  })
}

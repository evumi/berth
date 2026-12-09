import {
  Activity, Bird, ChartColumn, ChartLine, ChartPie, Clapperboard, Code, Database, Files,
  Fingerprint, Ghost, GitBranch, HardDrive, Image as ImageIcon, KeyRound, ListChecks,
  MessagesSquare, NotebookPen, Package, PanelsTopLeft, Search, ShieldCheck, Sparkles,
  Wallet, Waypoints, Workflow, type LucideIcon,
} from 'lucide-react'
import type { Template } from '@/lib/types'

/** Mirrors `templates.Categories` in internal/panel/templates (the loader's closed list). */
export const TEMPLATE_CATEGORIES = [
  'ai',
  'analytics',
  'automation',
  'cms',
  'communication',
  'database',
  'development',
  'files',
  'finance',
  'identity',
  'media',
  'monitoring',
  'productivity',
  'search',
  'security',
  'other',
] as const

export type TemplateCategory = (typeof TEMPLATE_CATEGORIES)[number]

/** Icon used for a template this build has no specific icon for. */
export const CATEGORY_ICONS: Record<TemplateCategory, LucideIcon> = {
  ai: Sparkles,
  analytics: ChartLine,
  automation: Workflow,
  cms: PanelsTopLeft,
  communication: MessagesSquare,
  database: Database,
  development: Code,
  files: Files,
  finance: Wallet,
  identity: Fingerprint,
  media: Clapperboard,
  monitoring: Activity,
  productivity: ListChecks,
  search: Search,
  security: ShieldCheck,
  other: Package,
}

const TEMPLATE_ICONS: Record<string, LucideIcon> = {
  ghost: Ghost,
  gitea: GitBranch,
  vaultwarden: KeyRound,
  metabase: ChartPie,
  n8n: Workflow,
  'uptime-kuma': Activity,
  umami: ChartLine,
  memos: NotebookPen,
  vaults3: HardDrive,
  blog: NotebookPen,
  imagegen: ImageIcon,
  evumi: ChartColumn,
  magpie: Bird,
  sub2api: Waypoints,
  grafana: Activity,
  'otel-lgtm': Activity,
  victoriatraces: ChartLine,
  jaeger: Waypoints,
}

/**
 * Fallback categories by template id for catalogs that predate the `category` field
 * (e.g. while the remote catalog maintains compatibility with v0.4.1 panels).
 * Explicit `tpl.category` always takes precedence when present.
 */
const FALLBACK_CATEGORIES: Record<string, TemplateCategory> = {
  // Built-in templates
  evumi: 'analytics',
  vaultwarden: 'security',
  vaults3: 'files',
  'uptime-kuma': 'monitoring',
  memos: 'productivity',
  jaeger: 'monitoring',
  'otel-lgtm': 'monitoring',
  victoriatraces: 'monitoring',
  blog: 'cms',
  imagegen: 'ai',
  // Remote catalog (evumi/berth-templates)
  anythingllm: 'ai',
  flowise: 'ai',
  librechat: 'ai',
  litellm: 'ai',
  magpie: 'ai',
  'new-api': 'ai',
  'open-webui': 'ai',
  sluice: 'ai',
  sub2api: 'ai',
  matomo: 'analytics',
  metabase: 'analytics',
  plausible: 'analytics',
  umami: 'analytics',
  activepieces: 'automation',
  n8n: 'automation',
  'node-red': 'automation',
  windmill: 'automation',
  bookstack: 'cms',
  ghost: 'cms',
  mediawiki: 'cms',
  wikijs: 'cms',
  wordpress: 'cms',
  chatwoot: 'communication',
  gotify: 'communication',
  listmonk: 'communication',
  mailpit: 'communication',
  mattermost: 'communication',
  ntfy: 'communication',
  rocketchat: 'communication',
  nocodb: 'database',
  pocketbase: 'database',
  qdrant: 'database',
  appsmith: 'development',
  'code-server': 'development',
  directus: 'development',
  'docker-registry': 'development',
  forgejo: 'development',
  gitea: 'development',
  hoppscotch: 'development',
  'it-tools': 'development',
  jupyterlab: 'development',
  verdaccio: 'development',
  cloudreve: 'files',
  nextcloud: 'files',
  'paperless-ngx': 'files',
  privatebin: 'files',
  'actual-budget': 'finance',
  'firefly-iii': 'finance',
  authentik: 'identity',
  casdoor: 'identity',
  keycloak: 'identity',
  'pocket-id': 'identity',
  zitadel: 'identity',
  audiobookshelf: 'media',
  immich: 'media',
  jellyfin: 'media',
  navidrome: 'media',
  photoprism: 'media',
  changedetection: 'monitoring',
  glitchtip: 'monitoring',
  grafana: 'monitoring',
  healthchecks: 'monitoring',
  openobserve: 'monitoring',
  affine: 'productivity',
  calcom: 'productivity',
  docmost: 'productivity',
  docuseal: 'productivity',
  drawio: 'productivity',
  etherpad: 'productivity',
  excalidraw: 'productivity',
  hedgedoc: 'productivity',
  kanboard: 'productivity',
  mealie: 'productivity',
  odoo: 'productivity',
  outline: 'productivity',
  planka: 'productivity',
  redmine: 'productivity',
  siyuan: 'productivity',
  'stirling-pdf': 'productivity',
  triliumnext: 'productivity',
  twenty: 'productivity',
  vikunja: 'productivity',
  meilisearch: 'search',
  searxng: 'search',
  typesense: 'search',
  infisical: 'security',
  freshrss: 'other',
  homarr: 'other',
  homepage: 'other',
  linkding: 'other',
  linkwarden: 'other',
  miniflux: 'other',
  rsshub: 'other',
  shlink: 'other',
  wallabag: 'other',
}

/** Remote catalogs can name icons this build does not know; those get their category's icon, else a generic one. */
export function templateIcon(tpl: Pick<Template, 'id' | 'icon' | 'category'>): LucideIcon {
  const category = resolveCategory(tpl)
  return (
    (Object.hasOwn(TEMPLATE_ICONS, tpl.icon) && TEMPLATE_ICONS[tpl.icon]) ||
    (Object.hasOwn(TEMPLATE_ICONS, tpl.id) && TEMPLATE_ICONS[tpl.id]) ||
    (category ? CATEGORY_ICONS[category] : Package)
  )
}

/** A catalog may carry a category this build does not know yet: treat it as absent. */
export function knownCategory(category: string | undefined): TemplateCategory | undefined {
  return TEMPLATE_CATEGORIES.find((c) => c === category)
}

/** Resolves a template's category: explicit catalog value first, else known id fallback when absent. */
export function resolveCategory(tpl: Pick<Template, 'category'> & { id?: string }): TemplateCategory | undefined {
  if (tpl.category) return knownCategory(tpl.category)
  if (tpl.id && Object.hasOwn(FALLBACK_CATEGORIES, tpl.id)) return FALLBACK_CATEGORIES[tpl.id]
  return undefined
}

/** Known categories that at least one template has, in the fixed order. */
export function usedCategories(items: (Pick<Template, 'category'> & { id?: string })[]): TemplateCategory[] {
  const used = new Set(items.map((x) => resolveCategory(x)))
  return TEMPLATE_CATEGORIES.filter((c) => used.has(c))
}

/** Search and category combine; `category` null is "All". `text` is the template's searchable text. */
export function matchesTemplate(tpl: Pick<Template, 'name' | 'category'> & { id?: string }, text: string, needle: string, category: TemplateCategory | null): boolean {
  if (category && resolveCategory(tpl) !== category) return false
  return !needle || tpl.name.toLowerCase().includes(needle) || text.toLowerCase().includes(needle)
}

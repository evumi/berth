import { Activity, ChartLine, Clapperboard, Code, Database, Files, Fingerprint, ListChecks, MessagesSquare, Package, PanelsTopLeft, Search, ShieldCheck, Sparkles, Wallet, Workflow, type LucideIcon } from 'lucide-react'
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

/** A catalog may carry a category this build does not know yet: treat it as absent. */
export function knownCategory(category: string | undefined): TemplateCategory | undefined {
  return TEMPLATE_CATEGORIES.find((c) => c === category)
}

/** Known categories that at least one template has, in the fixed order. */
export function usedCategories(items: Pick<Template, 'category'>[]): TemplateCategory[] {
  const used = new Set(items.map((x) => knownCategory(x.category)))
  return TEMPLATE_CATEGORIES.filter((c) => used.has(c))
}

/** Search and category combine; `category` null is "All". `text` is the template's searchable text. */
export function matchesTemplate(tpl: Pick<Template, 'name' | 'category'>, text: string, needle: string, category: TemplateCategory | null): boolean {
  if (category && knownCategory(tpl.category) !== category) return false
  return !needle || tpl.name.toLowerCase().includes(needle) || text.toLowerCase().includes(needle)
}

import { Link } from '@tanstack/react-router'
import { useT } from '@/i18n'
import { cn } from '@/lib/utils'
import { tabCls, tabListCls, useActiveTabScroll } from './ui/tabs'

export const PLATFORM_SECTIONS = ['domain', 'preview', 'providers', 'certificates', 'github'] as const
export type PlatformSection = (typeof PLATFORM_SECTIONS)[number]

export function isPlatformSection(value: unknown): value is PlatformSection {
  return typeof value === 'string' && PLATFORM_SECTIONS.some((section) => section === value)
}

export function currentPlatformSection(search: { section?: unknown; github_app?: unknown }): PlatformSection {
  if (search.github_app === 'created' || search.github_app === 'error') return 'github'
  return isPlatformSection(search.section) ? search.section : 'domain'
}

export function PlatformSectionNav({ org, current, className }: { org: string; current: PlatformSection; className?: string }) {
  const t = useT()
  const ref = useActiveTabScroll(current)
  return (
    <nav ref={ref} aria-label={t.platformSections.title} className={cn(tabListCls, className)}>
      {PLATFORM_SECTIONS.map((section) => (
        <Link
          key={section}
          to="/o/$org/settings/platform"
          params={{ org }}
          search={{ section }}
          aria-current={current === section ? 'page' : undefined}
          className={tabCls(current === section)}
        >
          {t.platformSections[section]}
        </Link>
      ))}
    </nav>
  )
}

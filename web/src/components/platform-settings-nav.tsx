import { Link } from '@tanstack/react-router'
import { useT } from '@/i18n'
import { PLATFORM_SECTIONS, type PlatformSection } from '@/lib/route-sections'
import { cn } from '@/lib/utils'
import { tabCls, tabListCls, useActiveTabScroll } from './ui/tabs'

export { PLATFORM_SECTIONS, currentPlatformSection, isPlatformSection, type PlatformSection } from '@/lib/route-sections'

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

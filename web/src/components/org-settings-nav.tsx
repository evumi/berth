import { Link } from '@tanstack/react-router'
import { useT } from '@/i18n'
import { ORG_GENERAL_SECTIONS, type OrgGeneralSection } from '@/lib/route-sections'
import { cn } from '@/lib/utils'
import { tabCls, tabListCls, useActiveTabScroll } from './ui/tabs'

export { ORG_GENERAL_SECTIONS, currentOrgGeneralSection, isOrgGeneralSection, type OrgGeneralSection } from '@/lib/route-sections'

export function OrgGeneralSectionNav({
  org,
  current,
  className,
}: {
  org: string
  current: OrgGeneralSection
  className?: string
}) {
  const t = useT()
  const ref = useActiveTabScroll(current)
  const labels: Record<OrgGeneralSection, string> = {
    general: t.orgSettings.generalQuotas,
    terminal: t.orgSettings.terminal,
    staticStorage: t.platformSections.staticStorage,
  }
  return (
    <nav ref={ref} aria-label={t.orgSettings.title} className={cn(tabListCls, className)}>
      {ORG_GENERAL_SECTIONS.map((section) => (
        <Link
          key={section}
          to="/o/$org/settings"
          params={{ org }}
          search={section === 'general' ? {} : { section }}
          aria-current={current === section ? 'page' : undefined}
          className={tabCls(current === section)}
        >
          {labels[section]}
        </Link>
      ))}
    </nav>
  )
}

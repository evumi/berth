import { Link } from '@tanstack/react-router'
import { useT } from '@/i18n'
import { cn } from '@/lib/utils'
import { tabCls, tabListCls, useActiveTabScroll } from './ui/tabs'

export const ORG_GENERAL_SECTIONS = ['general', 'terminal', 'staticStorage'] as const
export type OrgGeneralSection = (typeof ORG_GENERAL_SECTIONS)[number]

export function isOrgGeneralSection(value: unknown): value is OrgGeneralSection {
  return typeof value === 'string' && ORG_GENERAL_SECTIONS.some((section) => section === value)
}

export function currentOrgGeneralSection(search: { section?: unknown }): OrgGeneralSection {
  return isOrgGeneralSection(search.section) ? search.section : 'general'
}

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

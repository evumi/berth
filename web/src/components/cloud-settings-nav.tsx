import { Link } from '@tanstack/react-router'
import { useCloudComputeText } from '@/i18n/cloud-compute'
import { CLOUD_SECTIONS, type CloudSection } from '@/lib/cloud-sections'
import { cn } from '@/lib/utils'
import { tabCls, tabListCls, useActiveTabScroll } from './ui/tabs'

export function CloudSectionNav({ org, current, className }: { org: string; current: CloudSection; className?: string }) {
  const ct = useCloudComputeText()
  const ref = useActiveTabScroll(current)
  return (
    <nav ref={ref} aria-label={ct.tabs.title} className={cn(tabListCls, className)}>
      {CLOUD_SECTIONS.map((section) => (
        <Link
          key={section}
          to="/o/$org/settings/cloud"
          params={{ org }}
          search={{ section }}
          aria-current={current === section ? 'page' : undefined}
          className={tabCls(current === section)}
        >
          {ct.tabs[section]}
        </Link>
      ))}
    </nav>
  )
}

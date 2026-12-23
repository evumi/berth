import { Link } from '@tanstack/react-router'
import { useCloudComputeText } from '@/i18n/cloud-compute'
import { GIT_SECTIONS, type GitSection } from '@/lib/git-sections'
import { cn } from '@/lib/utils'
import { tabCls, tabListCls, useActiveTabScroll } from './ui/tabs'

export { GIT_SECTIONS, currentGitSection, isGitSection, type GitSection } from '@/lib/git-sections'

export function GitSectionNav({
  org,
  current,
  showApp,
  className,
}: {
  org: string
  current: GitSection
  showApp: boolean
  className?: string
}) {
  const ct = useCloudComputeText()
  const ref = useActiveTabScroll(current)
  const visible = showApp ? GIT_SECTIONS : GIT_SECTIONS.filter((s) => s !== 'app')
  return (
    <nav ref={ref} aria-label={ct.gitTabs.title} className={cn(tabListCls, className)}>
      {visible.map((section) => (
        <Link
          key={section}
          to="/o/$org/settings/git"
          params={{ org }}
          search={section === 'github' ? {} : { section }}
          aria-current={current === section ? 'page' : undefined}
          className={tabCls(current === section)}
        >
          {ct.gitTabs[section]}
        </Link>
      ))}
    </nav>
  )
}

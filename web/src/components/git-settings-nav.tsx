import { Link } from '@tanstack/react-router'
import { useCloudComputeText } from '@/i18n/cloud-compute'
import { cn } from '@/lib/utils'
import { tabCls, tabListCls, useActiveTabScroll } from './ui/tabs'

export const GIT_SECTIONS = ['github', 'app', 'runners', 'gitlab', 'gitea'] as const
export type GitSection = (typeof GIT_SECTIONS)[number]

export function isGitSection(value: unknown): value is GitSection {
  return typeof value === 'string' && GIT_SECTIONS.some((section) => section === value)
}

export function currentGitSection(search: { section?: unknown }, allowApp: boolean): GitSection {
  if (!isGitSection(search.section)) return 'github'
  if (search.section === 'app' && !allowApp) return 'github'
  return search.section
}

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

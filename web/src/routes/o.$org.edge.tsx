import { createFileRoute, Link } from '@tanstack/react-router'
import { EdgeOverviewPanel } from '@/components/edge-overview'
import { PlatformEdgeCacheSettings } from '@/components/edge-cache-settings'
import { PageHeader } from '@/components/common'
import { SettingsSkeleton } from '@/components/settings-skeleton'
import { useMe } from '@/components/shell'
import { Callout } from '@/components/ui/feedback'
import { tabCls, tabListCls, useActiveTabScroll } from '@/components/ui/tabs'
import { useAccountText } from '@/i18n/accounts'
import { useEdgeOverviewText } from '@/i18n/edge-overview'

const TABS = ['overview', 'cache'] as const
type Tab = (typeof TABS)[number]
export const Route = createFileRoute('/o/$org/edge')({
  validateSearch: (s: Record<string, unknown>): { tab: Tab } => ({
    tab: TABS.includes(s.tab as Tab) ? (s.tab as Tab) : 'overview',
  }),
  pendingComponent: SettingsSkeleton,
  component: EdgePage,
})

// The Edge page (docs/EDGE-OVERVIEW.md): the overview and the HTTP cache settings. WAF and
// geo routing are plugins and stay on the plugins page.
function EdgePage() {
  const t = useEdgeOverviewText(), a = useAccountText()
  const { org } = Route.useParams()
  const { tab } = Route.useSearch()
  const navRef = useActiveTabScroll(tab)
  if (!useMe().platform_admin) return <Callout>{a.adminOnly}</Callout>
  return (
    <>
      <PageHeader title={t.title} description={t.description} />
      <div className="flex min-w-0 max-w-full flex-col gap-5">
        <nav ref={navRef} aria-label={t.title} className={tabListCls} data-testid="edge-tabs">
          {TABS.map((value) => (
            <Link
              key={value}
              to="/o/$org/edge"
              params={{ org }}
              search={{ tab: value }}
              activeOptions={{ includeSearch: true }}
              aria-current={tab === value ? 'page' : undefined}
              className={tabCls(tab === value)}
              data-testid={`edge-tab-${value}`}
            >
              {t.tabs[value]}
            </Link>
          ))}
        </nav>
        {tab === 'cache' ? <PlatformEdgeCacheSettings /> : <EdgeOverviewPanel org={org} />}
      </div>
    </>
  )
}

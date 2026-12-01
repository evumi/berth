import * as React from 'react'
import { Link, createFileRoute } from '@tanstack/react-router'
import { Plus } from 'lucide-react'
import { UptimeMonitorsPanel } from '@/components/uptime'
import { StatusPagesPanel } from '@/components/status-pages'
import { PageHeader } from '@/components/common'
import { can, useOrgRole } from '@/components/shell'
import { Button } from '@/components/ui/button'
import { tabCls, tabListCls, useActiveTabScroll } from '@/components/ui/tabs'
import { useT } from '@/i18n'
import { useStatusPageText } from '@/i18n/status-pages'

type UptimeTab = 'monitors' | 'status-pages'

export const Route = createFileRoute('/o/$org/uptime')({
  validateSearch: (s: Record<string, unknown>): { tab?: UptimeTab } => ({
    tab: s.tab === 'status-pages' ? 'status-pages' : undefined,
  }),
  component: UptimePage,
})

function UptimePage() {
  const t = useT()
  const sp = useStatusPageText()
  const { org } = Route.useParams()
  const { tab } = Route.useSearch()
  const active: UptimeTab = tab === 'status-pages' ? 'status-pages' : 'monitors'
  const navRef = useActiveTabScroll(active)
  const canWrite = can(useOrgRole(org), 'member')
  const [addingMonitor, setAddingMonitor] = React.useState(false)
  const [creatingPage, setCreatingPage] = React.useState(false)

  return (
    <>
      <PageHeader
        title={t.uptime.title}
        description={t.uptime.description}
        actions={
          canWrite && (
            <Button
              variant="primary"
              onClick={() => (active === 'monitors' ? setAddingMonitor(true) : setCreatingPage(true))}
            >
              <Plus />
              {active === 'monitors' ? t.uptime.add : sp.createPage}
            </Button>
          )
        }
      />
      <nav ref={navRef} aria-label={t.uptime.title} className={tabListCls}>
        <Link
          to="/o/$org/uptime"
          params={{ org }}
          search={{}}
          activeOptions={{ includeSearch: true }}
          aria-current={active === 'monitors' ? 'page' : undefined}
          className={tabCls(active === 'monitors')}
        >
          {sp.tabMonitors}
        </Link>
        <Link
          to="/o/$org/uptime"
          params={{ org }}
          search={{ tab: 'status-pages' }}
          activeOptions={{ includeSearch: true }}
          aria-current={active === 'status-pages' ? 'page' : undefined}
          className={tabCls(active === 'status-pages')}
        >
          {sp.tabStatusPages}
        </Link>
      </nav>
      {active === 'monitors' ? (
        <UptimeMonitorsPanel org={org} adding={addingMonitor} onAddingChange={setAddingMonitor} />
      ) : (
        <StatusPagesPanel org={org} creating={creatingPage} onCreatingChange={setCreatingPage} />
      )}
    </>
  )
}

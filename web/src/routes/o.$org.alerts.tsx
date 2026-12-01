import { createFileRoute, Link } from '@tanstack/react-router'
import { AlertIncidentsPanel, AlertRulesPanel, AlertSilencesPanel, useFiringCount } from '@/components/alerts'
import { PageHeader } from '@/components/common'
import { TabCount, tabCls, tabListCls, useActiveTabScroll } from '@/components/ui/tabs'
import { useT } from '@/i18n'

const TABS = ['rules', 'incidents', 'silences'] as const
type Tab = (typeof TABS)[number]

export const Route = createFileRoute('/o/$org/alerts')({
  validateSearch: (s: Record<string, unknown>): { tab?: Tab } => (s.tab === 'incidents' || s.tab === 'silences' ? { tab: s.tab } : {}),
  component: AlertsPage,
})

// Org alert rules (team defaults + scoped overrides) and the incident history.
function AlertsPage() {
  const t = useT()
  const { org } = Route.useParams()
  const tab = Route.useSearch().tab ?? 'rules'
  const navRef = useActiveTabScroll(tab)
  const firing = useFiringCount(org)
  return (
    <>
      <PageHeader title={t.alerts.title} description={t.alerts.description} />
      <div className="flex min-w-0 max-w-full flex-col gap-5">
        <nav ref={navRef} aria-label={t.alerts.tabs.label} className={tabListCls} data-testid="alerts-tabs">
          {TABS.map((value) => (
            <Link
              key={value}
              to="/o/$org/alerts"
              params={{ org }}
              search={value === 'rules' ? {} : { tab: value }}
              activeOptions={{ includeSearch: true }}
              aria-current={tab === value ? 'page' : undefined}
              className={tabCls(tab === value)}
            >
              {t.alerts.tabs[value]}
              {value === 'incidents' && firing > 0 && (
                <TabCount>
                  <span aria-hidden className="text-danger-fg">
                    {firing}
                  </span>
                  <span className="sr-only">{t.alerts.incidents.firingCount(firing)}</span>
                </TabCount>
              )}
            </Link>
          ))}
        </nav>
        {tab === 'incidents' ? <AlertIncidentsPanel org={org} /> : tab === 'silences' ? <AlertSilencesPanel org={org} /> : <AlertRulesPanel org={org} />}
      </div>
    </>
  )
}

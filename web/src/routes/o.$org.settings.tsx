import { Outlet, createFileRoute, useLocation } from '@tanstack/react-router'
import { useT } from '@/i18n'
import { useOrgVariablesText } from '@/i18n/org-variables'
import { useReleaseText } from '@/i18n/release'
import { useCIText } from '@/i18n/ci'
import { useCloudComputeText } from '@/i18n/cloud-compute'
import { PageHeader } from '@/components/common'

export const Route = createFileRoute('/o/$org/settings')({
  component: SettingsLayout,
})

function SettingsLayout() {
  const t = useT()
  const rel = useReleaseText()
  const vars = useOrgVariablesText()
  const ci = useCIText()
  const cloud = useCloudComputeText()
  // Each page is titled after its own subject (the word its nav item uses), with what it is
  // for underneath. Pages whose first heading used to repeat that no longer carry it.
  const path = useLocation({ select: (location) => location.pathname })
  const tabs = t.orgSettings.tabs
  const pages: Record<string, { title: string; description?: string }> = {
    system: { title: tabs.system },
    git: { title: t.github.settingsTitle, description: t.github.settingsHint },
    https: { title: tabs.https, description: t.projectHTTPS.orgDescription },
    analytics: { title: tabs.analytics, description: t.analyticsSettings.subtitle },
    notifications: { title: tabs.notifications },
    backups: { title: tabs.backups, description: t.backupTarget.subtitle },
    platform: { title: tabs.platform },
    cloud: { title: cloud.platform.title, description: cloud.platform.description },
    variables: { title: vars.title, description: vars.subtitle },
    'log-drains': { title: t.logDrains.title, description: t.logDrains.subtitle },
    'registry-credentials': { title: t.remoteBuild.registries, description: t.remoteBuild.registriesHint },
    'machine-tokens': { title: ci.tokens.title, description: ci.tokens.description },
    release: { title: rel.nav, description: rel.policy.orgDescription },
  }
  const page = pages[path.replace(/\/$/, '').split('/settings/')[1] ?? ''] ?? { title: t.orgSettings.title }
  return <>
    <PageHeader title={page.title} description={page.description} />
    <div className="flex min-w-0 flex-col gap-8"><Outlet /></div>
  </>
}

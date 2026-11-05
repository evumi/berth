import { Outlet, createFileRoute, useLocation } from '@tanstack/react-router'
import { useT } from '@/i18n'
import { PageHeader } from '@/components/common'

export const Route = createFileRoute('/o/$org/settings')({
  component: SettingsLayout,
})

function SettingsLayout() {
  const t = useT()
  const path = useLocation({select: (location) => location.pathname})
  return <>
    <PageHeader title={path.endsWith('/settings/system') ? t.orgSettings.tabs.system : path.endsWith('/settings/git') ? t.github.settingsTitle : path.endsWith('/settings/https') ? t.orgSettings.tabs.https : path.endsWith('/settings/analytics') ? t.orgSettings.tabs.analytics : t.orgSettings.title} />
    <div className="flex min-w-0 flex-col gap-6"><Outlet /></div>
  </>
}

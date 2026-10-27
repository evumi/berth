import { Outlet, createFileRoute } from '@tanstack/react-router'
import { useT } from '@/i18n'
import { PageHeader } from '@/components/common'

export const Route = createFileRoute('/o/$org/settings')({
  component: SettingsLayout,
})

function SettingsLayout() {
  const t = useT()
  return <>
    <PageHeader title={t.orgSettings.title} />
    <div className="flex min-w-0 flex-col gap-6"><Outlet /></div>
  </>
}

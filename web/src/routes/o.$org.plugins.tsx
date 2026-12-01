import { createFileRoute } from '@tanstack/react-router'
import { PluginSettings } from '@/components/plugin-settings'
import { PageHeader } from '@/components/common'
import { SettingsSkeleton } from '@/components/settings-skeleton'
import { useMe } from '@/components/shell'
import { Callout } from '@/components/ui/feedback'
import { useGeoText } from '@/i18n/geo'
import { useAccountText } from '@/i18n/accounts'

const PLUGINS = ['waf', 'scripts', 'geo', 'otel'] as const
type Plugin = (typeof PLUGINS)[number]
export const Route = createFileRoute('/o/$org/plugins')({
  validateSearch: (s: Record<string, unknown>): { plugin: Plugin } => ({
    plugin: PLUGINS.includes(s.plugin as Plugin) ? (s.plugin as Plugin) : 'geo',
  }),
  pendingComponent: SettingsSkeleton,
  component: PluginsPage,
})
function PluginsPage() {
  const t = useGeoText(),
    a = useAccountText()
  const { org } = Route.useParams()
  const { plugin } = Route.useSearch()
  if (!useMe().platform_admin) return <Callout>{a.adminOnly}</Callout>
  return (
    <>
      <PageHeader title={t.plugins} />
      <PluginSettings plugin={plugin} org={org} />
    </>
  )
}

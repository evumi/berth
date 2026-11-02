import { Link, createFileRoute } from '@tanstack/react-router'
import { AccountSettingsSection, MailSettingsSection, PlatformUsersSection } from '@/components/account-settings'
import { PlatformMoeSettings } from '@/components/moe-settings'
import { PlatformWAFSettings } from '@/components/waf-settings'
import { NodeCleanupSettings } from '@/components/node-cleanup-settings'
import { SettingsSkeleton } from '@/components/settings-skeleton'
import { useMe } from '@/components/shell'
import { Callout } from '@/components/ui/feedback'
import { tabCls, tabListCls, useActiveTabScroll } from '@/components/ui/tabs'
import { useAccountText } from '@/i18n/accounts'

const SECTIONS = ['access', 'users', 'mail', 'maintenance', 'waf', 'scripts'] as const
type Section = typeof SECTIONS[number]
export const Route = createFileRoute('/o/$org/settings/system')({
  validateSearch: (s: Record<string, unknown>): {section: Section} => ({
    section: SECTIONS.includes(s.section as Section) ? s.section as Section : 'access',
  }),
  pendingComponent: SettingsSkeleton,
  component: SystemSettingsPage,
})

function SystemSettingsPage() {
  const a = useAccountText()
  const { org } = Route.useParams()
  const { section } = Route.useSearch()
  const navRef = useActiveTabScroll(section)
  if (!useMe().platform_admin) return <Callout>{a.adminOnly}</Callout>
  return <>
    <nav ref={navRef} aria-label={a.system} className={tabListCls}>
      {SECTIONS.map((item) => <Link key={item} to="/o/$org/settings/system" params={{org}} search={{section:item}} activeOptions={{includeSearch:true}} aria-current={section === item ? 'page' : undefined} className={tabCls(section === item)}>{item === 'scripts' ? 'JavaScript' : a[item]}</Link>)}
    </nav>
    {section === 'access' && <AccountSettingsSection />}
    {section === 'users' && <PlatformUsersSection />}
    {section === 'mail' && <MailSettingsSection />}
    {section === 'maintenance' && <NodeCleanupSettings />}
    {section === 'waf' && <PlatformWAFSettings />}
    {section === 'scripts' && <PlatformMoeSettings />}
  </>
}

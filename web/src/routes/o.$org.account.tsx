import * as React from 'react'
import { createFileRoute, Link, useNavigate } from '@tanstack/react-router'
import { PageHeader } from '@/components/common'
import { pageDefaults } from '@/components/route-defaults'
import { CliGrantsSection } from '@/components/cli-grants'
import { AgentConnectSection } from '@/components/agent-connect'
import { ChatIdentitiesSection } from '@/components/chat-identities'
import { AccountProfileSection, AccountSecuritySection } from '@/components/account-security'
import { useMe } from '@/components/shell'
import { Callout, toast } from '@/components/ui/feedback'
import { tabCls, tabListCls, useActiveTabScroll } from '@/components/ui/tabs'
import { useCliAuthText } from '@/i18n/cli-auth'
import { useDemoText } from '@/i18n/demo'
import { useSecurityText } from '@/i18n/security'

const TABS = ['profile', 'security', 'access'] as const
type Tab = (typeof TABS)[number]
// The SSO link callback comes back here with ?sso=linked or ?sso_error=<code>.
type Search = { tab?: Exclude<Tab, 'profile'>; sso?: string; sso_error?: string }

// Personal settings: they belong to the user, not the org in the URL.
export const Route = createFileRoute('/o/$org/account')({
  ...pageDefaults,
  validateSearch: (s: Record<string, unknown>): Search => ({
    ...(s.tab === 'security' || s.tab === 'access' ? { tab: s.tab } : {}),
    ...(typeof s.sso === 'string' ? { sso: s.sso } : {}),
    ...(typeof s.sso_error === 'string' ? { sso_error: s.sso_error } : {}),
  }),
  component: AccountPage,
})

function AccountPage() {
  const c = useCliAuthText(), s = useSecurityText(), d = useDemoText()
  const me = useMe()
  const { org } = Route.useParams()
  const search = Route.useSearch()
  const navigate = useNavigate()
  const [linkError, setLinkError] = React.useState<string>()
  const handled = React.useRef('')
  // An SSO link result belongs to the security tab, whichever tab the URL names.
  const tab: Tab = search.sso || search.sso_error ? 'security' : search.tab ?? 'profile'
  const navRef = useActiveTabScroll(tab)
  React.useEffect(() => {
    if (!search.sso && !search.sso_error) return
    // Effects may run twice before the URL is cleaned; report the outcome once.
    const key = `${search.sso ?? ''}|${search.sso_error ?? ''}`
    if (handled.current === key) return
    handled.current = key
    if (search.sso === 'linked') toast(s.linked)
    if (search.sso_error) setLinkError(search.sso_error)
    void navigate({ to: '/o/$org/account', params: { org }, search: { tab: 'security' }, replace: true })
  }, [search.sso, search.sso_error, org, navigate, s.linked])
  if (me.demo_user) {
    return <>
      <PageHeader title={c.account} description={c.accountSub} />
      <Callout title={d.accountDisabledTitle}>{d.accountDisabledBody}</Callout>
    </>
  }
  return <>
    <PageHeader title={c.account} description={c.accountSub} />
    <div className="flex min-w-0 max-w-full flex-col gap-5">
      <nav ref={navRef} aria-label={c.account} className={tabListCls} data-testid="account-tabs">
        {TABS.map((value) => (
          <Link
            key={value}
            to="/o/$org/account"
            params={{ org }}
            search={value === 'profile' ? {} : { tab: value }}
            // Exact, or the bare profile link also counts as current on the other tabs.
            activeOptions={{ exact: true, includeSearch: true }}
            aria-current={tab === value ? 'page' : undefined}
            className={tabCls(tab === value)}
            data-testid={`account-tab-${value}`}
          >
            {c.accountTabs[value]}
          </Link>
        ))}
      </nav>
      {tab === 'profile' && <div className="flex min-w-0 flex-col gap-8"><AccountProfileSection /><ChatIdentitiesSection /></div>}
      {tab === 'security' && <AccountSecuritySection org={org} linkError={linkError} onDismissLinkError={() => setLinkError(undefined)} />}
      {tab === 'access' && <div className="flex min-w-0 flex-col gap-8"><CliGrantsSection /><AgentConnectSection /></div>}
    </div>
  </>
}

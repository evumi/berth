import * as React from 'react'
import { createFileRoute, useNavigate } from '@tanstack/react-router'
import { PageHeader } from '@/components/common'
import { pageDefaults } from '@/components/route-defaults'
import { CliGrantsSection } from '@/components/cli-grants'
import { AgentConnectSection } from '@/components/agent-connect'
import { AccountSecuritySection } from '@/components/account-security'
import { toast } from '@/components/ui/feedback'
import { useCliAuthText } from '@/i18n/cli-auth'
import { useSecurityText } from '@/i18n/security'

// The SSO link callback comes back here with ?sso=linked or ?sso_error=<code>.
type Search = { sso?: string; sso_error?: string }

// Personal settings: they belong to the user, not the org in the URL.
export const Route = createFileRoute('/o/$org/account')({
  ...pageDefaults,
  validateSearch: (s: Record<string, unknown>): Search => ({
    ...(typeof s.sso === 'string' ? { sso: s.sso } : {}),
    ...(typeof s.sso_error === 'string' ? { sso_error: s.sso_error } : {}),
  }),
  component: AccountPage,
})

function AccountPage() {
  const c = useCliAuthText(), s = useSecurityText()
  const { org } = Route.useParams()
  const search = Route.useSearch()
  const navigate = useNavigate()
  const [linkError, setLinkError] = React.useState<string>()
  const handled = React.useRef('')
  React.useEffect(() => {
    if (!search.sso && !search.sso_error) return
    // Effects may run twice before the URL is cleaned; report the outcome once.
    const key = `${search.sso ?? ''}|${search.sso_error ?? ''}`
    if (handled.current === key) return
    handled.current = key
    if (search.sso === 'linked') toast(s.linked)
    if (search.sso_error) setLinkError(search.sso_error)
    void navigate({ to: '/o/$org/account', params: { org }, search: {}, replace: true })
  }, [search.sso, search.sso_error, org, navigate, s.linked])
  return <>
    <PageHeader title={c.account} description={c.accountSub} />
    <div className="flex min-w-0 flex-col gap-6">
      <h2 className="sr-only">{s.title}</h2>
      <AccountSecuritySection org={org} linkError={linkError} onDismissLinkError={() => setLinkError(undefined)} />
      <CliGrantsSection />
      <AgentConnectSection />
    </div>
  </>
}

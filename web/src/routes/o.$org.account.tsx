import { createFileRoute } from '@tanstack/react-router'
import { PageHeader } from '@/components/common'
import { pageDefaults } from '@/components/route-defaults'
import { CliGrantsSection } from '@/components/cli-grants'
import { useCliAuthText } from '@/i18n/cli-auth'

// Personal settings: they belong to the user, not the org in the URL.
export const Route = createFileRoute('/o/$org/account')({
  ...pageDefaults,
  component: AccountPage,
})

function AccountPage() {
  const c = useCliAuthText()
  return <>
    <PageHeader title={c.account} description={c.accountSub} />
    <div className="flex min-w-0 flex-col gap-6"><CliGrantsSection /></div>
  </>
}

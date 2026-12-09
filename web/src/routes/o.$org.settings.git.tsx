import * as React from 'react'
import { createFileRoute, useNavigate } from '@tanstack/react-router'
import { useQueryClient } from '@tanstack/react-query'
import { GitConnectionsSection } from '@/components/git-connections'
import { GitHubCard, PlatformGitHubSection, useAnnounceGitHubReturn, useGitHub, type GitHubAppReturn } from '@/components/github'
import { GitHubRunnersSection } from '@/components/github-runners'
import { can, useMe, useOrgRole } from '@/components/shell'
import { Callout } from '@/components/ui/feedback'
import { ErrorState } from '@/components/common'
import { SettingsSkeleton } from '@/components/settings-skeleton'
import { githubReturnSearch, toReturn, type GitHubReturnSearch } from '@/lib/github-nav'
import { qk } from '@/lib/queries'
import { useT } from '@/i18n'

type GitSearch = GitHubReturnSearch & { section?: 'app'; github_app?: 'created' | 'error' }

export const Route = createFileRoute('/o/$org/settings/git')({
  validateSearch: (s: Record<string, unknown>): GitSearch => ({
    ...githubReturnSearch(s),
    ...(s.section === 'app' ? { section: 'app' } : {}),
    ...(s.github_app === 'created' || s.github_app === 'error' ? { github_app: s.github_app } : {}),
  }),
  pendingComponent: SettingsSkeleton,
  component: GitSettingsPage,
})

function GitSettingsPage() {
  const t = useT()
  const { org } = Route.useParams()
  const search = Route.useSearch()
  const navigate = useNavigate({ from: Route.fullPath })
  const qc = useQueryClient()
  const role = useOrgRole(org)
  const me = useMe()
  const { app, configured, installs } = useGitHub(org)
  const [returned] = React.useState(() => toReturn(search))
  const [appReturn] = React.useState<GitHubAppReturn | null>(() => search.github_app === 'created'
    ? { github_app: 'created' } : search.github_app === 'error' ? { github_app: 'error', reason: search.reason } : null)
  useAnnounceGitHubReturn(org, returned)
  React.useEffect(() => {
    if (!search.github && !search.github_app) return
    if (search.github_app === 'created') {
      void qc.invalidateQueries({ queryKey: qk.githubApp })
      void qc.invalidateQueries({ queryKey: qk.githubAppSettings })
    }
    void navigate({ search: search.github_app === 'error' || search.section === 'app' ? { section: 'app' } : {}, replace: true })
  }, [search.github, search.github_app, search.section, navigate, qc])
  if (app.isPending) return <SettingsSkeleton />
  if (app.isError) return <ErrorState error={app.error} onRetry={() => void app.refetch()} />
  const connected = installs.data?.items.some((i) => i.status === 'active') ?? false
  return <>
    <ol className="grid gap-4 border-b border-border-light pb-5 sm:grid-cols-3" data-testid="git-setup-steps">
      {t.github.setupSteps.map((step, i) => <li key={step.title} className="min-w-0 space-y-1">
        <p className="text-sm font-medium text-title">{i + 1}. {step.title}{(i === 0 ? configured : connected) && <span className="ml-2 font-normal text-description">{t.github.setupDone}</span>}</p>
        <p className="font-desc text-sm text-description">{step.body}</p>
      </li>)}
    </ol>
    {appReturn?.github_app === 'created' && <Callout tone="ok" title={t.githubApp.createdTitle}>{t.githubApp.createdBody}</Callout>}
    {me.platform_admin && !configured ? <PlatformGitHubSection org={org} returned={appReturn} /> : <GitHubCard org={org} canConnect={can(role, 'member')} canUnlink={can(role, 'owner')} returned={returned} returnTo={`/o/${org}/settings/git`} />}
    {me.platform_admin && configured && <details key={search.section ?? 'connections'} open={search.section === 'app'} className="group border-t border-border-light pt-5">
      <summary className="cursor-pointer rounded-md text-base font-medium text-title focus-visible:outline-2 focus-visible:outline-focus">{t.github.appConfiguration}</summary>
      <p className="mt-2 font-desc text-sm text-description">{t.github.appConfigurationHint}</p>
      <div className="mt-4"><PlatformGitHubSection org={org} returned={appReturn?.github_app === 'error' ? appReturn : undefined} /></div>
    </details>}
    <GitHubRunnersSection org={org} canWrite={can(role, 'member')} isOwner={can(role, 'owner')} />
    <GitConnectionsSection org={org} provider="gitlab" owner={can(role, 'owner')} />
    <GitConnectionsSection org={org} provider="gitea" owner={can(role, 'owner')} />
  </>
}

import * as React from 'react'
import { createFileRoute, useNavigate } from '@tanstack/react-router'
import { useQueryClient } from '@tanstack/react-query'
import { GitConnectionsSection } from '@/components/git-connections'
import { GitSectionNav } from '@/components/git-settings-nav'
import { currentGitSection, isGitSection, type GitSection } from '@/lib/git-sections'
import { GitHubCard, PlatformGitHubSection, useAnnounceGitHubReturn, useGitHub, type GitHubAppReturn } from '@/components/github'
import { GitHubRunnersSection } from '@/components/github-runners'
import { can, useMe, useOrgRole } from '@/components/shell'
import { Callout } from '@/components/ui/feedback'
import { ErrorState } from '@/components/common'
import { SettingsSkeleton } from '@/components/settings-skeleton'
import { githubReturnSearch, toReturn, type GitHubReturnSearch } from '@/lib/github-nav'
import { qk } from '@/lib/queries'
import { useT } from '@/i18n'

type GitSearch = GitHubReturnSearch & { section?: GitSection; github_app?: 'created' | 'error' }

export const Route = createFileRoute('/o/$org/settings/git')({
  validateSearch: (s: Record<string, unknown>): GitSearch => ({
    ...githubReturnSearch(s),
    ...(isGitSection(s.section) ? { section: s.section } : {}),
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
  const section = currentGitSection(search, me.platform_admin)
  return <>
    <GitSectionNav org={org} current={section} showApp={me.platform_admin} />
    {section === 'github' && (
      <>
        <ol className="grid gap-4 border-b border-border-light pb-5 sm:grid-cols-3" data-testid="git-setup-steps">
          {t.github.setupSteps.map((step, i) => <li key={step.title} className="min-w-0 space-y-1">
            <p className="text-sm font-medium text-title">{i + 1}. {step.title}{(i === 0 ? configured : connected) && <span className="ml-2 font-normal text-description">{t.github.setupDone}</span>}</p>
            <p className="font-desc text-sm text-description">{step.body}</p>
          </li>)}
        </ol>
        {appReturn?.github_app === 'created' && <Callout tone="ok" title={t.githubApp.createdTitle}>{t.githubApp.createdBody}</Callout>}
        {me.platform_admin && !configured
          ? <PlatformGitHubSection org={org} returned={appReturn} />
          : <GitHubCard org={org} canConnect={can(role, 'member')} canUnlink={can(role, 'owner')} returned={returned} returnTo={`/o/${org}/settings/git`} />}
      </>
    )}
    {section === 'app' && me.platform_admin && (
      <div className="flex flex-col gap-4">
        <p className="font-desc text-sm text-description">{t.github.appConfigurationHint}</p>
        <PlatformGitHubSection org={org} returned={appReturn} />
      </div>
    )}
    {section === 'runners' && <GitHubRunnersSection org={org} canWrite={can(role, 'member')} isOwner={can(role, 'owner')} />}
    {section === 'gitlab' && <GitConnectionsSection org={org} provider="gitlab" owner={can(role, 'owner')} />}
    {section === 'gitea' && <GitConnectionsSection org={org} provider="gitea" owner={can(role, 'owner')} />}
  </>
}

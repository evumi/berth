import * as React from 'react'
import { useQuery } from '@tanstack/react-query'
import { ChevronDown, ExternalLink, GitBranch, Lock, Plus, PlugZap, Search } from 'lucide-react'
import { ApiError } from '@/lib/api'
import { q } from '@/lib/queries'
import type { GitHubRepo } from '@/lib/types'
import { cn } from '@/lib/utils'
import { useT } from '@/i18n'
import { GitHubMark } from './source'
import { ErrorState } from './common'
import { Badge } from './ui/badge'
import { Button } from './ui/button'
import { Card, CardHeader } from './ui/card'
import { Callout, Skeleton } from './ui/feedback'

export type GitHubReturn = { github: 'connected' } | { github: 'error'; reason?: string }

/** Repositories of the org's installations grouped per installation (account). */
export function groupByInstallation(repos: GitHubRepo[]) {
  const m = new Map<number, { installationId: number; account: string; repos: GitHubRepo[] }>()
  for (const r of repos) {
    const g = m.get(r.installation_id) ?? { installationId: r.installation_id, account: r.full_name.split('/')[0] ?? '', repos: [] }
    g.repos.push(r)
    m.set(r.installation_id, g)
  }
  return [...m.values()].sort((a, b) => a.account.localeCompare(b.account))
}

/** GitHub App state for an org; `repos` is only fetched when the app is configured. */
export function useGitHub(org: string, canConnect: boolean) {
  // The install URL carries a state bound to the org and the caller, which needs the member
  // role; viewers only ask whether the app is configured.
  const app = useQuery(q.githubApp(canConnect ? org : undefined))
  const configured = !!app.data?.configured
  const repos = useQuery({ ...q.githubRepos(org), enabled: configured })
  return { app, configured, repos }
}

function AccountAvatar({ login }: { login: string }) {
  return (
    <span className="grid size-9 shrink-0 place-items-center rounded-full bg-surface text-sm font-medium text-title shadow-[var(--shadow-default),0_0_0_1px_var(--border-light)]">
      {login.slice(0, 1).toUpperCase()}
    </span>
  )
}

const REPOS_FOLDED = 4

function InstallationRow({ account, repos }: { account: string; repos: GitHubRepo[] }) {
  const t = useT()
  const [open, setOpen] = React.useState(false)
  const shown = open ? repos : repos.slice(0, REPOS_FOLDED)
  return (
    <li className="px-5 py-4">
      <div className="flex items-center gap-3">
        <AccountAvatar login={account} />
        <div className="min-w-0 flex-1">
          <a
            href={`https://github.com/${account}`}
            target="_blank"
            rel="noreferrer"
            className="inline-flex items-center gap-1.5 truncate rounded-xs font-mono text-sm font-medium text-title hover:underline hover:underline-offset-4"
          >
            {account}
          </a>
          <div className="font-desc text-xs text-description">{t.github.repoCount(repos.length)}</div>
        </div>
      </div>
      <ul className="mt-3 grid gap-1.5 sm:ml-12 sm:grid-cols-2">
        {shown.map((r) => (
          <li key={r.id} className="flex h-9 min-w-0 items-center gap-2 rounded-full border border-border-light bg-fill-weak px-3">
            {r.private ? <Lock className="size-3.5 shrink-0 text-description" aria-label={t.github.private} /> : <GitHubMark className="size-3.5 shrink-0 text-description" />}
            <a href={r.html_url} target="_blank" rel="noreferrer" className="min-w-0 flex-1 truncate rounded-xs font-mono text-xs font-medium text-title hover:underline hover:underline-offset-4">
              {r.full_name.split('/')[1]}
            </a>
            <span className="inline-flex shrink-0 items-center gap-1 font-mono text-[11px] text-description">
              <GitBranch className="size-3" />
              {r.default_branch}
            </span>
          </li>
        ))}
      </ul>
      {repos.length > REPOS_FOLDED && (
        <Button variant="ghost" size="sm" className="mt-1.5 sm:ml-11" onClick={() => setOpen((v) => !v)}>
          <ChevronDown className={cn('transition-transform', open && 'rotate-180')} />
          {open ? t.github.showLess : t.github.showAll(repos.length)}
        </Button>
      )}
    </li>
  )
}

export function returnText(t: ReturnType<typeof useT>, reason?: string): string {
  const r = t.github.errorReasons as Record<string, string>
  // The reason comes from the URL: only the table's own keys count (not `__proto__` & co.).
  const v = reason && Object.hasOwn(r, reason) ? r[reason] : undefined
  return typeof v === 'string' && v ? v : r.default!
}

/** Team settings → "Connect GitHub". */
export function GitHubCard({ org, canConnect, returned }: { org: string; canConnect: boolean; returned?: GitHubReturn | null }) {
  const t = useT()
  const { app, configured, repos } = useGitHub(org, canConnect)
  const groups = groupByInstallation(repos.data?.items ?? [])
  const connected = groups.length > 0
  const reposUnavailable = repos.error instanceof ApiError && repos.error.code === 'unavailable'

  const action =
    configured && app.data?.install_url ? (
      canConnect ? (
        <Button variant={connected ? 'secondary' : 'primary'} asChild>
          <a href={app.data.install_url}>
            {connected ? <Plus /> : <GitHubMark className="size-4" />}
            {connected ? t.github.addMore : t.github.connect}
          </a>
        </Button>
      ) : (
        <Button disabled title={t.github.memberOnly}>
          <GitHubMark className="size-4" />
          {t.github.connect}
        </Button>
      )
    ) : null

  return (
    <Card data-testid="github-card">
      <CardHeader
        className="px-5 pt-5"
        title={
          <span className="inline-flex items-center gap-2">
            <GitHubMark className="size-4" />
            {t.github.title}
            {app.isSuccess &&
              (!configured ? (
                <Badge tone="neutral">{t.github.notConfigured}</Badge>
              ) : connected ? (
                <Badge tone="ok">{t.github.connectedBadge(groups.length)}</Badge>
              ) : null)}
          </span>
        }
        description={t.github.subtitle}
        actions={action}
      />
      {returned && (
        <div className="px-5 pt-4">
          {returned.github === 'connected' ? (
            <Callout tone="ok" title={t.github.connectedTitle}>
              {t.github.connectedBody}
            </Callout>
          ) : (
            <Callout tone="danger" title={t.github.errorTitle}>
              {returnText(t, returned.reason)}
            </Callout>
          )}
        </div>
      )}
      {app.isPending ? (
        <div className="flex flex-col gap-3 px-4 py-5">
          <Skeleton className="h-4 w-56" />
          <Skeleton className="h-4 w-72 max-w-full" />
        </div>
      ) : app.isError ? (
        <div className="p-4">
          <ErrorState error={app.error} onRetry={() => app.refetch()} />
        </div>
      ) : !configured || reposUnavailable ? (
        <div className="mx-5 mb-5 mt-4 flex gap-3 rounded-lg border border-border-light bg-fill-weak p-3.5">
          <span className="grid size-8 shrink-0 place-items-center rounded-[10px] border border-border-light bg-surface">
            <PlugZap className="size-4 text-subtitle" />
          </span>
          <div className="min-w-0">
            <div className="text-base font-medium text-title">{t.github.notConfiguredTitle}</div>
            <p className="mt-0.5 max-w-xl font-desc text-base text-subtitle">{t.github.notConfiguredBody}</p>
            <p className="mt-2 max-w-xl font-desc text-xs text-description">{t.github.notConfiguredAdmin}</p>
          </div>
        </div>
      ) : repos.isPending ? (
        <div className="flex flex-col gap-3 px-4 py-5">
          <Skeleton className="h-8 w-48" />
          <Skeleton className="h-4 w-80 max-w-full" />
        </div>
      ) : repos.isError ? (
        <div className="p-4">
          <ErrorState error={repos.error} onRetry={() => repos.refetch()} />
        </div>
      ) : !connected ? (
        <div className="px-5 pb-5 pt-4">
          <ol className="grid gap-3 sm:grid-cols-3">
            {t.github.steps.map((s, i) => (
              <li key={s} className="flex gap-2.5 rounded-lg border border-border-light bg-fill-weak p-3">
                <span className="grid size-6 shrink-0 place-items-center rounded-full bg-fill text-xs font-medium text-subtitle">
                  {i + 1}
                </span>
                <span className="font-desc text-base text-subtitle">{s}</span>
              </li>
            ))}
          </ol>
        </div>
      ) : (
        <>
          <ul className="mt-4 divide-y divide-border-light border-t border-border-light">
            {groups.map((g) => (
              <InstallationRow key={g.installationId} account={g.account} repos={g.repos} />
            ))}
          </ul>
          <div className="flex min-h-14 items-center gap-2 rounded-b-lg border-t border-border-light bg-fill-weak px-5 py-3 font-desc text-sm text-description">
            <ExternalLink className="size-3.5 shrink-0" />
            {t.github.manageHint}
          </div>
        </>
      )}
    </Card>
  )
}

/** Debounced value: the list filters after typing pauses, not on every keystroke. */
function useDebounced<T>(value: T, ms: number): T {
  const [v, setV] = React.useState(value)
  React.useEffect(() => {
    const id = setTimeout(() => setV(value), ms)
    return () => clearTimeout(id)
  }, [value, ms])
  return v
}

/** Searchable list of the org's GitHub repositories (new-service wizard, step 1). */
export function RepoPicker({
  repos,
  value,
  onSelect,
  invalid,
}: {
  repos: GitHubRepo[]
  value: number
  onSelect: (r: GitHubRepo) => void
  invalid?: boolean
}) {
  const t = useT()
  const [query, setQuery] = React.useState('')
  const needle = useDebounced(query.trim().toLowerCase(), 150)
  const shown = React.useMemo(
    () => (needle ? repos.filter((r) => r.full_name.toLowerCase().includes(needle)) : repos),
    [repos, needle],
  )
  return (
    <div className={cn('overflow-hidden rounded-lg border border-input bg-surface-medium', invalid && 'border-danger')}>
      <div className="relative border-b border-border-light">
        <Search className="pointer-events-none absolute left-3.5 top-1/2 size-4 -translate-y-1/2 text-helper" />
        <input
          value={query}
          onChange={(e) => setQuery(e.target.value)}
          placeholder={t.github.searchRepos}
          aria-label={t.github.searchRepos}
          className="h-10 w-full bg-transparent pl-10 pr-3 text-base text-title outline-none placeholder:text-helper focus-visible:shadow-[inset_0_-2px_0_var(--focus)]"
        />
      </div>
      <div role="radiogroup" aria-label={t.github.pickRepo} className="max-h-64 overflow-y-auto scrollbar-thin">
        {shown.length === 0 ? (
          <p className="px-3 py-6 text-center font-desc text-base text-description">{t.github.noRepoMatch}</p>
        ) : (
          shown.map((r) => {
            const active = r.id === value
            const [owner, name] = r.full_name.split('/')
            return (
              <button
                key={r.id}
                type="button"
                role="radio"
                aria-checked={active}
                onClick={() => onSelect(r)}
                className={cn(
                  'flex w-full items-center gap-3 border-b border-border-light px-3.5 py-2.5 text-left transition-colors last:border-b-0 hover:bg-fill-weak focus-visible:bg-fill-weak focus-visible:shadow-[inset_0_0_0_2px_var(--focus)]',
                  active && 'bg-fill-weak hover:bg-fill-weak',
                )}
              >
                <span className={cn('grid size-4 shrink-0 place-items-center rounded-full border border-border', active && 'border-primary')}>
                  {active && <span className="size-2 rounded-full bg-primary" />}
                </span>
                <span className="flex min-w-0 flex-1 items-center gap-1.5 text-base">
                  <span className="min-w-0 truncate font-mono text-sm">
                    <span className="text-description">{owner}/</span>
                    <span className="font-medium text-title">{name}</span>
                  </span>
                  {r.private && (
                    <Badge tone="outline" className="h-4 px-1.5 text-[10px]">
                      <Lock />
                      {t.github.private}
                    </Badge>
                  )}
                </span>
                <span className="hidden shrink-0 items-center gap-1 font-mono text-[11px] text-description sm:inline-flex">
                  <GitBranch className="size-3" />
                  {r.default_branch}
                </span>
              </button>
            )
          })
        )}
      </div>
    </div>
  )
}

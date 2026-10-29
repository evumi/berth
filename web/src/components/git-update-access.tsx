import { Link } from '@tanstack/react-router'
import { useQuery } from '@tanstack/react-query'
import { api, ApiError } from '@/lib/api'
import { q } from '@/lib/queries'
import type { UpdateAppInstallations } from '@/lib/types'
import { useT } from '@/i18n'
import { ErrorState } from './common'
import { SettingsSkeleton } from './settings-skeleton'
import { Button } from './ui/button'
import { Card, CardBody, CardHeader } from './ui/card'

export const updateAppAccessQuery = () => ({ queryKey: ['update-app-installations'], queryFn: api.updateAppInstallations, staleTime: 30_000 })

/** Display only the platform organization's access checks; no token is returned by the API. */
export function GitUpdateAccessDetails({ access, repo }: { access: UpdateAppInstallations; repo: string }) {
  const t = useT().github
  const connections = access.connections ?? []
  return <div className="space-y-3" data-testid="git-update-access">
    <p className="font-desc text-sm text-description">{t.updateRepository} <span className="font-mono text-body">{repo}</span></p>
    {!access.configured ? <p className="text-sm text-description">{t.updateNoApp}</p>
      : connections.length > 0 ? <ul className="divide-y divide-border-light">{connections.map((connection) => <li key={connection.installation_id} className="space-y-1 py-3">
        <p className="break-all text-sm font-medium text-title">{connection.account} <span className="font-mono font-normal text-description">#{connection.installation_id}</span></p>
        <p className="font-desc text-sm text-description">{t.updateAccess[connection.status] ?? t.updateAccess.missing}</p>
      </li>)}</ul>
      : access.items.length === 0 && <p className="font-desc text-sm text-description">{t.updateNoConnection}</p>}
    {connections.some((c) => c.status === 'repository_missing') && <p className="font-desc text-sm text-description">{t.updateRepositoryHint(repo)}</p>}
  </div>
}

export function GitUpdateAccess({ org }: { org: string }) {
  const t = useT()
  const updates = useQuery(q.updates())
  const access = useQuery({ ...updateAppAccessQuery(), enabled: !!updates.data })
  // Git connections also work on panels that do not run the optional update service.
  if (!updates.data && updates.error instanceof ApiError && (updates.error.code === 'unavailable' || updates.error.status === 404)) return null
  if (access.isError || updates.isError) return <ErrorState error={access.error ?? updates.error} onRetry={() => { void access.refetch(); void updates.refetch() }} />
  if (access.isPending || updates.isPending) return <SettingsSkeleton variant="list" />
  if (access.data.org_id !== org) return null
  return <Card>
    <CardHeader title={t.github.updateAccessTitle} description={t.github.updateAccessHint} actions={<Button size="sm" loading={access.isFetching} onClick={() => void access.refetch()}>{t.updates.token.appRefresh}</Button>} />
    <CardBody className="space-y-4">
      <GitUpdateAccessDetails access={access.data} repo={updates.data.settings.repo} />
      <Button asChild size="sm" variant="secondary"><Link to="/o/$org/updates" params={{org}}>{t.github.openUpdates}</Link></Button>
    </CardBody>
  </Card>
}

import { useQuery } from '@tanstack/react-query'
import { backupStorageState } from '@/lib/backup-schedule'
import { q } from '@/lib/queries'
import { canEditArchitecture, useOrgMembership } from './shell'

/** Never request org-wide storage details or reuse their cache for a project-scoped member. */
export function useBackupStorage(org: string, project: string, enabled = true) {
  const membership = useOrgMembership(org)
  const scoped = membership?.access_scope === 'selected_projects' && membership.role !== 'owner'
  const options = { retry: false, refetchOnWindowFocus: 'always' } as const
  const target = useQuery({
    ...q.backupTarget(org),
    ...options,
    enabled: enabled && !!membership && !scoped,
  })
  const status = useQuery({
    ...q.projectBackupSettings(org, project),
    ...options,
    enabled: enabled && scoped,
    select: (s) => s.target_configured === false ? null : s.target_configured,
  })
  const query = scoped ? status : target
  return {
    state: backupStorageState(!!membership, query),
    retentionDays: !scoped && target.isSuccess ? target.data?.retention_days : undefined,
    canPreview: !!membership && !scoped && canEditArchitecture(membership.role),
    refresh: query.refetch,
  }
}

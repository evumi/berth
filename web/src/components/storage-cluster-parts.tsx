import * as React from 'react'
import { useQueryClient } from '@tanstack/react-query'
import { Network } from 'lucide-react'
import { ApiError } from '@/lib/api'
import { qk } from '@/lib/queries'
import type { StorageContext } from '@/lib/storage'
import { errorText, useT } from '@/i18n'
import { SEC_HEAD } from './project-settings'
import { CardHeader } from './ui/card'

// Pieces the cluster panel and the migration share.

/** Refetches the storage views of the project (every environment shows the same cluster), and the capability flag when storage was just created. */
export function useClusterRefresh(ctx: StorageContext) {
  const qc = useQueryClient()
  const { org, project } = ctx
  return React.useCallback((capabilities = false) => Promise.all([
    qc.invalidateQueries({ queryKey: ['org', org, 'project', project, 'storage'], predicate: (query) => query.queryKey.at(-1) === 'view' }),
    capabilities ? qc.invalidateQueries({ queryKey: qk.capabilities(org, project) }) : undefined,
  ]), [qc, org, project])
}

/** 409 quorum, cluster_busy and the migration's own conflicts have their own lines; the server's detail says which rule applied. */
export function clusterError(t: ReturnType<typeof useT>, error: unknown): string {
  if (error instanceof ApiError && (error.code === 'quorum' || error.code === 'cluster_busy' || error.code === 'still_finishing' || error.code === 'not_ready')) {
    const own = t.storage.cluster.errors[error.code]
    return error.message ? `${own} ${t.errors.detail(error.message)}` : own
  }
  return errorText(t, error)
}

/** A select closed on Enter submits its form, like a native select; the popup still opens with Space or the arrows. */
export function submitOnEnter(event: React.KeyboardEvent<HTMLFormElement>) {
  const target = event.target
  if (event.key !== 'Enter' || !(target instanceof HTMLElement) || !target.matches('[data-select-trigger][data-state="closed"]')) return
  event.preventDefault()
  event.stopPropagation()
  event.currentTarget.requestSubmit()
}

export function ClusterHead({ actions, description }: { actions?: React.ReactNode; description?: React.ReactNode }) {
  const t = useT().storage.cluster
  return <CardHeader
    className={SEC_HEAD}
    icon={<Network />}
    title={t.title}
    description={description}
    actions={actions}
  />
}


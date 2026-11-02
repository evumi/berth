import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { KeyRound, RefreshCw } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { ConfigToken } from '@/lib/types'
import { fmtDateTime, relTime, useLang, useT } from '@/i18n'
import { ConfirmDialog } from './confirm'
import { toastError } from './shell'
import { Button } from './ui/button'
import { toast } from './ui/feedback'
import { ListSkeleton } from './loading-skeleton'
import { ErrorState } from './common'

/** The config token part of the project settings: one row per environment, never a value. */
export function ConfigTokenSettings({ org, project, canWrite }: { org: string; project: string; canWrite: boolean }) {
  const t = useT()
  const lang = useLang()
  const qc = useQueryClient()
  const tokens = useQuery(q.configTokens(org, project))
  // undefined: closed; '': every environment; else that environment.
  const [confirm, setConfirm] = React.useState<{ env: string; name: string } | undefined>()
  const rotate = useMutation({
    mutationFn: (env: string) => api.rotateConfigToken(org, project, env || undefined),
    onSuccess: (r) => {
      qc.setQueryData(qk.configTokens(org, project), (old: { items: ConfigToken[]; next: string } | undefined) => {
        const byEnv = new Map((old?.items ?? []).map((x) => [x.environment_id, x]))
        for (const x of r.items) byEnv.set(x.environment_id, x)
        return { items: [...byEnv.values()], next: '' }
      })
      void qc.invalidateQueries({ queryKey: qk.configTokens(org, project) })
      setConfirm(undefined)
      toast(t.config.rotated)
    },
    onError: (e) => {
      setConfirm(undefined)
      toastError(t, e)
    },
  })
  const items = tokens.data?.items ?? []
  const stillValid = (x: ConfigToken) => !!x.previous_valid_until && Date.parse(x.previous_valid_until) > Date.now()
  return (
    <section className="flex flex-col gap-2" aria-labelledby="p-config-token" data-testid="config-tokens">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="min-w-0">
          <h3 id="p-config-token" className="flex items-center gap-1.5 text-base font-medium text-title">
            <KeyRound className="size-4 text-description" aria-hidden />
            {t.config.tokenTitle}
          </h3>
          <p className="mt-0.5 font-desc text-xs text-description">{t.config.tokenHint}</p>
        </div>
        {canWrite && items.length > 1 && (
          <Button size="sm" variant="outline" className="shrink-0" onClick={() => setConfirm({ env: '', name: '' })}>
            <RefreshCw />
            {t.config.rotateAll}
          </Button>
        )}
      </div>
      {tokens.isPending ? (
        <ListSkeleton rows={2} />
      ) : tokens.isError ? (
        <ErrorState error={tokens.error} onRetry={() => tokens.refetch()} />
      ) : items.length === 0 ? (
        <p className="rounded-lg border border-dashed border-border px-3 py-4 text-center font-desc text-sm text-description">{t.config.tokenEmpty}</p>
      ) : (
        <ul className="divide-y divide-border-light">
          {items.map((x) => (
            <li key={x.environment_id} className="flex items-center justify-between gap-3 px-3.5 py-2.5">
              <div className="min-w-0">
                <div className="truncate text-base font-medium text-title">{x.environment_name}</div>
                <div className="font-desc text-xs text-description">
                  {t.config.tokenCreated(relTime(lang, x.created_at))}
                  {stillValid(x) && <span className="text-warning-fg"> · {t.config.tokenPrevious(fmtDateTime(lang, x.previous_valid_until))}</span>}
                </div>
              </div>
              {canWrite && (
                <Button size="sm" variant="outline" className="shrink-0" onClick={() => setConfirm({ env: x.environment_id, name: x.environment_name })}>
                  {t.config.rotate}
                </Button>
              )}
            </li>
          ))}
        </ul>
      )}
      <ConfirmDialog
        open={confirm !== undefined}
        onOpenChange={(o) => !o && setConfirm(undefined)}
        title={confirm?.env ? t.config.rotateTitle(confirm.name) : t.config.rotateAllTitle}
        body={t.config.rotateBody}
        confirmLabel={confirm?.env ? t.config.rotate : t.config.rotateAll}
        danger
        loading={rotate.isPending}
        onConfirm={() => confirm && rotate.mutate(confirm.env)}
      />
    </section>
  )
}

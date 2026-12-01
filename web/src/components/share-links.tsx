import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Link2, Plus } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { SHARE_TTLS, shareLinkState, type ShareLinkState } from '@/lib/protection'
import type { ShareLink } from '@/lib/types'
import { fmtDateTime, relTime, useLang, useT } from '@/i18n'
import { toastError } from './shell'
import { CopyButton } from './common'
import { ConfirmDialog } from './confirm'
import { Badge } from './ui/badge'
import { Button } from './ui/button'
import { Dialog, DialogContent } from './ui/dialog'
import { Field, Input, NativeSelect } from './ui/input'
import { Callout, Skeleton, toast } from './ui/feedback'

const stateTone: Record<ShareLinkState, 'ok' | 'outline' | 'neutral'> = { active: 'ok', expired: 'outline', revoked: 'neutral' }

/**
 * Share links of one environment: list, create (the URL is shown once), revoke. Viewers see the
 * list only. An unprotected environment needs no link, so creating is off there.
 */
export function ShareLinksDialog({
  org,
  envId,
  envLabel,
  isProtected,
  canWrite,
  open,
  onOpenChange,
}: {
  org: string
  envId: string
  envLabel: string
  isProtected: boolean
  canWrite: boolean
  open: boolean
  onOpenChange: (v: boolean) => void
}) {
  const t = useT()
  const lang = useLang()
  const qc = useQueryClient()
  const links = useQuery({ ...q.shareLinks(org, envId), enabled: open && !!envId })
  const [ttl, setTtl] = React.useState<number>(24)
  const [created, setCreated] = React.useState<string>()
  const [revoking, setRevoking] = React.useState<ShareLink>()
  React.useEffect(() => {
    if (open) {
      setCreated(undefined)
      setTtl(24)
    }
  }, [open])
  const key = qk.shareLinks(org, envId)
  const create = useMutation({
    gcTime: 0,
    mutationFn: () => api.createShareLink(org, envId, ttl),
    onSuccess: (r) => {
      setCreated(r.url)
      void qc.invalidateQueries({ queryKey: key })
    },
    onError: (e) => toastError(t, e),
  })
  React.useEffect(() => {
    if (!open) create.reset()
  }, [open])
  const revoke = useMutation({
    mutationFn: (id: string) => api.revokeShareLink(org, id),
    onSuccess: () => {
      setRevoking(undefined)
      toast(t.protection.revoked)
      void qc.invalidateQueries({ queryKey: key })
    },
    onError: (e) => toastError(t, e),
  })
  const items = links.data?.items ?? []
  return (
    <>
      <Dialog open={open} onOpenChange={onOpenChange}>
        <DialogContent title={t.protection.shareTitle(envLabel)} description={t.protection.shareDesc} className="sm:max-w-[560px]">
          <div className="flex flex-col gap-5">
            {!isProtected && <Callout tone="warn">{t.protection.notProtected}</Callout>}
            {!canWrite && isProtected && <Callout>{t.common.readonlyHint}</Callout>}
            {created ? (
              <div className="flex flex-col gap-2 rounded-lg border border-border-light bg-fill-weak p-3">
                <div className="text-base font-medium text-title">{t.protection.createdTitle}</div>
                <div className="flex min-w-0 items-center gap-2">
                  <Input readOnly value={created} aria-label={t.protection.createdTitle} className="font-mono text-sm" onFocus={(e) => e.currentTarget.select()} />
                  <CopyButton value={created} label={t.common.copy} className="shrink-0" />
                </div>
                <Callout tone="warn">{t.protection.createdWarn}</Callout>
              </div>
            ) : (
              canWrite &&
              isProtected && (
                <div className="flex flex-col gap-2 sm:flex-row sm:items-end">
                  <Field label={t.protection.ttl} htmlFor="share-ttl" className="sm:w-44">
                    <NativeSelect id="share-ttl" value={String(ttl)} onChange={(e) => setTtl(Number(e.target.value))}>
                      {SHARE_TTLS.map((h) => (
                        <option key={h} value={h}>
                          {t.protection.ttlOption(h)}
                        </option>
                      ))}
                    </NativeSelect>
                  </Field>
                  <Button variant="primary" loading={create.isPending} onClick={() => create.mutate()}>
                    <Plus />
                    {t.protection.create}
                  </Button>
                </div>
              )
            )}
            <div className="flex flex-col gap-2">
              <div className="text-base font-medium text-title">{t.protection.listTitle}</div>
              {links.isPending ? (
                <div className="flex flex-col gap-2 rounded-lg border border-border-light p-3">
                  <Skeleton className="h-4 w-48" />
                  <Skeleton className="h-4 w-32" />
                </div>
              ) : items.length === 0 ? (
                <p className="rounded-lg border border-dashed border-border px-3 py-4 text-center font-desc text-sm text-description">{t.protection.empty}</p>
              ) : (
                <ul className="divide-y divide-border-light overflow-hidden rounded-lg border border-border-light">
                  {items.map((l) => {
                    const st = shareLinkState(l)
                    return (
                      <li key={l.id} className="flex items-center gap-3 px-3.5 py-2.5">
                        <Link2 className="size-4 shrink-0 text-description" aria-hidden />
                        <div className="min-w-0 flex-1">
                          <div className="truncate font-mono text-sm text-title">{l.host}</div>
                          <div className="mt-0.5 font-desc text-xs text-description [overflow-wrap:anywhere]">
                            {l.created_by_email} · {relTime(lang, l.created_at)}
                            {' · '}
                            <span title={fmtDateTime(lang, l.expires_at)} className="whitespace-nowrap">
                              {st === 'active'
                                ? t.protection.expiresIn(relTime(lang, l.expires_at))
                                : st === 'revoked'
                                  ? t.protection.revokedAt(fmtDateTime(lang, l.revoked_at ?? undefined))
                                  : t.protection.expiredAt(fmtDateTime(lang, l.expires_at))}
                            </span>
                          </div>
                        </div>
                        <Badge tone={stateTone[st]}>{t.protection.state[st]}</Badge>
                        {canWrite && st === 'active' && (
                          <Button size="sm" variant="outline" onClick={() => setRevoking(l)} aria-label={`${t.protection.revoke} ${l.host}`}>
                            {t.protection.revoke}
                          </Button>
                        )}
                      </li>
                    )
                  })}
                </ul>
              )}
            </div>
          </div>
        </DialogContent>
      </Dialog>
      <ConfirmDialog
        open={!!revoking}
        onOpenChange={(v) => !v && setRevoking(undefined)}
        title={t.protection.revokeTitle}
        body={t.protection.revokeBody}
        confirmLabel={t.protection.revoke}
        danger
        loading={revoke.isPending}
        onConfirm={() => revoking && revoke.mutate(revoking.id)}
      />
    </>
  )
}

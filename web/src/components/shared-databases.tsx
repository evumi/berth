import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Database, Unlink } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { Service } from '@/lib/types'
import { useT } from '@/i18n'
import { toastError } from '@/components/shell'
import { ConfirmDialog } from '@/components/confirm'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardHeader } from '@/components/ui/card'
import { NativeSelect } from '@/components/ui/input'
import { Skeleton, toast } from '@/components/ui/feedback'

/** The org's databases other projects share, for an application to link to (production only). */
export function SharedDatabasesCard({ org, svc, canWrite }: { org: string; svc: Service; canWrite: boolean }) {
  const t = useT()
  const qc = useQueryClient()
  const list = useQuery(q.sharedDatabases(org, svc.project_id))
  const [pick, setPick] = React.useState('')
  const [unlinking, setUnlinking] = React.useState<{ id: string; name: string } | null>(null)
  // A link writes the service's production variables, so every environment's list is refreshed.
  const refresh = () => {
    void qc.invalidateQueries({ queryKey: qk.sharedDatabases(org, svc.project_id) })
    void qc.invalidateQueries({ predicate: (x) => x.queryKey[0] === 'org' && x.queryKey[1] === org && x.queryKey[2] === 'env' && x.queryKey[4] === 'variables' })
  }
  const add = useMutation({
    mutationFn: (db: string) => api.addLink(org, db, svc.id),
    onSuccess: () => {
      setPick('')
      refresh()
      toast(t.db.sharedLinked)
    },
    onError: (e) => toastError(t, e),
  })
  const remove = useMutation({
    mutationFn: (db: string) => api.deleteLink(org, db, svc.id),
    onSuccess: () => {
      setUnlinking(null)
      refresh()
    },
    onError: (e) => toastError(t, e),
  })

  const dbs = list.data ?? []
  // Nothing to show to a viewer when nothing is shared and nothing is linked.
  if (list.isSuccess && dbs.length === 0 && !canWrite) return null
  const linked = dbs.filter((d) => d.linked_services.includes(svc.id))
  const free = dbs.filter((d) => !d.linked_services.includes(svc.id))
  const kindName = (k: string) => t.db.kinds[k as keyof typeof t.db.kinds] ?? k

  return (
    <Card>
      <CardHeader className="px-5 pt-5" icon={<Database />} title={t.db.sharedTitle} description={t.db.sharedSubtitle} />
      {list.isPending ? (
        <CardBody className="px-5 pb-5">
          <Skeleton className="h-4 w-40" />
        </CardBody>
      ) : list.isError ? (
        <CardBody className="px-5 pb-5">
          <p className="font-desc text-base text-description">{list.error.message}</p>
        </CardBody>
      ) : dbs.length === 0 ? (
        <CardBody className="px-5 pb-5">
          <p className="font-desc text-base text-description">{t.db.sharedEmpty}</p>
        </CardBody>
      ) : (
        <>
          {linked.length > 0 && (
            <ul className="mx-5 mt-1 divide-y divide-border-light">
              {linked.map((d) => (
                <li key={d.id} className="flex min-h-12 items-center gap-3 py-2">
                  <span className="min-w-0 flex-1 truncate text-base font-medium text-title">
                    {d.name}
                    <span className="ml-1.5 font-normal text-description">
                      {kindName(d.kind)}, {t.db.sharedFrom(d.project_name)}
                    </span>
                  </span>
                  {canWrite && (
                    <Button size="icon-sm" variant="danger-ghost" aria-label={`${t.db.unlink} ${d.name}`} onClick={() => setUnlinking({ id: d.id, name: d.name })}>
                      <Unlink />
                    </Button>
                  )}
                </li>
              ))}
            </ul>
          )}
          {canWrite && free.length > 0 && (
            <div className="mt-2 flex gap-2 border-t border-border-light bg-fill-weak px-5 py-3">
              <NativeSelect value={pick} onChange={(e) => setPick(e.target.value)} className="min-w-0 flex-1" aria-label={t.db.sharedPick}>
                <option value="">{t.db.sharedPick}</option>
                {free.map((d) => (
                  <option key={d.id} value={d.id}>
                    {d.name} ({kindName(d.kind)}, {t.db.sharedFrom(d.project_name)})
                  </option>
                ))}
              </NativeSelect>
              <Button disabled={!pick} loading={add.isPending} onClick={() => add.mutate(pick)}>
                {t.db.link}
              </Button>
            </div>
          )}
          {!canWrite && linked.length === 0 && (
            <CardBody className="px-5 pb-5">
              <p className="font-desc text-base text-description">{t.db.noLinks}</p>
            </CardBody>
          )}
        </>
      )}
      <ConfirmDialog
        open={!!unlinking}
        onOpenChange={(o) => !o && setUnlinking(null)}
        title={t.db.sharedUnlinkTitle(unlinking?.name ?? '')}
        body={t.db.sharedUnlinkBody}
        confirmLabel={
          <>
            <Unlink />
            {t.db.unlink}
          </>
        }
        danger
        loading={remove.isPending}
        onConfirm={() => unlinking && remove.mutate(unlinking.id)}
      />
    </Card>
  )
}

import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ScanSearch } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { EvumiAdoption, Service } from '@/lib/types'
import { cn } from '@/lib/utils'
import { useT } from '@/i18n'
import { can, toastError, useOrgRole } from '@/components/shell'
import { Mono } from '@/components/common'
import { ConfirmDialog } from '@/components/confirm'
import { SEC_BODY, SEC_FOOT, SEC_HEAD } from '@/components/project-settings'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardFooter, CardHeader } from '@/components/ui/card'
import { Callout, toast } from '@/components/ui/feedback'

const EVUMI_IMAGE = /^ghcr\.io\/evumi\/evumi(:[^@/]+|@sha256:[0-9a-f]+)?$/

/** A service running Evumi's own image, installed by hand or by the template (templates.EvumiImage). */
export function isEvumiImage(svc: Pick<Service, 'source'>) {
  return svc.source.type === 'image' && EVUMI_IMAGE.test(svc.source.image ?? '')
}

const stateTone = { identified: 'ok', pending: 'progress', blocked: 'warn' } as const

/**
 * Adoption of an Evumi installed as plain image services. Berth reads where the running analytics
 * keeps its data and how it writes, and an owner records exactly that; nothing is deployed, so
 * the data stays on its volume and the next deployment opens the same database.
 */
export function EvumiAdoptionCard({ org, project }: { org: string; project: string }) {
  const { data } = useQuery(q.evumiAdoption(org, project))
  const { data: services } = useQuery(q.services(org, project))
  if (!data) return null
  const name = (id?: string) => services?.items.find((s) => s.id === id)?.name ?? id
  return <AdoptionCard org={org} project={project} a={data} name={name} />
}

function AdoptionCard({ org, project, a, name }: { org: string; project: string; a: EvumiAdoption; name: (id?: string) => string | undefined }) {
  const t = useT()
  const e = t.evumiAdopt
  const qc = useQueryClient()
  const owner = can(useOrgRole(org), 'owner')
  const [review, setReview] = React.useState(false)
  const adopt = useMutation({
    mutationFn: () => api.adoptEvumi(org, project, { app_service_id: a.app_service_id ?? '', analytics_service_id: a.analytics_service_id ?? '', changes: a.changes }),
    onSuccess: (next) => {
      qc.setQueryData(qk.evumiAdoption(org, project), next)
      void qc.invalidateQueries({ queryKey: ['org', org, 'project', project] })
      void qc.invalidateQueries({ queryKey: ['org', org, 'service'] })
      setReview(false)
      toast(e.adopted)
    },
    onError: (err) => {
      setReview(false)
      // A 409 means the installation changed since it was shown.
      void qc.invalidateQueries({ queryKey: qk.evumiAdoption(org, project) })
      toastError(t, err)
    },
  })

  const rows: [string, React.ReactNode][] = []
  if (a.app_service_id) rows.push([e.app, name(a.app_service_id)])
  if (a.analytics_service_id) rows.push([e.analytics, name(a.analytics_service_id)])
  if (a.protocol) rows.push([e.protocol, e.protocols[a.protocol]])
  if (a.storage) rows.push([e.storage, a.storage === 'r2' ? e.storageR2 : e.storageLocal])
  if (a.mount_path) rows.push([e.mountPath, <Mono>{a.mount_path}</Mono>])
  if (a.volume) rows.push([e.volume, <Mono>{a.volume}</Mono>])

  return (
    <Card>
      <CardHeader
        className={SEC_HEAD}
        icon={<ScanSearch />}
        title={
          <span className="flex flex-wrap items-center gap-2">
            {e.title}
            <Badge tone={stateTone[a.state]}>{e.states[a.state]}</Badge>
          </span>
        }
        description={e.description[a.state]}
      />
      <CardBody className={cn(SEC_BODY, 'flex flex-col gap-4')}>
        {rows.length > 0 && (
          <dl className="grid gap-x-6 gap-y-2 sm:grid-cols-2">
            {rows.map(([k, v]) => (
              <div key={k} className="flex min-w-0 flex-col">
                <dt className="text-xs font-medium text-subtitle">{k}</dt>
                <dd className="truncate text-sm text-body">{v}</dd>
              </div>
            ))}
          </dl>
        )}
        {a.state === 'blocked' && (
          <Callout tone="warn" title={e.blockedTitle}>
            <ul className="flex list-disc flex-col gap-1 pl-4">
              {a.reasons.map((r, i) => (
                <li key={`${r.code}-${r.service_id ?? ''}-${r.key ?? ''}-${i}`}>
                  {e.reasons[r.code] ?? r.code}
                  {(r.service_id || r.key) && (
                    <span className="text-description">
                      {' '}
                      ({[r.service_id && name(r.service_id), r.key].filter(Boolean).map((x, j) => <React.Fragment key={j}>{j > 0 && ' · '}<Mono>{x}</Mono></React.Fragment>)})
                    </span>
                  )}
                </li>
              ))}
            </ul>
          </Callout>
        )}
        {a.state === 'pending' && (
          <div className="flex flex-col gap-2">
            <h3 className="text-md font-medium text-title">{e.changesTitle}</h3>
            <ul className="flex list-disc flex-col gap-1 pl-4 font-desc text-sm text-body">
              {a.changes.map((c) => <li key={c}>{e.changes[c]}</li>)}
            </ul>
            <p className="font-desc text-sm text-description">{e.noDeploy}</p>
          </div>
        )}
      </CardBody>
      {a.state === 'pending' && (
        <CardFooter className={SEC_FOOT}>
          <span className="min-w-0 font-desc text-sm text-description">{owner ? e.ownerHint : e.ownerOnly}</span>
          {owner && (
            <Button size="sm" variant="primary" onClick={() => setReview(true)}>
              {e.review}
            </Button>
          )}
        </CardFooter>
      )}
      <ConfirmDialog
        open={review}
        onOpenChange={setReview}
        title={e.confirmTitle}
        body={
          <span className="flex flex-col gap-2">
            {rows.map(([k, v]) => (
              <span key={k} className="flex flex-col">
                <span className="text-xs font-medium text-subtitle">{k}</span>
                <span className="font-mono text-xs text-body">{v}</span>
              </span>
            ))}
            <span>{e.noDeploy}</span>
          </span>
        }
        confirmLabel={e.adopt}
        loading={adopt.isPending}
        onConfirm={() => adopt.mutate()}
      />
    </Card>
  )
}

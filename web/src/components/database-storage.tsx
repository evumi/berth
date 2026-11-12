import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { HardDrive } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { parseVolumeSize, usagePercent } from '@/lib/db-options'
import type { DatabaseStorage, VolumeUsageState } from '@/lib/types'
import { fmtBytes } from '@/lib/utils'
import { fmtDateTime, useLang, useT } from '@/i18n'
import { toastError } from '@/components/shell'
import { Mono } from '@/components/common'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardHeader } from '@/components/ui/card'
import { Field, Input } from '@/components/ui/input'
import { Callout, toast } from '@/components/ui/feedback'

const stateTone: Record<VolumeUsageState, 'ok' | 'warn' | 'danger' | 'neutral'> = { ok: 'ok', warning: 'warn', over: 'danger', unknown: 'neutral' }

/** Where a database keeps its data (named volumes per member), the size threshold and usage. */
export function DatabaseStorageCard({ org, service, environment, canWrite }: { org: string; service: string; environment: string; canWrite: boolean }) {
  const t = useT()
  const lang = useLang()
  const d = t.dbOptions
  const qc = useQueryClient()
  const storage = useQuery(q.databaseStorage(org, service, environment))
  const [size, setSize] = React.useState('')
  const grow = useMutation({
    mutationFn: (gb: number) => api.setDatabaseVolumeSize(org, service, gb, environment),
    onSuccess: (v: DatabaseStorage) => {
      qc.setQueryData(qk.databaseStorage(org, service, environment), v)
      void qc.invalidateQueries({ queryKey: ['org', org, 'service', service] })
      setSize('')
      toast(d.grown(v.size_gb))
    },
    onError: (e) => toastError(t, e),
  })
  const v = storage.data
  if (!v) return null
  const min = Math.max(1, v.size_gb + 1)
  const next = parseVolumeSize(size, min, 16384)
  return (
    <Card data-testid="database-storage">
      <CardHeader
        className="px-5 pt-5"
        icon={<HardDrive />}
        title={d.storageTitle}
        description={d.cardSubtitle}
        actions={<Badge tone="outline">{d.notEnforced}</Badge>}
      />
      <div className="flex flex-col gap-4 px-5 pb-5 pt-4">
        <p className="font-desc text-sm text-description">{d.persistentBody(v.mount_path)}</p>
        <div className="flex flex-wrap items-center gap-2 text-sm">
          <span className="text-description">{d.threshold}:</span>
          <span className="font-medium text-title">{v.size_gb > 0 ? `${v.size_gb} GB` : d.noThreshold}</span>
        </div>
        {v.volumes.length === 0 ? (
          <p className="rounded-lg border border-dashed border-border px-3 py-4 text-center font-desc text-sm text-description">{d.noVolumes}</p>
        ) : (
          <ul className="flex flex-col divide-y divide-border-light rounded-lg border border-border-light">
            {v.volumes.map((vol) => {
              const pct = usagePercent(vol.used_bytes, v.size_gb)
              return (
                <li key={vol.volume} className="flex flex-col gap-1.5 px-3 py-2.5 sm:flex-row sm:items-center sm:justify-between">
                  <div className="min-w-0">
                    <div className="flex flex-wrap items-center gap-2 text-base text-title">
                      {d.member(vol.member)}
                      {vol.role && <Badge tone="neutral">{vol.role}</Badge>}
                    </div>
                    <Mono className="block break-all text-xs text-subtitle">{vol.volume}</Mono>
                    <span className="font-desc text-xs text-description">{d.node}: {vol.node_id}</span>
                  </div>
                  <div className="flex shrink-0 flex-col items-start gap-1 sm:items-end">
                    <Badge tone={stateTone[vol.state]}>{d.states[vol.state] ?? vol.state}</Badge>
                    <span className="text-sm tabular-nums text-subtitle">
                      {vol.used_bytes == null ? d.notMeasured : `${d.used} ${fmtBytes(vol.used_bytes)}${pct != null ? ` · ${pct}%` : ''}`}
                    </span>
                    {vol.measured_at && <span className="font-desc text-xs text-description">{fmtDateTime(lang, vol.measured_at)}</span>}
                  </div>
                </li>
              )
            })}
          </ul>
        )}
        {canWrite && (
          <form
            className="flex flex-col gap-2 sm:flex-row sm:items-end"
            onSubmit={(e) => {
              e.preventDefault()
              if (next) grow.mutate(next)
            }}
          >
            <Field label={d.sizeLabel} htmlFor="db-grow" hint={d.growHint} error={size !== '' && !next ? d.sizeInvalid(min, 16384) : undefined} className="sm:w-96">
              <Input id="db-grow" inputMode="numeric" value={size} placeholder={String(min)} onChange={(e) => setSize(e.target.value)} className="w-32 font-mono" />
            </Field>
            <Button type="submit" disabled={!next} loading={grow.isPending} className="sm:mb-6">{d.grow}</Button>
          </form>
        )}
        {!v.backups.target_configured ? (
          <Callout tone="warn">{d.noTarget}</Callout>
        ) : (
          <p className="font-desc text-sm text-description">
            {v.backups.last_succeeded_at ? d.lastBackup(fmtDateTime(lang, v.backups.last_succeeded_at)) : d.noBackup}
          </p>
        )}
      </div>
    </Card>
  )
}

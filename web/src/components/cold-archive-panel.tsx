import * as React from 'react'
import { useMutation, useQuery } from '@tanstack/react-query'
import { Archive, Download, Search } from 'lucide-react'
import { api } from '@/lib/api'
import type { ColdArchivePartition } from '@/lib/types'
import { fmtBytes } from '@/lib/utils'
import { useT } from '@/i18n'
import { useTelemetryText } from '@/i18n/telemetry'
import { can, toastError, useOrgRole } from './shell'
import { Badge, Chip } from './ui/badge'
import { Button } from './ui/button'
import { Card, CardBody, CardHeader } from './ui/card'
import { Input, NativeSelect } from './ui/input'
import { SEC_BODY, SEC_HEAD } from './project-settings'

export function ColdArchivePanel({
  org,
  dataset,
}: {
  org: string
  dataset: 'otel-traces' | 'waf-events'
}) {
  const T = useT()
  const t = useTelemetryText()
  const canExport = can(useOrgRole(org), 'member')
  const query = useQuery({
    queryKey: ['org', org, 'telemetry-archives', dataset],
    queryFn: () => api.orgTelemetryArchives(org, dataset),
    refetchInterval: 60_000,
  })
  const parts = React.useMemo(
    () => [...(query.data?.items ?? [])].sort((a, b) => b.day_utc.localeCompare(a.day_utc)),
    [query.data?.items],
  )
  const [selectedDay, setSelectedDay] = React.useState('')
  const [searchId, setSearchId] = React.useState('')
  const [matches, setMatches] = React.useState<Record<string, unknown>[] | null>(null)

  React.useEffect(() => {
    if (!selectedDay && parts.length > 0) {
      setSelectedDay(parts[0]!.day_utc)
    }
  }, [parts, selectedDay])

  const download = useMutation({
    mutationFn: async (p: ColdArchivePartition) => {
      const blob = await api.downloadOrgTelemetryArchive(org, { dataset, day_utc: p.day_utc, part: p.part })
      const url = URL.createObjectURL(blob)
      const a = document.createElement('a')
      a.href = url
      a.download = `${p.org_slug}-${p.dataset}-${p.day_utc}.parquet`
      document.body.appendChild(a)
      a.click()
      a.remove()
      URL.revokeObjectURL(url)
    },
    onError: (e) => toastError(T, e),
  })

  const lookup = useMutation({
    mutationFn: async () => {
      const id = searchId.trim()
      if (!selectedDay || !id) return { dataset, day_utc: selectedDay, items: [] }
      if (dataset === 'otel-traces') {
        const isHexTrace = /^[0-9a-f]{32}$/i.test(id)
        return api.lookupOrgTelemetryArchive(org, {
          dataset,
          day_utc: selectedDay,
          ...(isHexTrace ? { trace_id: id } : { request_id: id }),
        })
      }
      return api.lookupOrgTelemetryArchive(org, { dataset, day_utc: selectedDay, request_id: id })
    },
    onSuccess: (res) => setMatches(res.items ?? []),
    onError: (e) => toastError(T, e),
  })

  if (parts.length === 0) return null

  return (
    <Card data-testid={`cold-archive-${dataset}`}>
      <CardHeader className={SEC_HEAD} icon={<Archive />} title={t.coldArchiveTitle} description={t.coldArchiveDesc} />
      <CardBody className={`${SEC_BODY} flex flex-col gap-4`}>
        {canExport && (
          <div className="flex flex-wrap items-center gap-2">
            <NativeSelect
              aria-label={t.coldColDay}
              value={selectedDay}
              onChange={(e) => {
                setSelectedDay(e.target.value)
                setMatches(null)
              }}
              className="w-40 font-mono"
            >
              {parts.map((p) => (
                <option key={`${p.day_utc}-${p.part}`} value={p.day_utc}>
                  {p.day_utc}
                </option>
              ))}
            </NativeSelect>
            <Input
              className="min-w-56 flex-1 font-mono"
              placeholder={dataset === 'otel-traces' ? t.coldLookupPlaceholderTrace : t.coldLookupPlaceholderWaf}
              value={searchId}
              onChange={(e) => setSearchId(e.target.value)}
            />
            <Button
              type="button"
              size="sm"
              loading={lookup.isPending}
              disabled={!selectedDay || !searchId.trim()}
              onClick={() => lookup.mutate()}
            >
              <Search className="size-3.5" />
              {t.coldLookupButton}
            </Button>
          </div>
        )}

        {matches !== null && (
          <div className="rounded-lg bg-fill-weak p-3">
            {matches.length === 0 ? (
              <p className="font-desc text-xs text-description">{t.coldLookupNone}</p>
            ) : (
              <div className="flex flex-col gap-2">
                <p className="font-desc text-xs font-medium text-subtitle">{t.coldLookupMatches(matches.length)}</p>
                <pre className="max-h-56 overflow-auto rounded bg-surface p-2 font-mono text-xs text-body">
                  {JSON.stringify(matches, null, 2)}
                </pre>
              </div>
            )}
          </div>
        )}

        <div className="max-h-64 overflow-auto">
          <table className="w-full text-sm tabular-nums">
            <thead>
              <tr className="border-b border-border-light text-left font-desc text-xs text-description">
                <th className="pb-2 pr-4 font-normal">{t.coldColDay}</th>
                <th className="pb-2 pr-4 text-right font-normal">{t.coldColRows}</th>
                <th className="pb-2 pr-4 text-right font-normal">{t.coldColSize}</th>
                <th className="pb-2 pr-4 font-normal">{t.coldColLocation}</th>
                {canExport && <th className="pb-2 text-right font-normal">{t.coldColAction}</th>}
              </tr>
            </thead>
            <tbody className="divide-y divide-border-light">
              {parts.slice(0, 60).map((p) => (
                <tr key={`${p.day_utc}-${p.part}`}>
                  <td className="py-2 pr-4 font-mono text-title">{p.day_utc}</td>
                  <td className="py-2 pr-4 text-right">{p.row_count.toLocaleString()}</td>
                  <td className="py-2 pr-4 text-right">{fmtBytes(p.size_bytes)}</td>
                  <td className="py-2 pr-4">
                    <span className="flex flex-wrap gap-1.5">
                      {p.local_present && <Chip>{t.coldLocal}</Chip>}
                      {p.remote_synced && <Badge tone="ok">{t.coldS3}</Badge>}
                      {p.encrypted && <Badge tone="neutral">{t.coldEncrypted}</Badge>}
                    </span>
                  </td>
                  {canExport && (
                    <td className="py-2 text-right">
                      <Button
                        type="button"
                        size="sm"
                        variant="outline"
                        loading={download.isPending}
                        onClick={() => download.mutate(p)}
                      >
                        <Download className="size-3.5" />
                        {t.coldDownload}
                      </Button>
                    </td>
                  )}
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      </CardBody>
    </Card>
  )
}

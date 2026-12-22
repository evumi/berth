import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { HardDrive } from 'lucide-react'
import { useT } from '@/i18n'
import { useEdgeCacheText } from '@/i18n/edge-cache'
import {
  EDGE_CACHE_LIMITS,
  edgeCacheAPI,
  edgeCacheOutOfRange,
  formatBytes,
  hitRate,
  validPurgePrefix,
  type EdgeCacheNumberKey,
  type EdgeCacheView,
  type ServiceEdgeCacheView,
} from '@/lib/edge-cache'
import { cn } from '@/lib/utils'
import { ErrorState } from './common'
import { SettingsSkeleton } from './settings-skeleton'
import { toastError } from './toast-error'
import { can, useOrgRole } from './shell'
import { SEC_BODY, SEC_FOOT, SEC_HEAD, SwitchRow } from './project-settings'
import { SettingsCard } from './settings-card'
import { Card, CardHeader, CardBody, CardFooter } from './ui/card'
import { Button } from './ui/button'
import { Badge } from './ui/badge'
import { Field, Input } from './ui/input'
import { Callout, toast } from './ui/feedback'

export function PlatformEdgeCacheSettings() {
  const q = useQuery({ queryKey: ['platform-edge-cache'], queryFn: edgeCacheAPI.platform, refetchInterval: 10000 })
  if (q.isPending) return <SettingsSkeleton />
  if (q.isError) return <ErrorState error={q.error} onRetry={() => q.refetch()} />
  return <PlatformForm view={q.data} />
}

function PlatformForm({ view }: { view: EdgeCacheView }) {
  const t = useEdgeCacheText(), T = useT(), qc = useQueryClient()
  const [draft, setDraft] = React.useState(view.settings)
  const [raw, setRaw] = React.useState<Partial<Record<EdgeCacheNumberKey, string>>>({})
  const previous = React.useRef(view.settings)
  // Polling refreshes the view; only adopt it while the user has no unsaved edits.
  React.useEffect(() => {
    if (JSON.stringify(draft) === JSON.stringify(previous.current)) setDraft(view.settings)
    previous.current = view.settings
  }, [view.settings, draft])
  const save = useMutation({
    mutationFn: () => edgeCacheAPI.putPlatform(draft),
    onSuccess: (v) => { qc.setQueryData(['platform-edge-cache'], v); setDraft(v.settings); setRaw({}); toast(t.saved) },
    onError: (e) => toastError(T, e),
  })
  const patch = (p: Partial<typeof draft>) => setDraft((v) => ({ ...v, ...p }))
  const invalid = (Object.keys(EDGE_CACHE_LIMITS) as EdgeCacheNumberKey[]).filter((k) => edgeCacheOutOfRange(k, draft[k]))
  const number = (key: EdgeCacheNumberKey, label: string) => {
    const [min, max] = EDGE_CACHE_LIMITS[key], bad = invalid.includes(key)
    return (
      <Field key={key} label={label} htmlFor={`edge-cache-${key}`} error={bad ? t.range(min, max) : undefined}>
        <Input
          id={`edge-cache-${key}`}
          type="number"
          inputMode="numeric"
          min={min}
          max={max}
          step={1}
          aria-invalid={bad || undefined}
          value={raw[key] ?? String(draft[key])}
          onChange={(e) => {
            const s = e.target.value
            setRaw((r) => ({ ...r, [key]: s }))
            patch({ [key]: s.trim() === '' ? NaN : Number(s) })
          }}
        />
      </Field>
    )
  }
  return (
    <div className="flex flex-col gap-5">
      <form
        noValidate
        onSubmit={(e) => {
          e.preventDefault()
          if (invalid.length) {
            toast(t.fixErrors, 'info')
            document.getElementById(`edge-cache-${invalid[0]}`)?.focus()
            return
          }
          save.mutate()
        }}
      >
        <Card>
          <CardHeader className={SEC_HEAD} description={t.description} />
          <CardBody className={`${SEC_BODY} flex flex-col gap-5`}>
            <SwitchRow id="edge-cache-enabled" label={t.enable} checked={draft.enabled} onChange={(enabled) => patch({ enabled })} />
            <div className="grid gap-4 sm:grid-cols-3">
              {number('memory_mb', t.memory)}
              {number('disk_mb', t.disk)}
              {number('max_object_mb', t.maxObject)}
            </div>
          </CardBody>
          <CardFooter className={cn(SEC_FOOT, 'justify-end')}>
            <Button type="submit" variant="primary" loading={save.isPending}>{t.save}</Button>
          </CardFooter>
        </Card>
      </form>
      <Card className="border-t border-border-light pt-6">
        <CardHeader className={SEC_HEAD} title={t.nodesTitle} />
        <CardBody className={SEC_BODY}>
          {view.nodes.length === 0 ? (
            <p className="font-desc text-sm text-description">{t.noNodes}</p>
          ) : (
            <ul className="divide-y divide-border-light border-t border-border-light" data-testid="edge-cache-nodes">
              {view.nodes.map((n) => {
                const rate = hitRate(n)
                return (
                  <li key={n.node} className="py-3.5 last:pb-0">
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <span className="break-words text-sm font-medium text-title" title={n.node}>{n.name || n.node}</span>
                      <Badge tone={!n.enabled ? 'neutral' : rate === null ? 'neutral' : 'ok'}>
                        {!n.enabled ? t.disabledOnNode : rate === null ? t.noTraffic : `${t.hitRate} ${rate}%`}
                      </Badge>
                    </div>
                    <p className="mt-1.5 flex flex-wrap gap-x-4 gap-y-0.5 font-desc text-sm tabular-nums text-description">
                      <span>{n.hits} {t.hits}</span>
                      <span>{n.misses} {t.misses}</span>
                      <span>{n.stale + n.revalidated} {t.stale}</span>
                      <span>{n.bypass} {t.bypass}</span>
                      <span>{t.memoryUsed} {formatBytes(n.memory_bytes)}</span>
                      <span>{t.diskUsed} {formatBytes(n.disk_bytes)}</span>
                      <span>{n.entries} {t.entries}</span>
                      <span>{n.evictions} {t.evictions}</span>
                    </p>
                  </li>
                )
              })}
            </ul>
          )}
        </CardBody>
      </Card>
    </div>
  )
}

export function ServiceEdgeCacheSettings({ org, service }: { org: string; service: string }) {
  const q = useQuery({ queryKey: ['service-edge-cache', org, service], queryFn: () => edgeCacheAPI.service(org, service), refetchInterval: 10000 })
  if (q.isPending) return <SettingsSkeleton />
  if (q.isError) return <ErrorState error={q.error} onRetry={() => q.refetch()} />
  return <ServiceForm org={org} service={service} view={q.data} />
}

function ServiceForm({ org, service, view }: { org: string; service: string; view: ServiceEdgeCacheView }) {
  const t = useEdgeCacheText(), T = useT(), qc = useQueryClient(), writable = can(useOrgRole(org), 'member')
  const [prefix, setPrefix] = React.useState('')
  const key = ['service-edge-cache', org, service]
  const toggle = useMutation({
    mutationFn: (on: boolean) => edgeCacheAPI.putService(org, service, { off: !on }),
    onSuccess: (v) => { qc.setQueryData(key, v); toast(t.saved) },
    onError: (e) => toastError(T, e),
  })
  const purge = useMutation({
    mutationFn: () => edgeCacheAPI.purge(org, service, prefix.trim()),
    onSuccess: (r) => toast(t.purged(r.hosts)),
    onError: (e) => toastError(T, e),
  })
  const prefixOk = validPurgePrefix(prefix.trim())
  return (
    <SettingsCard
      icon={<HardDrive />}
      title={t.service}
      description={t.serviceHint}
      footer={
        <>
          <p className="font-desc text-sm text-description">{t.purgeHint}</p>
          <Button type="button" className="shrink-0" disabled={!writable || !prefixOk} loading={purge.isPending} onClick={() => purge.mutate()}>
            {t.purge}
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-4">
        <div className="rounded-lg bg-fill-weak px-3.5 py-3">
          <SwitchRow
            id="edge-cache-service"
            label={t.serviceOn}
            checked={!view.settings.off}
            disabled={!writable || toggle.isPending}
            onChange={(on) => toggle.mutate(on)}
          />
        </div>
        {!view.platform_enabled && <Callout>{t.platformOff}</Callout>}
        <Field label={t.prefix} htmlFor="edge-cache-prefix" hint={t.prefixHint} error={prefixOk ? undefined : t.invalidPrefix}>
          <Input id="edge-cache-prefix" className="font-mono sm:max-w-80" placeholder="/img/" value={prefix} aria-invalid={!prefixOk || undefined} onChange={(e) => setPrefix(e.target.value)} disabled={!writable} />
        </Field>
      </div>
    </SettingsCard>
  )
}

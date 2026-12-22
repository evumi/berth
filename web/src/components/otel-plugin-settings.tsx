import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Activity, HardDrive, Server } from 'lucide-react'
import { relTime, useLang, useT } from '@/i18n'
import { useOTelText } from '@/i18n/otel'
import { otelAPI, type OTelPlatformSettings, type OTelPlatformView } from '@/lib/otel'
import { q as queries, qk } from '@/lib/queries'
import { cn, fmtBytes } from '@/lib/utils'
import { ErrorState, Mono, Segmented } from './common'
import { stateTone } from './moe-settings'
import { SEC_BODY, SEC_FOOT, SEC_HEAD, SwitchRow } from './project-settings'
import { SettingsSkeleton } from './settings-skeleton'
import { toastError } from './toast-error'
import { Badge, Chip } from './ui/badge'
import { Button } from './ui/button'
import { Card, CardBody, CardFooter, CardHeader } from './ui/card'
import { toast } from './ui/feedback'
import { Field, Input } from './ui/input'

const LIMITS = {
  cpu_limit: [1, 16],
  memory_limit_mb: [64, 4096],
  retention_days: [1, 90],
  warm_retention_days: [30, 1095],
  max_storage_mb_per_org: [32, 102400],
  grpc_port: [0, 65535],
} as const

type NumberKey = keyof typeof LIMITS

function outOfRange(key: NumberKey, v: number): boolean {
  if (!Number.isInteger(v)) return true
  if (key === 'grpc_port') return !(v === 0 || (v >= 1 && v <= 65535))
  const [min, max] = LIMITS[key]
  return v < min || v > max
}

export function PlatformOTelSettings() {
  const q = useQuery({
    queryKey: qk.otelPlatform,
    queryFn: otelAPI.platform,
    refetchInterval: 10_000,
  })
  if (q.isPending) return <SettingsSkeleton />
  if (q.isError) return <ErrorState error={q.error} onRetry={() => q.refetch()} />
  return <PlatformForm view={q.data} />
}

function PlatformForm({ view }: { view: OTelPlatformView }) {
  const T = useT()
  const lang = useLang()
  const ot = useOTelText()
  const t = ot.platform
  const states = T.extensions.moe.state
  const qc = useQueryClient()
  const nodes = useQuery(queries.nodes())

  const [draft, setDraft] = React.useState<OTelPlatformSettings>(() => ({
    ...view.settings,
    warm_retention_days: view.settings.warm_retention_days ?? 365,
    grpc_port: view.settings.grpc_port ?? 0,
  }))
  const [raw, setRaw] = React.useState<Partial<Record<NumberKey, string>>>({})
  const previous = React.useRef(view.settings)

  // Adopt refreshed server state only when the user has no unsaved edits.
  React.useEffect(() => {
    if (view.settings === previous.current) return
    const prevNorm = {
      ...previous.current,
      warm_retention_days: previous.current.warm_retention_days ?? 365,
      grpc_port: previous.current.grpc_port ?? 0,
    }
    if (JSON.stringify(draft) === JSON.stringify(prevNorm)) {
      setDraft({
        ...view.settings,
        warm_retention_days: view.settings.warm_retention_days ?? 365,
        grpc_port: view.settings.grpc_port ?? 0,
      })
      setRaw({})
    }
    previous.current = view.settings
  }, [view.settings, draft])

  const save = useMutation({
    mutationFn: () => otelAPI.putPlatform(draft),
    onSuccess: (v) => {
      qc.setQueryData(qk.otelPlatform, v)
      void qc.invalidateQueries({ queryKey: qk.me })
      void qc.invalidateQueries({ queryKey: qk.platformTelemetry })
      setDraft({
        ...v.settings,
        warm_retention_days: v.settings.warm_retention_days ?? 365,
        grpc_port: v.settings.grpc_port ?? 0,
      })
      setRaw({})
      toast(t.saved)
    },
    onError: (e) => toastError(T, e),
  })

  const patch = (p: Partial<OTelPlatformSettings>) => setDraft((v) => ({ ...v, ...p }))
  const invalid = (Object.keys(LIMITS) as NumberKey[]).filter((k) => outOfRange(k, draft[k] ?? 0))

  const numberField = (key: NumberKey, label: string, hint?: string) => {
    const [min, max] = LIMITS[key]
    const bad = invalid.includes(key)
    return (
      <Field key={key} label={label} hint={hint} htmlFor={`otel-${key}`} error={bad ? t.range(min, max) : undefined}>
        <Input
          id={`otel-${key}`}
          type="number"
          inputMode="numeric"
          min={min}
          max={max}
          step={1}
          aria-invalid={bad || undefined}
          value={raw[key] ?? String(draft[key] ?? 0)}
          onChange={(e) => {
            const s = e.target.value
            setRaw((r) => ({ ...r, [key]: s }))
            patch({ [key]: s.trim() === '' ? NaN : Number(s) })
          }}
        />
      </Field>
    )
  }

  const [tab, setTab] = React.useState<'overview' | 'settings'>(view.settings.enabled ? 'overview' : 'settings')
  const orgStorage = view.org_storage ?? []
  const nodeItems = view.nodes ?? []

  return (
    <div className="flex flex-col gap-5" data-testid="platform-otel">
      <Segmented
        aria-label={t.views.label}
        value={tab}
        onChange={setTab}
        className="self-start"
        options={[
          { value: 'overview', label: t.views.overview },
          { value: 'settings', label: t.views.settings },
        ]}
      />

      {tab === 'overview' && (
        <>
          <Card>
            <CardHeader className={SEC_HEAD} icon={<HardDrive />} title={t.orgStorageTitle} description={t.orgStorageHint} />
            <CardBody className={SEC_BODY}>
              {orgStorage.length === 0 ? (
                <p className="font-desc text-sm text-description">{t.orgStorageEmpty}</p>
              ) : (
                <ul className="divide-y divide-border-light" data-testid="otel-org-storage-list">
                  {orgStorage.map((org) => {
                    const max = Math.max(1, org.max_bytes)
                    const pct = Math.min(100, Math.round((org.total_bytes / max) * 1000) / 10)
                    return (
                      <li key={org.org_id} className="flex flex-col gap-2 py-3.5 first:pt-0 last:pb-0">
                        <div className="flex flex-wrap items-baseline justify-between gap-2">
                          <div className="flex min-w-0 flex-wrap items-center gap-2">
                            <Mono className="text-sm font-medium text-title">{org.org_slug}</Mono>
                            <Chip>{t.traceCount(org.trace_count)}</Chip>
                            {org.oldest_trace_at && (
                              <span className="font-desc text-xs text-helper">
                                {t.oldestTrace(relTime(lang, org.oldest_trace_at))}
                              </span>
                            )}
                          </div>
                          <span className="font-desc text-sm tabular-nums text-subtitle">
                            {fmtBytes(org.total_bytes)} / {fmtBytes(org.max_bytes)}
                            <span className="ml-2 text-xs text-description">({org.retention_days}d)</span>
                          </span>
                        </div>
                        <div
                          className="h-1.5 overflow-hidden rounded-full bg-fill"
                          role="progressbar"
                          aria-label={`${org.org_slug} ${t.totalUsage}`}
                          aria-valuemin={0}
                          aria-valuemax={100}
                          aria-valuenow={pct}
                        >
                          <div
                            className={cn(
                              'h-full rounded-full transition-[width]',
                              pct >= 90 ? 'bg-danger' : pct >= 75 ? 'bg-warning' : 'bg-primary',
                            )}
                            style={{ width: `${Math.max(pct, org.total_bytes > 0 ? 1 : 0)}%` }}
                          />
                        </div>
                        <p className="flex flex-wrap gap-x-4 font-desc text-xs text-description">
                          <span>
                            {t.tracesDb}: {fmtBytes(org.traces_bytes)}
                          </span>
                          <span>
                            {t.metricsDb}: {fmtBytes(org.metrics_bytes)}
                          </span>
                          {(org.warm_bytes ?? 0) > 0 && (
                            <span>
                              {t.warmDb}: {fmtBytes(org.warm_bytes ?? 0)} ({org.warm_retention_days ?? 365}d)
                            </span>
                          )}
                          <span className="font-mono text-helper">otel/{org.org_slug}/</span>
                        </p>
                      </li>
                    )
                  })}
                </ul>
              )}
            </CardBody>
          </Card>

          <Card>
            <CardHeader className={SEC_HEAD} icon={<Server />} title={t.nodesTitle} />
            <CardBody className={SEC_BODY}>
              {nodeItems.length === 0 ? (
                <p className="font-desc text-sm text-description">{t.noNodes}</p>
              ) : (
                <ul className="divide-y divide-border-light" data-testid="otel-nodes-list">
                  {nodeItems.map((n) => (
                    <li key={n.node} className="py-4 first:pt-0 last:pb-0">
                      <div className="flex flex-wrap items-center justify-between gap-2">
                        <span className="break-words text-sm font-medium text-title" title={n.node}>
                          {nodes.data?.items.find((node) => node.id === n.node)?.name || n.node}
                        </span>
                        <span className="flex flex-wrap items-center gap-2">
                          <Badge tone={stateTone(n.state)}>{states[n.state as keyof typeof states] ?? n.state}</Badge>
                          {n.isolated && <Chip>{t.isolated}</Chip>}
                          {n.edge_tracing && <Chip>{t.edgeTracing}</Chip>}
                          {!!n.grpc_port && <Chip mono>gRPC :{n.grpc_port}</Chip>}
                          {n.version && <span className="font-mono text-xs text-description">{n.version}</span>}
                        </span>
                      </div>
                      {n.error && <p className="mt-1 font-desc text-sm text-danger-fg">{n.error}</p>}
                      <p className="mt-2 flex flex-wrap gap-x-4 gap-y-1 font-desc text-sm tabular-nums text-description">
                        <span>{t.memoryUsed((n.rss_bytes / 1048576).toFixed(1))}</span>
                        <span>{t.nodeCounts(n)}</span>
                      </p>
                    </li>
                  ))}
                </ul>
              )}
            </CardBody>
          </Card>
        </>
      )}

      {tab === 'settings' && (
        <form
          noValidate
          onSubmit={(e) => {
            e.preventDefault()
            if (invalid.length) {
              toast(t.fixErrors, 'info')
              document.getElementById(`otel-${invalid[0]}`)?.focus()
              return
            }
            save.mutate()
          }}
        >
          <Card>
            <CardHeader className={SEC_HEAD} icon={<Activity />} title={t.title} description={t.description} />
            <CardBody className={`${SEC_BODY} flex flex-col gap-5`}>
              <SwitchRow
                id="otel-platform-enabled"
                label={t.enable}
                hint={t.enableHint}
                checked={draft.enabled}
                onChange={(enabled) => patch({ enabled })}
              />
              <div className="grid gap-4 sm:grid-cols-2">
                {numberField('cpu_limit', t.cpuLimit)}
                {numberField('memory_limit_mb', t.memoryLimit)}
                {numberField('retention_days', t.retentionDays, t.retentionHint)}
                {numberField('warm_retention_days', t.warmRetentionDays, t.warmRetentionHint)}
                {numberField('max_storage_mb_per_org', t.maxStorage, t.maxStorageHint)}
                {numberField('grpc_port', t.grpcPort, t.grpcPortHint)}
              </div>
            </CardBody>
            <CardFooter className={SEC_FOOT}>
              <span />
              <Button type="submit" variant="primary" loading={save.isPending}>
                {T.common.save}
              </Button>
            </CardFooter>
          </Card>
        </form>
      )}
    </div>
  )
}

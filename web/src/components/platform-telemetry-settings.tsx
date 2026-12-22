import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Archive, Cpu, Database, Download, HardDrive, Layers } from 'lucide-react'
import { api } from '@/lib/api'
import { qk } from '@/lib/queries'
import type {
  ColdArchiveEncryption,
  ColdArchiveMode,
  ColdArchiveOverflowPolicy,
  TelemetryDuckDBConfig,
  TelemetryPlatformSettings,
  TelemetryPlatformView,
  TelemetryRawIngestConfig,
} from '@/lib/types'
import { fmtBytes } from '@/lib/utils'
import { useT } from '@/i18n'
import { useTelemetryText } from '@/i18n/telemetry'
import { ErrorState, Mono } from './common'
import { SEC_BODY, SEC_FOOT, SEC_HEAD, SwitchRow } from './project-settings'
import { SettingsSkeleton } from './settings-skeleton'
import { toastError } from './toast-error'
import { Badge, Chip } from './ui/badge'
import { Button } from './ui/button'
import { Card, CardBody, CardFooter, CardHeader } from './ui/card'
import { Callout, toast } from './ui/feedback'
import { Field, Input, NativeSelect } from './ui/input'

// Bounds mirror internal/core/telemetry.go so invalid edits are flagged before round-trip.
const LIMITS = {
  edge_hot_days: [7, 90],
  edge_warm_days: [30, 1095],
  metrics_1h_days: [7, 90],
  metrics_warm_days: [30, 1095],
  otel_warm_days: [30, 1095],
  waf_warm_days: [30, 1095],
  warm_max_mb_per_org: [64, 102400],
  cold_retention_days: [90, 1095],
  cold_max_local_mb: [64, 102400],
  raw_flush_interval: [5, 300],
  raw_flush_max_rows: [1000, 250000],
  raw_max_buffer_mb: [16, 1024],
  compaction_min_parts: [2, 200],
  compaction_target_mb: [16, 512],
  duck_memory_mb: [128, 16384],
  duck_threads: [1, 32],
  duck_timeout_sec: [5, 300],
  duck_max_scan_mb: [64, 65536],
} as const

type LimitKey = keyof typeof LIMITS

const DEFAULT_RAW_INGEST: TelemetryRawIngestConfig = {
  enabled: false,
  flush_interval_seconds: 20,
  flush_max_rows: 32768,
  max_buffer_mb_per_node: 64,
  compaction_enabled: true,
  compaction_min_parts: 8,
  compaction_target_mb: 128,
}

const DEFAULT_DUCKDB: TelemetryDuckDBConfig = {
  enabled: false,
  memory_limit_mb: 1024,
  threads: 2,
  timeout_seconds: 30,
  max_scan_mb: 4096,
}

const S3_BUCKET_RE = /^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$/
const BAD_REGION_RE = /[/\\\r\n\0?#\s'"]/
const BAD_PREFIX_RE = /[\\\r\n\0?#\s'"]/

function validRegion(raw: string): boolean {
  return !BAD_REGION_RE.test(raw)
}

function validPrefix(raw: string): boolean {
  return !raw.includes('..') && !BAD_PREFIX_RE.test(raw)
}

function outOfRange(key: LimitKey, v: number): boolean {
  if (!Number.isInteger(v)) return true
  const [min, max] = LIMITS[key]
  return v < min || v > max
}

function validHttpsOrigin(raw: string): boolean {
  try {
    const u = new URL(raw)
    return (
      u.protocol === 'https:' &&
      Boolean(u.host) &&
      !u.username &&
      !u.password &&
      !u.search &&
      !u.hash &&
      (u.pathname === '' || u.pathname === '/')
    )
  } catch {
    return false
  }
}

type NormalizedSettings = TelemetryPlatformSettings & {
  edge_hll_precision: number
  raw_ingest: TelemetryRawIngestConfig
  duckdb_query: TelemetryDuckDBConfig
}

function normalizeSettings(s: TelemetryPlatformSettings): NormalizedSettings {
  return {
    ...s,
    edge_hll_precision: s.edge_hll_precision === 12 || s.edge_hll_precision === 14 ? s.edge_hll_precision : 10,
    cold_archive: {
      ...s.cold_archive,
      datasets: s.cold_archive.datasets ?? [],
      s3: {
        endpoint: s.cold_archive.s3?.endpoint ?? '',
        region: s.cold_archive.s3?.region ?? '',
        bucket: s.cold_archive.s3?.bucket ?? '',
        prefix: s.cold_archive.s3?.prefix ?? '',
        force_path_style: Boolean(s.cold_archive.s3?.force_path_style),
        credentials_configured: s.cold_archive.s3?.credentials_configured,
        access_key_last4: s.cold_archive.s3?.access_key_last4,
      },
    },
    raw_ingest: {
      ...DEFAULT_RAW_INGEST,
      ...(s.raw_ingest ?? {}),
    },
    duckdb_query: {
      ...DEFAULT_DUCKDB,
      ...(s.duckdb_query ?? {}),
    },
  }
}

export function PlatformTelemetrySettingsSection() {
  const query = useQuery({
    queryKey: qk.platformTelemetry,
    queryFn: api.platformTelemetry,
    refetchInterval: 30_000,
  })
  if (query.isPending) return <SettingsSkeleton />
  if (query.isError) return <ErrorState error={query.error} onRetry={() => query.refetch()} />
  return <TelemetrySettingsForm view={query.data} />
}

function TelemetrySettingsForm({ view }: { view: TelemetryPlatformView }) {
  const T = useT()
  const t = useTelemetryText()
  const qc = useQueryClient()

  const normalizedView = React.useMemo(() => normalizeSettings(view.settings), [view.settings])
  const [draft, setDraft] = React.useState<NormalizedSettings>(normalizedView)
  const [raw, setRaw] = React.useState<Partial<Record<LimitKey, string>>>({})
  const [accessKey, setAccessKey] = React.useState('')
  const [secretKey, setSecretKey] = React.useState('')
  const [clearCreds, setClearCreds] = React.useState(false)
  const [submitted, setSubmitted] = React.useState(false)
  const savedRef = React.useRef(JSON.stringify(normalizedView))

  const isDirty =
    JSON.stringify(draft) !== savedRef.current ||
    accessKey !== '' ||
    secretKey !== '' ||
    clearCreds

  React.useEffect(() => {
    const nextSnap = JSON.stringify(normalizedView)
    if (nextSnap === savedRef.current) return
    if (!isDirty) {
      setDraft(normalizedView)
      setRaw({})
      setSubmitted(false)
    }
    savedRef.current = nextSnap
  }, [normalizedView, isDirty])

  const patch = (p: Partial<NormalizedSettings>) => setDraft((cur) => ({ ...cur, ...p }))
  const patchCold = (p: Partial<NormalizedSettings['cold_archive']>) =>
    setDraft((cur) => ({ ...cur, cold_archive: { ...cur.cold_archive, ...p } }))
  const patchS3 = (p: Partial<NormalizedSettings['cold_archive']['s3']>) =>
    setDraft((cur) => ({
      ...cur,
      cold_archive: { ...cur.cold_archive, s3: { ...cur.cold_archive.s3, ...p } },
    }))
  const patchRaw = (p: Partial<TelemetryRawIngestConfig>) =>
    setDraft((cur) => {
      const nextRaw = { ...cur.raw_ingest, ...p }
      if (p.enabled && !cur.cold_archive.datasets.includes('edge-events')) {
        return {
          ...cur,
          raw_ingest: nextRaw,
          cold_archive: {
            ...cur.cold_archive,
            datasets: [...cur.cold_archive.datasets, 'edge-events'],
          },
        }
      }
      return { ...cur, raw_ingest: nextRaw }
    })
  const patchDuck = (p: Partial<TelemetryDuckDBConfig>) =>
    setDraft((cur) => ({ ...cur, duckdb_query: { ...cur.duckdb_query, ...p } }))

  const valueOf = (key: LimitKey): number => {
    switch (key) {
      case 'cold_retention_days':
        return draft.cold_archive.retention_days
      case 'cold_max_local_mb':
        return draft.cold_archive.max_local_mb_per_org
      case 'raw_flush_interval':
        return draft.raw_ingest.flush_interval_seconds
      case 'raw_flush_max_rows':
        return draft.raw_ingest.flush_max_rows
      case 'raw_max_buffer_mb':
        return draft.raw_ingest.max_buffer_mb_per_node
      case 'compaction_min_parts':
        return draft.raw_ingest.compaction_min_parts
      case 'compaction_target_mb':
        return draft.raw_ingest.compaction_target_mb
      case 'duck_memory_mb':
        return draft.duckdb_query.memory_limit_mb
      case 'duck_threads':
        return draft.duckdb_query.threads
      case 'duck_timeout_sec':
        return draft.duckdb_query.timeout_seconds
      case 'duck_max_scan_mb':
        return draft.duckdb_query.max_scan_mb
      default:
        return draft[key]
    }
  }
  const setValueOf = (key: LimitKey, n: number) => {
    switch (key) {
      case 'cold_retention_days':
        patchCold({ retention_days: n })
        return
      case 'cold_max_local_mb':
        patchCold({ max_local_mb_per_org: n })
        return
      case 'raw_flush_interval':
        patchRaw({ flush_interval_seconds: n })
        return
      case 'raw_flush_max_rows':
        patchRaw({ flush_max_rows: n })
        return
      case 'raw_max_buffer_mb':
        patchRaw({ max_buffer_mb_per_node: n })
        return
      case 'compaction_min_parts':
        patchRaw({ compaction_min_parts: n })
        return
      case 'compaction_target_mb':
        patchRaw({ compaction_target_mb: n })
        return
      case 'duck_memory_mb':
        patchDuck({ memory_limit_mb: n })
        return
      case 'duck_threads':
        patchDuck({ threads: n })
        return
      case 'duck_timeout_sec':
        patchDuck({ timeout_seconds: n })
        return
      case 'duck_max_scan_mb':
        patchDuck({ max_scan_mb: n })
        return
      default:
        patch({ [key]: n })
    }
  }

  const datasets = draft.cold_archive.datasets ?? []
  const coldEnabled = draft.cold_archive.mode !== 'off'
  const coldUsesS3 = draft.cold_archive.mode === 's3' || draft.cold_archive.mode === 's3_only'
  const trimmedEndpoint = draft.cold_archive.s3.endpoint.trim()
  const trimmedBucket = draft.cold_archive.s3.bucket.trim()
  const trimmedRegion = draft.cold_archive.s3.region.trim()
  const trimmedPrefix = draft.cold_archive.s3.prefix.trim()
  const savedEndpoint = normalizedView.cold_archive.s3.endpoint.trim().replace(/\/+$/, '')
  const nextEndpoint = trimmedEndpoint.replace(/\/+$/, '')
  const endpointChanged = nextEndpoint !== '' && nextEndpoint.toLowerCase() !== savedEndpoint.toLowerCase()
  const savedBucket = normalizedView.cold_archive.s3.bucket.trim()
  const bucketChanged = trimmedBucket !== '' && trimmedBucket.toLowerCase() !== savedBucket.toLowerCase()
  const targetChanged = endpointChanged || bucketChanged
  const akTrim = accessKey.trim()
  const skTrim = secretKey.trim()

  const invalid = (Object.keys(LIMITS) as LimitKey[]).filter((k) => outOfRange(k, valueOf(k)))
  const edgeWarmTooShort =
    !invalid.includes('edge_hot_days') &&
    !invalid.includes('edge_warm_days') &&
    draft.edge_warm_days < draft.edge_hot_days
  const datasetsMissing = coldEnabled && datasets.length === 0
  const endpointBad = coldUsesS3 && !validHttpsOrigin(trimmedEndpoint)
  const bucketBad = coldUsesS3 && !S3_BUCKET_RE.test(trimmedBucket)
  const regionBad = coldUsesS3 && trimmedRegion !== '' && !validRegion(trimmedRegion)
  const prefixBad = coldUsesS3 && trimmedPrefix !== '' && !validPrefix(trimmedPrefix)
  const credsHalfEntered = coldUsesS3 && (akTrim !== '') !== (skTrim !== '')
  const hasSavedCredsForTarget =
    Boolean(draft.cold_archive.s3.credentials_configured) && !clearCreds && !targetChanged
  const credsMissingForS3 = coldUsesS3 && !hasSavedCredsForTarget && (!akTrim || !skTrim)
  const credsError = credsHalfEntered
    ? t.s3CredsPairRequired
    : credsMissingForS3
      ? t.s3CredsRequiredForMode
      : undefined

  const firstErrorTarget = (): string | null => {
    if (invalid.length > 0) return `telemetry-${invalid[0]}`
    if (edgeWarmTooShort) return 'telemetry-edge_warm_days'
    if (datasetsMissing) return 'telemetry-ds-otel'
    if (endpointBad) return 'telemetry-s3-endpoint'
    if (regionBad) return 'telemetry-s3-region'
    if (bucketBad) return 'telemetry-s3-bucket'
    if (prefixBad) return 'telemetry-s3-prefix'
    if (credsError) return !akTrim ? 'telemetry-s3-ak' : 'telemetry-s3-sk'
    return null
  }

  const save = useMutation({
    mutationFn: () =>
      api.putPlatformTelemetry({
        ...draft,
        ...(coldUsesS3 && (akTrim || skTrim) ? { s3_access_key: akTrim, s3_secret_key: skTrim } : {}),
        ...(clearCreds ? { clear_s3_credentials: true } : {}),
      }),
    onSuccess: (next) => {
      const norm = normalizeSettings(next.settings)
      savedRef.current = JSON.stringify(norm)
      qc.setQueryData(qk.platformTelemetry, next)
      void qc.invalidateQueries({ queryKey: qk.otelPlatform })
      setDraft(norm)
      setRaw({})
      setAccessKey('')
      setSecretKey('')
      setClearCreds(false)
      setSubmitted(false)
      toast(t.saved)
    },
    onError: (e) => toastError(T, e),
  })

  const installDuck = useMutation({
    mutationFn: () => api.installPlatformDuckDB(),
    onSuccess: (st) => {
      qc.setQueryData<TelemetryPlatformView | undefined>(qk.platformTelemetry, (cur) =>
        cur ? { ...cur, duckdb: st } : cur,
      )
      toast(t.duckInstallSuccess(st.version))
    },
    onError: (e) => toastError(T, e),
  })

  const numberField = (key: LimitKey, label: string, hint: string, extraError?: string) => {
    const [min, max] = LIMITS[key]
    const rangeBad = invalid.includes(key)
    const errText = rangeBad ? t.range(min, max) : extraError
    return (
      <Field key={key} label={label} hint={hint} htmlFor={`telemetry-${key}`} error={errText}>
        <Input
          id={`telemetry-${key}`}
          type="number"
          inputMode="numeric"
          min={min}
          max={max}
          step={1}
          disabled={save.isPending}
          aria-invalid={Boolean(errText) || undefined}
          value={raw[key] ?? String(valueOf(key))}
          onChange={(e) => {
            const s = e.target.value
            setRaw((r) => ({ ...r, [key]: s }))
            setValueOf(key, s.trim() === '' ? NaN : Number(s))
          }}
        />
      </Field>
    )
  }

  const toggleDataset = (ds: string, checked: boolean) => {
    const next = checked ? Array.from(new Set([...datasets, ds])) : datasets.filter((d) => d !== ds)
    patchCold({ datasets: next })
  }

  const orgUsage = view.org_storage ?? []
  const duckBin = view.duckdb
  const showCredsError = Boolean(credsError) && (submitted || credsHalfEntered)
  const showEndpointError = endpointBad && (submitted || trimmedEndpoint !== '')
  const showBucketError = bucketBad && (submitted || trimmedBucket !== '')
  const showRegionError = regionBad && (submitted || trimmedRegion !== '')
  const showPrefixError = prefixBad && (submitted || trimmedPrefix !== '')

  return (
    <div className="flex flex-col gap-5" data-testid="platform-telemetry">
      <Card>
        <CardHeader className={SEC_HEAD} icon={<HardDrive />} title={t.usageTitle} description={t.usageDesc} />
        <CardBody className={`${SEC_BODY} flex flex-col gap-4`}>
          <div className="flex flex-wrap items-center gap-3 text-xs">
            <Chip>
              {t.systemHot}: {fmtBytes(view.system_hot_bytes)}
            </Chip>
            <Chip>
              {t.systemWarm}: {fmtBytes(view.system_warm_bytes)}
            </Chip>
            <Badge tone={view.migrated_from_db ? 'ok' : 'progress'}>
              {t.backfillStatus}: {view.migrated_from_db ? t.migrated : t.pending}
            </Badge>
          </div>
          {orgUsage.length === 0 ? (
            <p className="font-desc text-sm text-description">{t.usageEmpty}</p>
          ) : (
            <div className="overflow-x-auto">
              <table className="w-full text-sm tabular-nums">
                <thead>
                  <tr className="border-b border-border-light text-left font-desc text-xs text-description">
                    <th className="pb-2 pr-4 font-normal">{t.colOrg}</th>
                    <th className="pb-2 pr-4 text-right font-normal">{t.colHot}</th>
                    <th className="pb-2 pr-4 text-right font-normal">{t.colWarm}</th>
                    <th className="pb-2 pr-4 text-right font-normal">{t.colOtelWarm}</th>
                    <th className="pb-2 pr-4 text-right font-normal">{t.colCold}</th>
                    <th className="pb-2 text-right font-normal">{t.colYears}</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-border-light">
                  {orgUsage.map((u) => (
                    <tr key={u.org_id}>
                      <td className="py-2.5 pr-4">
                        <Mono className="text-sm text-title">{u.org_slug}</Mono>
                      </td>
                      <td className="py-2.5 pr-4 text-right">{fmtBytes(u.hot_bytes)}</td>
                      <td className="py-2.5 pr-4 text-right">{fmtBytes(u.warm_bytes)}</td>
                      <td className="py-2.5 pr-4 text-right">{fmtBytes(u.otel_warm_bytes)}</td>
                      <td className="py-2.5 pr-4 text-right">
                        {u.cold_local_bytes > 0 && u.cold_remote_bytes > 0
                          ? `${t.coldLocal} ${fmtBytes(u.cold_local_bytes)} · ${t.coldS3} ${fmtBytes(u.cold_remote_bytes)}`
                          : u.cold_remote_bytes > 0
                            ? `${t.coldS3} ${fmtBytes(u.cold_remote_bytes)}`
                            : fmtBytes(u.cold_local_bytes)}
                      </td>
                      <td className="py-2.5 text-right font-mono text-xs text-description">
                        {u.warm_years?.length ? u.warm_years.join(', ') : '—'}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
          <Callout tone="info" title={t.backupLifecycleTitle}>
            {t.backupLifecycleBody}
          </Callout>
        </CardBody>
      </Card>

      <form
        noValidate
        onSubmit={(e) => {
          e.preventDefault()
          setSubmitted(true)
          const errTarget = firstErrorTarget()
          if (errTarget) {
            toast(t.fixErrors, 'info')
            document.getElementById(errTarget)?.focus()
            return
          }
          save.mutate()
        }}
        className="flex flex-col gap-5"
      >
        <Card>
          <CardHeader className={SEC_HEAD} icon={<Database />} title={t.warmSectionTitle} description={t.warmSectionDesc} />
          <CardBody className={`${SEC_BODY} grid gap-4 sm:grid-cols-2`}>
            {numberField('edge_hot_days', t.edgeHotDays, t.edgeHotHint)}
            {numberField(
              'edge_warm_days',
              t.edgeWarmDays,
              t.edgeWarmHint,
              edgeWarmTooShort ? t.edgeWarmLessThanHot : undefined,
            )}
            <Field label={t.edgeHllPrecision} hint={t.edgeHllHint} htmlFor="telemetry-edge-hll">
              <NativeSelect
                id="telemetry-edge-hll"
                disabled={save.isPending}
                value={String(draft.edge_hll_precision)}
                onChange={(e) => patch({ edge_hll_precision: Number(e.target.value) })}
              >
                {(['10', '12', '14'] as const).map((p) => (
                  <option key={p} value={p}>
                    {t.edgeHllOptions[p]}
                  </option>
                ))}
              </NativeSelect>
            </Field>
            {numberField('metrics_1h_days', t.metrics1hDays, t.metrics1hHint)}
            {numberField('metrics_warm_days', t.metricsWarmDays, t.metricsWarmHint)}
            {numberField('otel_warm_days', t.otelWarmDays, t.otelWarmHint)}
            {numberField('waf_warm_days', t.wafWarmDays, t.wafWarmHint)}
            {numberField('warm_max_mb_per_org', t.warmMaxMB, t.warmMaxMBHint)}
          </CardBody>
        </Card>

        <Card>
          <CardHeader className={SEC_HEAD} icon={<Archive />} title={t.coldSectionTitle} description={t.coldSectionDesc} />
          <CardBody className={`${SEC_BODY} flex flex-col gap-5`}>
            <div className="grid gap-4 sm:grid-cols-2">
              <Field label={t.coldMode} htmlFor="telemetry-cold-mode">
                <NativeSelect
                  id="telemetry-cold-mode"
                  disabled={save.isPending}
                  value={draft.cold_archive.mode}
                  onChange={(e) => {
                    const mode = e.target.value as ColdArchiveMode
                    if (mode === 's3' || mode === 's3_only') {
                      patchCold({ mode })
                      setClearCreds(false)
                    } else {
                      // Drop transient S3 credential inputs and unsaved S3 edits when hiding S3 fields.
                      patchCold({ mode, s3: { ...normalizedView.cold_archive.s3 } })
                      setAccessKey('')
                      setSecretKey('')
                    }
                  }}
                >
                  {(['off', 'local', 's3', 's3_only'] as const).map((mode) => (
                    <option key={mode} value={mode}>
                      {t.coldModes[mode]}
                    </option>
                  ))}
                </NativeSelect>
              </Field>
              <Field label={t.coldEncryption} htmlFor="telemetry-cold-enc">
                <NativeSelect
                  id="telemetry-cold-enc"
                  disabled={save.isPending}
                  value={draft.cold_archive.encryption}
                  onChange={(e) => patchCold({ encryption: e.target.value as ColdArchiveEncryption })}
                >
                  {(['encrypted', 'plaintext'] as const).map((enc) => (
                    <option key={enc} value={enc}>
                      {t.coldEncryptions[enc]}
                    </option>
                  ))}
                </NativeSelect>
              </Field>
              {numberField('cold_retention_days', t.coldRetentionDays, t.coldRetentionHint)}
              {numberField('cold_max_local_mb', t.coldMaxLocalMB, t.coldMaxLocalHint)}
              <Field label={t.coldOverflow} htmlFor="telemetry-cold-overflow">
                <NativeSelect
                  id="telemetry-cold-overflow"
                  disabled={save.isPending}
                  value={draft.cold_archive.overflow_policy}
                  onChange={(e) => patchCold({ overflow_policy: e.target.value as ColdArchiveOverflowPolicy })}
                >
                  {(['fifo_with_alert', 'pause_prune'] as const).map((pol) => (
                    <option key={pol} value={pol}>
                      {t.coldOverflows[pol]}
                    </option>
                  ))}
                </NativeSelect>
              </Field>
            </div>

            {draft.cold_archive.mode === 'local' && (
              <Callout tone="warn" title={t.coldLocalBackupWarnTitle}>
                {t.coldLocalBackupWarnBody}
              </Callout>
            )}

            {coldEnabled && (
              <div className="flex flex-col gap-3 border-t border-border-light pt-4">
                <span className="text-xs font-medium text-subtitle">{t.coldDatasets}</span>
                <SwitchRow
                  id="telemetry-ds-otel"
                  label={t.datasetOtelTraces}
                  disabled={save.isPending}
                  checked={datasets.includes('otel-traces')}
                  onChange={(on) => toggleDataset('otel-traces', on)}
                />
                <SwitchRow
                  id="telemetry-ds-waf"
                  label={t.datasetWafEvents}
                  disabled={save.isPending}
                  checked={datasets.includes('waf-events')}
                  onChange={(on) => toggleDataset('waf-events', on)}
                />
                <SwitchRow
                  id="telemetry-ds-edge"
                  label={t.datasetEdgeEvents}
                  disabled={save.isPending}
                  checked={datasets.includes('edge-events')}
                  onChange={(on) => toggleDataset('edge-events', on)}
                />
                {datasetsMissing && (
                  <p role="alert" className="font-desc text-xs text-danger-fg">
                    {t.coldDatasetsRequired}
                  </p>
                )}
              </div>
            )}

            {coldUsesS3 && (
              <div className="flex flex-col gap-4 border-t border-border-light pt-4">
                <div className="grid gap-4 sm:grid-cols-2">
                  <Field
                    label={t.s3Endpoint}
                    htmlFor="telemetry-s3-endpoint"
                    error={showEndpointError ? t.s3EndpointInvalid : undefined}
                  >
                    <Input
                      id="telemetry-s3-endpoint"
                      className="font-mono"
                      disabled={save.isPending}
                      aria-invalid={showEndpointError || undefined}
                      placeholder="https://<account>.r2.cloudflarestorage.com"
                      value={draft.cold_archive.s3.endpoint}
                      onChange={(e) => patchS3({ endpoint: e.target.value })}
                    />
                  </Field>
                  <Field
                    label={t.s3Region}
                    htmlFor="telemetry-s3-region"
                    error={showRegionError ? t.s3RegionInvalid : undefined}
                  >
                    <Input
                      id="telemetry-s3-region"
                      className="font-mono"
                      disabled={save.isPending}
                      aria-invalid={showRegionError || undefined}
                      placeholder="auto"
                      value={draft.cold_archive.s3.region}
                      onChange={(e) => patchS3({ region: e.target.value })}
                    />
                  </Field>
                  <Field
                    label={t.s3Bucket}
                    htmlFor="telemetry-s3-bucket"
                    error={showBucketError ? t.s3BucketInvalid : undefined}
                  >
                    <Input
                      id="telemetry-s3-bucket"
                      className="font-mono"
                      disabled={save.isPending}
                      aria-invalid={showBucketError || undefined}
                      placeholder="berth-telemetry-archive"
                      value={draft.cold_archive.s3.bucket}
                      onChange={(e) => patchS3({ bucket: e.target.value })}
                    />
                  </Field>
                  <Field
                    label={t.s3Prefix}
                    htmlFor="telemetry-s3-prefix"
                    error={showPrefixError ? t.s3PrefixInvalid : undefined}
                  >
                    <Input
                      id="telemetry-s3-prefix"
                      className="font-mono"
                      disabled={save.isPending}
                      aria-invalid={showPrefixError || undefined}
                      placeholder="berth-cold-archive"
                      value={draft.cold_archive.s3.prefix}
                      onChange={(e) => patchS3({ prefix: e.target.value })}
                    />
                  </Field>
                </div>
                <SwitchRow
                  id="telemetry-s3-path-style"
                  label={t.s3ForcePathStyle}
                  hint={t.s3ForcePathStyleHint}
                  disabled={save.isPending}
                  checked={draft.cold_archive.s3.force_path_style}
                  onChange={(force_path_style) => patchS3({ force_path_style })}
                />
                <p className="font-desc text-xs text-description">
                  {draft.cold_archive.s3.credentials_configured
                    ? targetChanged
                      ? t.s3CredsReenterHint
                      : t.s3CredsConfigured(draft.cold_archive.s3.access_key_last4 || '••••')
                    : t.s3CredsUnset}
                </p>
                <div className="grid gap-4 sm:grid-cols-2">
                  <Field
                    label={t.s3AccessKey}
                    htmlFor="telemetry-s3-ak"
                    error={showCredsError && !akTrim ? credsError : undefined}
                  >
                    <Input
                      id="telemetry-s3-ak"
                      type="password"
                      autoComplete="off"
                      disabled={save.isPending}
                      aria-invalid={(showCredsError && !akTrim) || undefined}
                      value={accessKey}
                      onChange={(e) => {
                        setAccessKey(e.target.value)
                        setClearCreds(false)
                      }}
                    />
                  </Field>
                  <Field
                    label={t.s3SecretKey}
                    htmlFor="telemetry-s3-sk"
                    error={showCredsError && Boolean(akTrim) && !skTrim ? credsError : undefined}
                  >
                    <Input
                      id="telemetry-s3-sk"
                      type="password"
                      autoComplete="off"
                      disabled={save.isPending}
                      aria-invalid={(showCredsError && !skTrim) || undefined}
                      value={secretKey}
                      onChange={(e) => {
                        setSecretKey(e.target.value)
                        setClearCreds(false)
                      }}
                    />
                  </Field>
                </div>
              </div>
            )}

            {draft.cold_archive.s3.credentials_configured && (
              <div className="border-t border-border-light pt-4">
                <SwitchRow
                  id="telemetry-s3-clear"
                  label={t.s3ClearCreds}
                  hint={coldUsesS3 ? t.s3ClearCredsDisabledHint : undefined}
                  disabled={save.isPending || coldUsesS3}
                  checked={clearCreds}
                  onChange={(on) => {
                    setClearCreds(on)
                    if (on) {
                      setAccessKey('')
                      setSecretKey('')
                    }
                  }}
                />
              </div>
            )}
          </CardBody>
        </Card>

        <Card data-testid="platform-telemetry-raw-ingest">
          <CardHeader className={SEC_HEAD} icon={<Layers />} title={t.rawIngestTitle} description={t.rawIngestDesc} />
          <CardBody className={`${SEC_BODY} flex flex-col gap-5`}>
            <SwitchRow
              id="telemetry-raw-enabled"
              label={t.rawIngestEnabled}
              hint={t.rawIngestEnabledHint}
              disabled={save.isPending}
              checked={draft.raw_ingest.enabled}
              onChange={(enabled) => patchRaw({ enabled })}
            />
            <div className="grid gap-4 sm:grid-cols-3">
              {numberField('raw_flush_interval', t.rawFlushInterval, t.rawFlushIntervalHint)}
              {numberField('raw_flush_max_rows', t.rawFlushMaxRows, t.rawFlushMaxRowsHint)}
              {numberField('raw_max_buffer_mb', t.rawBufferMB, t.rawBufferMBHint)}
            </div>
            <div className="border-t border-border-light pt-4">
              <SwitchRow
                id="telemetry-compact-enabled"
                label={t.compactionEnabled}
                hint={t.compactionEnabledHint}
                disabled={save.isPending}
                checked={draft.raw_ingest.compaction_enabled}
                onChange={(compaction_enabled) => patchRaw({ compaction_enabled })}
              />
            </div>
            <div className="grid gap-4 sm:grid-cols-2">
              {numberField('compaction_min_parts', t.compactionMinParts, t.compactionMinPartsHint)}
              {numberField('compaction_target_mb', t.compactionTargetMB, t.compactionTargetMBHint)}
            </div>
          </CardBody>
        </Card>

        <Card data-testid="platform-telemetry-duckdb">
          <CardHeader className={SEC_HEAD} icon={<Cpu />} title={t.duckTitle} description={t.duckDesc} />
          <CardBody className={`${SEC_BODY} flex flex-col gap-5`}>
            <SwitchRow
              id="telemetry-duck-enabled"
              label={t.duckEnabled}
              hint={t.duckEnabledHint}
              disabled={save.isPending}
              checked={draft.duckdb_query.enabled}
              onChange={(enabled) => patchDuck({ enabled })}
            />

            {duckBin && (
              <div className="flex flex-wrap items-center justify-between gap-3 rounded-lg border border-border-light bg-fill-weak/60 px-3.5 py-2.5">
                <div className="flex flex-wrap items-center gap-2 text-xs">
                  <span className="font-medium text-subtitle">{t.duckBinaryLabel}</span>
                  {duckBin.installed ? (
                    <Badge tone="ok">{t.duckInstalled(duckBin.version, duckBin.source || 'managed')}</Badge>
                  ) : duckBin.supported_platform ? (
                    <Badge tone="neutral">{t.duckNotInstalled(duckBin.version)}</Badge>
                  ) : (
                    <Badge tone="warn">{t.duckUnsupported(duckBin.platform)}</Badge>
                  )}
                  <Chip className="font-mono">{duckBin.platform}</Chip>
                  {duckBin.expected_sha256 && (
                    <Chip className="font-mono">sha256:{duckBin.expected_sha256.slice(0, 12)}…</Chip>
                  )}
                </div>
                {!duckBin.installed && duckBin.supported_platform && (
                  <Button
                    type="button"
                    size="sm"
                    variant="outline"
                    loading={installDuck.isPending}
                    onClick={() => installDuck.mutate()}
                  >
                    <Download className="size-3.5" />
                    {t.duckInstallBtn(duckBin.version)}
                  </Button>
                )}
              </div>
            )}

            <div className="grid gap-4 sm:grid-cols-2">
              {numberField('duck_memory_mb', t.duckMemMB, t.duckMemMBHint)}
              {numberField('duck_threads', t.duckThreads, t.duckThreadsHint)}
              {numberField('duck_timeout_sec', t.duckTimeoutSec, t.duckTimeoutSecHint)}
              {numberField('duck_max_scan_mb', t.duckMaxScanMB, t.duckMaxScanMBHint)}
            </div>

            <Callout tone="info" title={t.duckIdleCalloutTitle}>
              {t.duckIdleCalloutBody}
            </Callout>
          </CardBody>
          <CardFooter className={SEC_FOOT}>
            <span />
            <Button type="submit" variant="primary" loading={save.isPending}>
              {T.common.save}
            </Button>
          </CardFooter>
        </Card>
      </form>
    </div>
  )
}

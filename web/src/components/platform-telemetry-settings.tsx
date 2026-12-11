import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Archive, Database, HardDrive } from 'lucide-react'
import { api } from '@/lib/api'
import { qk } from '@/lib/queries'
import type {
  ColdArchiveEncryption,
  ColdArchiveMode,
  ColdArchiveOverflowPolicy,
  TelemetryPlatformSettings,
  TelemetryPlatformView,
} from '@/lib/types'
import { fmtBytes } from '@/lib/utils'
import { useT } from '@/i18n'
import { useTelemetryText } from '@/i18n/telemetry'
import { ErrorState, Mono } from './common'
import { SEC_BODY, SEC_FOOT, SEC_HEAD, SwitchRow } from './project-settings'
import { SettingsSkeleton } from './settings-skeleton'
import { toastError } from './shell'
import { Badge, Chip } from './ui/badge'
import { Button } from './ui/button'
import { Card, CardBody, CardFooter, CardHeader } from './ui/card'
import { toast } from './ui/feedback'
import { Field, Input, NativeSelect } from './ui/input'

const LIMITS = {
  edge_hot_days: [1, 90],
  edge_warm_days: [30, 1095],
  metrics_1h_days: [7, 90],
  metrics_warm_days: [30, 1095],
  otel_warm_days: [30, 1095],
  waf_warm_days: [30, 1095],
  warm_max_mb_per_org: [32, 102400],
  cold_retention_days: [30, 1095],
  cold_max_local_mb: [64, 102400],
} as const

type LimitKey = keyof typeof LIMITS

function outOfRange(key: LimitKey, v: number): boolean {
  if (!Number.isInteger(v)) return true
  const [min, max] = LIMITS[key]
  return v < min || v > max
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

  const [draft, setDraft] = React.useState<TelemetryPlatformSettings>(view.settings)
  const [raw, setRaw] = React.useState<Partial<Record<LimitKey, string>>>({})
  const [accessKey, setAccessKey] = React.useState('')
  const [secretKey, setSecretKey] = React.useState('')
  const [clearCreds, setClearCreds] = React.useState(false)
  const previous = React.useRef(view.settings)

  React.useEffect(() => {
    if (view.settings === previous.current) return
    if (JSON.stringify(draft) === JSON.stringify(previous.current) && !accessKey && !secretKey && !clearCreds) {
      setDraft(view.settings)
      setRaw({})
    }
    previous.current = view.settings
  }, [view.settings, draft, accessKey, secretKey, clearCreds])

  const patch = (p: Partial<TelemetryPlatformSettings>) => setDraft((cur) => ({ ...cur, ...p }))
  const patchCold = (p: Partial<TelemetryPlatformSettings['cold_archive']>) =>
    setDraft((cur) => ({ ...cur, cold_archive: { ...cur.cold_archive, ...p } }))
  const patchS3 = (p: Partial<TelemetryPlatformSettings['cold_archive']['s3']>) =>
    setDraft((cur) => ({
      ...cur,
      cold_archive: { ...cur.cold_archive, s3: { ...cur.cold_archive.s3, ...p } },
    }))

  const valueOf = (key: LimitKey): number => {
    if (key === 'cold_retention_days') return draft.cold_archive.retention_days
    if (key === 'cold_max_local_mb') return draft.cold_archive.max_local_mb_per_org
    return draft[key]
  }
  const setValueOf = (key: LimitKey, n: number) => {
    if (key === 'cold_retention_days') patchCold({ retention_days: n })
    else if (key === 'cold_max_local_mb') patchCold({ max_local_mb_per_org: n })
    else patch({ [key]: n })
  }

  const invalid = (Object.keys(LIMITS) as LimitKey[]).filter((k) => outOfRange(k, valueOf(k)))

  const save = useMutation({
    mutationFn: () =>
      api.putPlatformTelemetry({
        ...draft,
        ...(accessKey.trim() || secretKey.trim()
          ? { s3_access_key: accessKey.trim(), s3_secret_key: secretKey.trim() }
          : {}),
        ...(clearCreds ? { clear_s3_credentials: true } : {}),
      }),
    onSuccess: (next) => {
      qc.setQueryData(qk.platformTelemetry, next)
      setDraft(next.settings)
      setRaw({})
      setAccessKey('')
      setSecretKey('')
      setClearCreds(false)
      toast(t.saved)
    },
    onError: (e) => toastError(T, e),
  })

  const numberField = (key: LimitKey, label: string, hint: string) => {
    const [min, max] = LIMITS[key]
    const bad = invalid.includes(key)
    return (
      <Field key={key} label={label} hint={hint} htmlFor={`telemetry-${key}`} error={bad ? t.range(min, max) : undefined}>
        <Input
          id={`telemetry-${key}`}
          type="number"
          inputMode="numeric"
          min={min}
          max={max}
          step={1}
          aria-invalid={bad || undefined}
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

  const datasets = draft.cold_archive.datasets ?? []
  const toggleDataset = (ds: string, checked: boolean) => {
    const next = checked ? Array.from(new Set([...datasets, ds])) : datasets.filter((d) => d !== ds)
    patchCold({ datasets: next })
  }

  const coldUsesS3 = draft.cold_archive.mode === 's3' || draft.cold_archive.mode === 's3_only'
  const orgUsage = view.org_storage ?? []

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
                        {fmtBytes(u.cold_local_bytes + u.cold_remote_bytes)}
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
        </CardBody>
      </Card>

      <form
        noValidate
        onSubmit={(e) => {
          e.preventDefault()
          if (invalid.length) {
            toast(t.fixErrors, 'info')
            document.getElementById(`telemetry-${invalid[0]}`)?.focus()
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
            {numberField('edge_warm_days', t.edgeWarmDays, t.edgeWarmHint)}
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
                  value={draft.cold_archive.mode}
                  onChange={(e) => patchCold({ mode: e.target.value as ColdArchiveMode })}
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

            {draft.cold_archive.mode !== 'off' && (
              <div className="flex flex-col gap-3 border-t border-border-light pt-4">
                <span className="text-xs font-medium text-subtitle">{t.coldDatasets}</span>
                <SwitchRow
                  id="telemetry-ds-otel"
                  label={t.datasetOtelTraces}
                  checked={datasets.includes('otel-traces')}
                  onChange={(on) => toggleDataset('otel-traces', on)}
                />
                <SwitchRow
                  id="telemetry-ds-waf"
                  label={t.datasetWafEvents}
                  checked={datasets.includes('waf-events')}
                  onChange={(on) => toggleDataset('waf-events', on)}
                />
              </div>
            )}

            {coldUsesS3 && (
              <div className="flex flex-col gap-4 border-t border-border-light pt-4">
                <div className="grid gap-4 sm:grid-cols-2">
                  <Field label={t.s3Endpoint} htmlFor="telemetry-s3-endpoint">
                    <Input
                      id="telemetry-s3-endpoint"
                      className="font-mono"
                      placeholder="https://<account>.r2.cloudflarestorage.com"
                      value={draft.cold_archive.s3.endpoint}
                      onChange={(e) => patchS3({ endpoint: e.target.value })}
                    />
                  </Field>
                  <Field label={t.s3Region} htmlFor="telemetry-s3-region">
                    <Input
                      id="telemetry-s3-region"
                      className="font-mono"
                      placeholder="auto"
                      value={draft.cold_archive.s3.region}
                      onChange={(e) => patchS3({ region: e.target.value })}
                    />
                  </Field>
                  <Field label={t.s3Bucket} htmlFor="telemetry-s3-bucket">
                    <Input
                      id="telemetry-s3-bucket"
                      className="font-mono"
                      placeholder="berth-telemetry-archive"
                      value={draft.cold_archive.s3.bucket}
                      onChange={(e) => patchS3({ bucket: e.target.value })}
                    />
                  </Field>
                  <Field label={t.s3Prefix} htmlFor="telemetry-s3-prefix">
                    <Input
                      id="telemetry-s3-prefix"
                      className="font-mono"
                      placeholder="archive"
                      value={draft.cold_archive.s3.prefix}
                      onChange={(e) => patchS3({ prefix: e.target.value })}
                    />
                  </Field>
                </div>
                <SwitchRow
                  id="telemetry-s3-path-style"
                  label={t.s3ForcePathStyle}
                  hint={t.s3ForcePathStyleHint}
                  checked={draft.cold_archive.s3.force_path_style}
                  onChange={(force_path_style) => patchS3({ force_path_style })}
                />
                <p className="font-desc text-xs text-description">
                  {draft.cold_archive.s3.credentials_configured
                    ? t.s3CredsConfigured(draft.cold_archive.s3.access_key_last4 || '••••')
                    : t.s3CredsUnset}
                </p>
                <div className="grid gap-4 sm:grid-cols-2">
                  <Field label={t.s3AccessKey} htmlFor="telemetry-s3-ak">
                    <Input
                      id="telemetry-s3-ak"
                      type="password"
                      autoComplete="off"
                      value={accessKey}
                      onChange={(e) => {
                        setAccessKey(e.target.value)
                        setClearCreds(false)
                      }}
                    />
                  </Field>
                  <Field label={t.s3SecretKey} htmlFor="telemetry-s3-sk">
                    <Input
                      id="telemetry-s3-sk"
                      type="password"
                      autoComplete="off"
                      value={secretKey}
                      onChange={(e) => {
                        setSecretKey(e.target.value)
                        setClearCreds(false)
                      }}
                    />
                  </Field>
                </div>
                {draft.cold_archive.s3.credentials_configured && (
                  <SwitchRow
                    id="telemetry-s3-clear"
                    label={t.s3ClearCreds}
                    checked={clearCreds}
                    onChange={(on) => {
                      setClearCreds(on)
                      if (on) {
                        setAccessKey('')
                        setSecretKey('')
                      }
                    }}
                  />
                )}
              </div>
            )}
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

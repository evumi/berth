import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Activity, ArrowRight, Code2, EyeOff } from 'lucide-react'
import { relTime, useLang, useT } from '@/i18n'
import { useOTelText } from '@/i18n/otel'
import { api } from '@/lib/api'
import { ALL_OTEL_SIGNALS, otelAPI } from '@/lib/otel'
import { qk } from '@/lib/queries'
import type { Environment, OTelMode, OTelProtocol, OTelSignal, Service, ServiceOTel } from '@/lib/types'
import { cn } from '@/lib/utils'
import { ErrorState, Mono, Segmented } from './common'
import { OTelDataStatusBadge } from './otel-explorer'
import { SwitchRow } from './project-settings'
import { SettingsCard } from './settings-card'
import { can, toastError, useOrgRole } from './shell'
import { Badge } from './ui/badge'
import { Button } from './ui/button'
import { Skeleton, toast } from './ui/feedback'
import { Checkbox, Field, Input } from './ui/input'

interface FormState {
  mode: OTelMode
  serviceName: string
  protocol: OTelProtocol
  signals: OTelSignal[]
  samplerRatio: string
  slowThresholdMs: string
  storeNormalRatio: string
  includePreviews: boolean
  edgeTracing: boolean
  browserRum: boolean
  browserOrigins: string
  samplingScript: string
  alertScript: string
  errorGroupScript: string
}

function toForm(o: ServiceOTel | null | undefined): FormState {
  return {
    mode: o?.mode ?? 'auto',
    serviceName: o?.service_name ?? '',
    protocol: o?.protocol ?? 'http/protobuf',
    signals: o?.signals?.length ? [...o.signals] : ['traces', 'metrics', 'logs'],
    samplerRatio: o?.traces_sampler_ratio !== undefined ? String(o.traces_sampler_ratio) : '',
    slowThresholdMs: o?.slow_threshold_ms !== undefined ? String(o.slow_threshold_ms) : '500',
    storeNormalRatio: o?.store_normal_ratio !== undefined ? String(o.store_normal_ratio) : '',
    includePreviews: !!o?.include_previews,
    edgeTracing: !!o?.edge_tracing,
    browserRum: !!o?.browser_rum,
    browserOrigins: (o?.browser_allowed_origins ?? []).join('\n'),
    samplingScript: o?.sampling_script ?? '',
    alertScript: o?.alert_script ?? '',
    errorGroupScript: o?.error_group_script ?? '',
  }
}

function clampRatio(raw: string, fallback: number): number {
  const n = Number(raw)
  if (!Number.isFinite(n)) return fallback
  return Math.min(1, Math.max(0, n))
}

export function ServiceOTelSettings({
  org,
  svc,
  env,
  canWrite,
}: {
  org: string
  svc: Service
  env: Environment
  canWrite: boolean
}) {
  const T = useT()
  const lang = useLang()
  const ot = useOTelText()
  const t = ot.serviceSettings
  const qc = useQueryClient()
  const isOwner = can(useOrgRole(org), 'owner')

  const otelKey = JSON.stringify(svc.otel ?? null)
  const initial = React.useMemo(() => toForm(svc.otel), [otelKey])
  const [form, setForm] = React.useState<FormState>(() => initial)
  const prevRef = React.useRef({ id: svc.id, otelKey, form: initial })

  // Adopt refreshed server state only when switching services or when the user has no unsaved edits.
  React.useEffect(() => {
    const prev = prevRef.current
    if (prev.id !== svc.id) {
      setForm(initial)
      prevRef.current = { id: svc.id, otelKey, form: initial }
      return
    }
    if (prev.otelKey !== otelKey) {
      const isDirty = JSON.stringify(form) !== JSON.stringify(prev.form)
      if (!isDirty) setForm(initial)
      prevRef.current = { id: svc.id, otelKey, form: initial }
    }
  }, [svc.id, otelKey, initial, form])

  const set = (patch: Partial<FormState>) => setForm((f) => ({ ...f, ...patch }))
  const dirty = JSON.stringify(form) !== JSON.stringify(initial)

  const preview = useQuery({
    queryKey: qk.otelEnvPreview(org, svc.id, env.id),
    queryFn: () => otelAPI.serviceEnvPreview(org, svc.id, env.id),
  })

  const save = useMutation({
    mutationFn: (payload: ServiceOTel | null) => api.updateService(org, svc.id, { otel: payload }),
    onSuccess: (updated) => {
      const nextForm = toForm(updated.otel)
      prevRef.current = { id: updated.id, otelKey: JSON.stringify(updated.otel ?? null), form: nextForm }
      setForm(nextForm)
      qc.setQueryData(qk.service(org, svc.id), updated)
      void qc.invalidateQueries({ queryKey: qk.otelEnvPreview(org, svc.id, env.id) })
      void qc.invalidateQueries({ queryKey: ['org', org, 'project', svc.project_id, 'otel'] })
      toast(t.saved)
    },
    onError: (e) => toastError(T, e),
  })

  const submit = (e: React.FormEvent) => {
    e.preventDefault()
    const samplingTrim = form.samplingScript.trim()
    const alertTrim = form.alertScript.trim()
    const errorGroupTrim = form.errorGroupScript.trim()
    const payload: ServiceOTel = {
      mode: form.mode,
      service_name: form.serviceName.trim(),
      protocol: form.protocol,
      signals: form.signals.length ? form.signals : ['traces'],
      ...(form.samplerRatio.trim() !== '' ? { traces_sampler_ratio: clampRatio(form.samplerRatio, 1) } : {}),
      slow_threshold_ms: Math.max(10, Math.round(Number(form.slowThresholdMs) || 500)),
      ...(form.storeNormalRatio.trim() !== '' ? { store_normal_ratio: clampRatio(form.storeNormalRatio, 0.1) } : {}),
      include_previews: form.includePreviews,
      edge_tracing: form.edgeTracing,
      browser_rum: form.browserRum,
      browser_allowed_origins: form.browserOrigins.trim()
        ? form.browserOrigins
            .split(/[\n,]+/)
            .map((s) => s.trim())
            .filter(Boolean)
        : [],
      ...(samplingTrim !== (svc.otel?.sampling_script ?? '') ? { sampling_script: samplingTrim } : {}),
      ...(alertTrim !== (svc.otel?.alert_script ?? '') ? { alert_script: alertTrim } : {}),
      ...(errorGroupTrim !== (svc.otel?.error_group_script ?? '') ? { error_group_script: errorGroupTrim } : {}),
    }
    save.mutate(payload)
  }

  const toggleSignal = (sig: OTelSignal, checked: boolean) => {
    const next = checked ? Array.from(new Set([...form.signals, sig])) : form.signals.filter((x) => x !== sig)
    if (next.length > 0) set({ signals: next })
  }

  const ids = React.useId()

  return (
    <div className="flex flex-col gap-6" data-testid="service-otel-settings">
      <form onSubmit={submit}>
        <SettingsCard
          icon={<Activity />}
          title={t.title}
          description={t.description}
          footer={
            canWrite && (
              <>
                <div className="flex items-center gap-2">
                  {svc.otel && (
                    <Button
                      type="button"
                      size="sm"
                      variant="ghost"
                      disabled={save.isPending}
                      onClick={() => save.mutate(null)}
                    >
                      {t.reset}
                    </Button>
                  )}
                  {preview.data?.active && (
                    <Button size="sm" variant="outline" asChild>
                      <Link
                        to="/o/$org/services/$service/otel"
                        params={{ org, service: svc.id }}
                        search={env.kind === 'production' ? {} : { env: env.id }}
                      >
                        {t.openDashboard}
                        <ArrowRight />
                      </Link>
                    </Button>
                  )}
                </div>
                <div className="flex justify-end gap-2">
                  <Button type="button" variant="ghost" disabled={!dirty || save.isPending} onClick={() => setForm(initial)}>
                    {T.common.cancel}
                  </Button>
                  <Button type="submit" variant="primary" disabled={!dirty} loading={save.isPending}>
                    {T.common.save}
                  </Button>
                </div>
              </>
            )
          }
        >
          <div className="flex flex-col gap-5">
            {/* Collection mode */}
            <div>
              <div className="mb-1.5 text-base font-medium text-title">{t.mode}</div>
              <div role="radiogroup" aria-label={t.mode} className="grid gap-2 sm:grid-cols-3">
                {(['auto', 'on', 'off'] as const).map((m) => {
                  const active = form.mode === m
                  return (
                    <button
                      key={m}
                      type="button"
                      role="radio"
                      aria-checked={active}
                      disabled={!canWrite}
                      onClick={() => set({ mode: m })}
                      className={cn(
                        'flex items-start gap-2.5 rounded-lg border border-border-light bg-surface-medium px-3 py-2.5 text-left transition-[border-color,background-color] duration-100 hover:border-border hover:bg-fill-weak disabled:cursor-not-allowed disabled:opacity-50',
                        active && 'border-primary bg-fill-weak hover:border-primary',
                      )}
                    >
                      <span className={cn('mt-0.5 grid size-4 shrink-0 place-items-center rounded-full border border-border', active && 'border-primary')}>
                        {active && <span className="size-2 rounded-full bg-primary" />}
                      </span>
                      <span>
                        <span className="block text-sm font-medium text-title">{ot.modes[m]}</span>
                        <span className="block font-desc text-xs text-description">{t.modeHint[m]}</span>
                      </span>
                    </button>
                  )
                })}
              </div>
            </div>

            <div className="grid gap-4 sm:grid-cols-2">
              <Field label={t.serviceName} hint={t.serviceNameHint} htmlFor={`${ids}-svc-name`}>
                <Input
                  id={`${ids}-svc-name`}
                  className="font-mono"
                  placeholder={svc.slug}
                  disabled={!canWrite}
                  value={form.serviceName}
                  onChange={(e) => set({ serviceName: e.target.value })}
                />
              </Field>
              <Field label={t.protocol} hint={t.protocolHint}>
                <Segmented<OTelProtocol>
                  aria-label={t.protocol}
                  value={form.protocol}
                  onChange={(protocol) => canWrite && set({ protocol })}
                  options={[
                    { value: 'http/protobuf', label: 'http/protobuf' },
                    { value: 'grpc', label: 'grpc' },
                  ]}
                  className="self-start"
                />
              </Field>
            </div>

            {/* Signals */}
            <fieldset className="flex flex-col gap-2">
              <legend className="text-sm font-medium text-title">{t.signals}</legend>
              <p className="font-desc text-xs text-description">{t.signalsHint}</p>
              <div className="flex flex-wrap gap-4 pt-1">
                {ALL_OTEL_SIGNALS.map((sig) => {
                  const checked = form.signals.includes(sig)
                  return (
                    <label key={sig} className="flex items-center gap-2 text-sm text-body">
                      <Checkbox
                        checked={checked}
                        disabled={!canWrite || (checked && form.signals.length === 1)}
                        onChange={(e) => toggleSignal(sig, e.target.checked)}
                      />
                      <span>{ot.signals[sig]}</span>
                    </label>
                  )
                })}
              </div>
            </fieldset>

            {/* Sampling & Retention thresholds */}
            <div className="grid gap-4 sm:grid-cols-3">
              <Field label={t.samplerRatio} hint={t.samplerRatioHint} htmlFor={`${ids}-sampler`}>
                <Input
                  id={`${ids}-sampler`}
                  type="number"
                  step="0.05"
                  min={0}
                  max={1}
                  placeholder="1"
                  disabled={!canWrite}
                  value={form.samplerRatio}
                  onChange={(e) => set({ samplerRatio: e.target.value })}
                />
              </Field>
              <Field label={t.slowThreshold} hint={t.slowThresholdHint} htmlFor={`${ids}-slow`}>
                <Input
                  id={`${ids}-slow`}
                  type="number"
                  step="50"
                  min={10}
                  max={60000}
                  disabled={!canWrite}
                  value={form.slowThresholdMs}
                  onChange={(e) => set({ slowThresholdMs: e.target.value })}
                />
              </Field>
              <Field label={t.storeNormalRatio} hint={t.storeNormalRatioHint} htmlFor={`${ids}-normal`}>
                <Input
                  id={`${ids}-normal`}
                  type="number"
                  step="0.05"
                  min={0}
                  max={1}
                  placeholder="0.1"
                  disabled={!canWrite}
                  value={form.storeNormalRatio}
                  onChange={(e) => set({ storeNormalRatio: e.target.value })}
                />
              </Field>
            </div>

            {/* Toggles */}
            <div className="divide-y divide-border-light rounded-lg border border-border-light bg-fill-weak px-3">
              <div className="py-2.5">
                <SwitchRow
                  id={`${ids}-previews`}
                  label={t.includePreviews}
                  hint={t.includePreviewsHint}
                  checked={form.includePreviews}
                  disabled={!canWrite}
                  onChange={(includePreviews) => set({ includePreviews })}
                />
              </div>
              <div className="py-2.5">
                <SwitchRow
                  id={`${ids}-edge`}
                  label={t.edgeTracing}
                  hint={t.edgeTracingHint}
                  checked={form.edgeTracing}
                  disabled={!canWrite}
                  onChange={(edgeTracing) => set({ edgeTracing })}
                />
              </div>
              <div className="py-2.5">
                <SwitchRow
                  id={`${ids}-rum`}
                  label={t.browserRum}
                  hint={t.browserRumHint}
                  checked={form.browserRum}
                  disabled={!canWrite}
                  onChange={(browserRum) => set({ browserRum })}
                />
                {form.browserRum && (
                  <div className="mt-3 space-y-2">
                    <p className="font-mono text-xs text-description">{t.browserRumEndpoint}</p>
                    <Field label={t.browserOrigins} hint={t.browserOriginsHint} htmlFor={`${ids}-rum-origins`}>
                      <textarea
                        id={`${ids}-rum-origins`}
                        rows={2}
                        disabled={!canWrite}
                        placeholder="https://docs.example.com"
                        value={form.browserOrigins}
                        onChange={(e) => set({ browserOrigins: e.target.value })}
                        className="w-full rounded-lg border border-border bg-surface px-3 py-2 font-mono text-xs text-title placeholder:text-hint focus:border-primary focus:outline-none disabled:opacity-60"
                      />
                    </Field>
                  </div>
                )}
              </div>
            </div>

            {/* Collapsible moejs hooks */}
            <details className="rounded-lg border border-border-light bg-surface px-4 py-3">
              <summary className="flex cursor-pointer items-center gap-2 text-sm font-medium text-title">
                <Code2 className="size-4 text-description" aria-hidden />
                {t.hooksTitle}
              </summary>
              <p className="mt-1.5 font-desc text-xs text-description">{t.hooksHint}</p>
              <div className="mt-3 grid gap-3 sm:grid-cols-3">
                <Field label={t.samplingScript} htmlFor={`${ids}-hook-sampling`}>
                  <Input
                    id={`${ids}-hook-sampling`}
                    className="font-mono"
                    placeholder="jsv_…"
                    disabled={!canWrite || !isOwner}
                    value={form.samplingScript}
                    onChange={(e) => set({ samplingScript: e.target.value })}
                  />
                </Field>
                <Field label={t.alertScript} htmlFor={`${ids}-hook-alert`}>
                  <Input
                    id={`${ids}-hook-alert`}
                    className="font-mono"
                    placeholder="jsv_…"
                    disabled={!canWrite || !isOwner}
                    value={form.alertScript}
                    onChange={(e) => set({ alertScript: e.target.value })}
                  />
                </Field>
                <Field label={t.errorGroupScript} htmlFor={`${ids}-hook-group`}>
                  <Input
                    id={`${ids}-hook-group`}
                    className="font-mono"
                    placeholder="jsv_…"
                    disabled={!canWrite || !isOwner}
                    value={form.errorGroupScript}
                    onChange={(e) => set({ errorGroupScript: e.target.value })}
                  />
                </Field>
              </div>
            </details>
          </div>
        </SettingsCard>
      </form>

      {/* Live Injected Environment Variables Preview */}
      <SettingsCard
        icon={<EyeOff />}
        title={t.envPreviewTitle}
        description={t.envPreviewHint}
      >
        {preview.isError ? (
          <ErrorState error={preview.error} onRetry={() => preview.refetch()} />
        ) : preview.isPending ? (
          <div className="flex flex-col gap-2">
            {[0, 1, 2].map((i) => (
              <Skeleton key={i} className="h-8 w-full" />
            ))}
          </div>
        ) : (
          <div className="flex flex-col gap-3" data-testid="otel-env-preview">
            <div className="flex flex-wrap items-center gap-2">
              <OTelDataStatusBadge status={preview.data.data_status} />
              {preview.data.last_received_at && (
                <span className="font-desc text-xs text-description">
                  {ot.project.lastReceived(relTime(lang, preview.data.last_received_at))}
                </span>
              )}
            </div>
            {!preview.data.active || preview.data.variables.length === 0 ? (
              <p className="font-desc text-sm text-description">{t.envPreviewInactive}</p>
            ) : (
              <dl className="divide-y divide-border-light rounded-lg border border-border-light">
                {preview.data.variables.map((v) => (
                  <div key={v.key} className="flex flex-wrap items-baseline justify-between gap-x-4 gap-y-1 px-3 py-2 text-xs">
                    <dt className="flex items-center gap-1.5 font-mono font-medium text-title">
                      {v.key}
                      {v.masked && <Badge tone="outline">{t.masked}</Badge>}
                    </dt>
                    <dd className="min-w-0 break-all font-mono text-description">
                      <Mono>{v.masked ? '••••••••••••' : v.value}</Mono>
                    </dd>
                  </div>
                ))}
              </dl>
            )}
          </div>
        )}
      </SettingsCard>
    </div>
  )
}

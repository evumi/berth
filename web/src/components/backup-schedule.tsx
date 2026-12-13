import * as React from 'react'
import { keepPreviousData, useQuery } from '@tanstack/react-query'
import { CalendarClock, Globe } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import {
  FREQUENCIES, HOUR_STEPS, LAST_DAY, WEEK, clean, describeSchedule, fmtRun, hhmm, pad2, parseTime, sameSchedule, timezoneList, tzWithOffset, weekdayName, withFrequency,
} from '@/lib/backup-schedule'
import { browserTimezone } from '@/lib/analytics'
import type { BackupRetentionUnit, BackupSchedule, BackupScheduleView } from '@/lib/types'
import { cn } from '@/lib/utils'
import { useLang, useT } from '@/i18n'
import { Button } from '@/components/ui/button'
import { Checkbox, Field, Input, NativeSelect } from '@/components/ui/input'
import { TimeSelect } from '@/components/ui/time-select'

function useDebounced<T>(value: T, ms: number): T {
  const [v, setV] = React.useState(value)
  React.useEffect(() => {
    const id = setTimeout(() => setV(value), ms)
    return () => clearTimeout(id)
  }, [value, ms])
  return v
}

/** Server-side validation and next runs of a schedule (nothing is saved). */
export function useSchedulePreview(org: string, value: BackupSchedule, enabled = true) {
  const body = useDebounced(React.useMemo(() => ({ ...clean(value), enabled: true }), [value]), 250)
  return useQuery({
    queryKey: ['org', org, 'backup-schedule-preview', body],
    queryFn: () => api.previewBackupSchedule(org, body),
    enabled: enabled && value.enabled,
    placeholderData: keepPreviousData,
    retry: false,
    staleTime: 30_000,
  })
}

type Props = {
  org: string
  value: BackupSchedule
  onChange: (s: BackupSchedule) => void
  disabled?: boolean
  /** Allow a saved schedule to be turned off even if its storage is gone. */
  canEnable?: boolean
  /** The preview endpoint requires org-wide write access. */
  canPreview?: boolean
  /** The saved schedule's view: its next runs are shown while the picker is disabled (viewers
   * cannot call the preview endpoint, which needs services:write). */
  saved?: BackupScheduleView
  /** The backup target's retention_days, shown as the default retention. */
  targetRetentionDays?: number
  /** Show the "Back up on a schedule" switch (off hides the rest). */
  toggle?: boolean
  idPrefix?: string
}

/**
 * Frequency first, then only the fields that frequency uses, then timezone and retention,
 * with a live preview (summary + next runs) the server computes.
 */
export function BackupSchedulePicker({ org, value, onChange, disabled, canEnable = true, canPreview = true, saved, targetRetentionDays, toggle = true, idPrefix = 'bs' }: Props) {
  const t = useT()
  const lang = useLang()
  const T = t.backups.sched
  const livePreview = !disabled && canEnable && canPreview && value.enabled
  const preview = useSchedulePreview(org, value, livePreview)
  const data = livePreview ? preview.data ?? saved : saved
  const defaultTz = data?.default_timezone ?? 'UTC'
  const tz = value.timezone || defaultTz
  const mine = browserTimezone()
  const zones = React.useMemo(() => timezoneList(value.timezone, mine), [value.timezone, mine])
  const zoneOptions = React.useMemo(() => zones.map((z) => ({ value: z, label: tzWithOffset(z) })), [zones])
  const set = (patch: Partial<BackupSchedule>) => onChange({ ...value, ...patch })
  const err = livePreview && preview.error instanceof ApiError ? preview.error : null
  const errField = err?.field?.replace(/^schedule\./, '') ?? ''
  const fieldErr = (f: string) => (errField === f ? err?.message : undefined)
  const id = (s: string) => `${idPrefix}-${s}`

  const timeInput = (
    <Field label={T.time} htmlFor={id('time')} error={fieldErr('hour') ?? fieldErr('minute')}>
      <TimeSelect
        id={id('time')}
        value={hhmm(value.hour, value.minute)}
        disabled={disabled}
        onChange={(v) => {
          const p = parseTime(v)
          if (p) set(p)
        }}
        className="sm:w-36"
      />
    </Field>
  )

  const retentionMode = value.retention.keep_last ? 'last' : value.retention.keep_for ? 'for' : 'default'

  return (
    <div className="flex flex-col gap-4">
      {toggle && (
        <label className="flex items-center gap-2.5 text-base font-medium text-title">
          <Checkbox checked={value.enabled} disabled={disabled || (!canEnable && !value.enabled)} onChange={(e) => set({ enabled: e.target.checked })} />
          {T.enabled}
        </label>
      )}
      {!canEnable ? (
        value.enabled && <p className="font-desc text-sm text-description">{describeSchedule(t, lang, value, tz)}</p>
      ) : !value.enabled ? (
        <p className="font-desc text-sm text-description">{T.off}</p>
      ) : (
        <>
          <div className="flex flex-col gap-1.5">
            <span className="text-base font-medium text-title" id={id('freq-label')}>{T.frequency}</span>
            <div role="radiogroup" aria-labelledby={id('freq-label')} className="flex flex-wrap gap-1.5">
              {FREQUENCIES.map((f) => (
                <button
                  key={f}
                  type="button"
                  role="radio"
                  aria-checked={value.frequency === f}
                  disabled={disabled}
                  onClick={() => onChange(withFrequency(value, f))}
                  className={cn(
                    'h-8 rounded-sm border px-3 text-sm transition-colors disabled:cursor-default disabled:opacity-60',
                    value.frequency === f
                      ? 'border-primary bg-primary/10 font-medium text-title'
                      : 'border-border-light text-subtitle enabled:hover:border-input-hover enabled:hover:text-title',
                  )}
                >
                  {T.freq[f]}
                </button>
              ))}
            </div>
          </div>

          <div className="grid gap-4 sm:grid-cols-[auto_1fr] sm:items-start">
            {value.frequency === 'hourly' && (
              <>
                <Field label={T.every} htmlFor={id('every')} error={fieldErr('every_hours')}>
                  <NativeSelect id={id('every')} value={String(value.every_hours ?? 1)} disabled={disabled} onChange={(e) => set({ every_hours: Number(e.target.value) })} className="sm:w-44">
                    {HOUR_STEPS.map((n) => <option key={n} value={n}>{T.everyHours(n)}</option>)}
                  </NativeSelect>
                </Field>
                <Field label={T.minute} htmlFor={id('minute')} error={fieldErr('minute')}>
                  <NativeSelect id={id('minute')} value={String(value.minute)} disabled={disabled} onChange={(e) => set({ minute: Number(e.target.value) })} className="sm:w-32">
                    {Array.from({ length: 60 }, (_, m) => <option key={m} value={m}>{T.minuteOpt(pad2(m))}</option>)}
                  </NativeSelect>
                </Field>
              </>
            )}
            {value.frequency === 'daily' && timeInput}
            {value.frequency === 'weekly' && (
              <>
                <Field label={T.weekdays} error={fieldErr('weekdays')}>
                  <div role="group" aria-label={T.weekdays} className="flex flex-wrap gap-1">
                    {WEEK.map((d) => {
                      const on = value.weekdays?.includes(d) ?? false
                      return (
                        <button
                          key={d}
                          type="button"
                          aria-pressed={on}
                          title={weekdayName(lang, d)}
                          disabled={disabled}
                          onClick={() => {
                            const cur = value.weekdays ?? []
                            set({ weekdays: on ? cur.filter((x) => x !== d) : [...cur, d] })
                          }}
                          className={cn(
                            'h-8 min-w-11 rounded-sm border px-2 text-sm transition-colors disabled:cursor-default disabled:opacity-60',
                            on ? 'border-primary bg-primary/10 font-medium text-title' : 'border-border-light text-subtitle enabled:hover:border-input-hover',
                          )}
                        >
                          {weekdayName(lang, d, 'short')}
                        </button>
                      )
                    })}
                  </div>
                </Field>
                {timeInput}
              </>
            )}
            {value.frequency === 'monthly' && (
              <>
                <Field label={T.monthDay} htmlFor={id('mday')} hint={T.monthDayHint} error={fieldErr('month_day')}>
                  <NativeSelect id={id('mday')} value={String(value.month_day ?? 1)} disabled={disabled} onChange={(e) => set({ month_day: Number(e.target.value) })} className="sm:w-44">
                    {Array.from({ length: 28 }, (_, i) => <option key={i + 1} value={i + 1}>{T.dayN(i + 1)}</option>)}
                    <option value={LAST_DAY}>{T.lastDay}</option>
                  </NativeSelect>
                </Field>
                {timeInput}
              </>
            )}
            {value.frequency === 'cron' && (
              <Field label={T.cron} htmlFor={id('cron')} hint={T.cronHint} error={fieldErr('cron')} className="sm:col-span-2">
                <Input
                  id={id('cron')}
                  value={value.cron ?? ''}
                  disabled={disabled}
                  spellCheck={false}
                  autoComplete="off"
                  aria-invalid={!!fieldErr('cron')}
                  onChange={(e) => set({ cron: e.target.value })}
                  className="font-mono sm:w-72"
                  placeholder="0 3 * * 1-5"
                />
              </Field>
            )}
          </div>

          <Field
            label={T.timezone}
            htmlFor={id('tz')}
            error={fieldErr('timezone')}
            hint={
              <span className="flex flex-wrap items-center gap-x-2">
                {T.tzHint(tzWithOffset(defaultTz))}
                {mine && mine !== tz && !disabled && (
                  <button type="button" className="text-primary hover:underline" onClick={() => set({ timezone: mine })}>
                    {T.useMine(mine)}
                  </button>
                )}
              </span>
            }
          >
            <NativeSelect id={id('tz')} value={value.timezone} disabled={disabled} onChange={(e) => set({ timezone: e.target.value })} className="sm:w-96">
              <option value="">{T.tzDefault(tzWithOffset(defaultTz))}</option>
              {zoneOptions.map((z) => <option key={z.value} value={z.value}>{z.label}</option>)}
            </NativeSelect>
          </Field>

          <Field label={T.retention} htmlFor={id('keep')} hint={T.retentionHint} error={fieldErr('retention') ?? fieldErr('retention.keep_last') ?? fieldErr('retention.keep_for') ?? fieldErr('retention.unit')}>
            <div className="flex flex-col gap-2 sm:flex-row sm:items-center">
              <NativeSelect
                id={id('keep')}
                value={retentionMode}
                disabled={disabled}
                onChange={(e) => {
                  const m = e.target.value
                  set({ retention: m === 'last' ? { keep_last: 7 } : m === 'for' ? { keep_for: 30, unit: 'days' } : {} })
                }}
                className="sm:w-60"
              >
                <option value="default">{targetRetentionDays ? T.retentionDefault(targetRetentionDays) : T.retentionDefaultUnknown}</option>
                <option value="last">{T.keepLast}</option>
                <option value="for">{T.keepFor}</option>
              </NativeSelect>
              {retentionMode === 'last' && (
                <Input
                  type="number"
                  min={1}
                  max={1000}
                  aria-label={T.keepLast}
                  value={value.retention.keep_last ?? ''}
                  disabled={disabled}
                  onChange={(e) => set({ retention: { keep_last: Math.max(0, Math.trunc(Number(e.target.value))) } })}
                  className="sm:w-24"
                />
              )}
              {retentionMode === 'for' && (
                <div className="flex gap-2">
                  <Input
                    type="number"
                    min={1}
                    aria-label={T.keepFor}
                    value={value.retention.keep_for ?? ''}
                    disabled={disabled}
                    onChange={(e) => set({ retention: { ...value.retention, keep_for: Math.max(0, Math.trunc(Number(e.target.value))) } })}
                    className="w-24"
                  />
                  <NativeSelect
                    aria-label={T.keepFor}
                    value={value.retention.unit ?? 'days'}
                    disabled={disabled}
                    onChange={(e) => set({ retention: { ...value.retention, unit: e.target.value as BackupRetentionUnit } })}
                    className="w-32"
                  >
                    {(['days', 'weeks', 'months'] as const).map((u) => <option key={u} value={u}>{T.units[u]}</option>)}
                  </NativeSelect>
                </div>
              )}
            </div>
          </Field>

          <SchedulePreview
            summary={describeSchedule(t, lang, value, tz)}
            runs={err || (!livePreview && saved && !sameSchedule(value, saved)) ? [] : (data?.next_runs ?? [])}
            tz={tz}
            pending={preview.isFetching && !data}
            error={err && (errField === '' || errField === 'frequency') ? err.message : undefined}
          />
        </>
      )}
    </div>
  )
}

function SchedulePreview({ summary, runs, tz, pending, error }: { summary: string; runs: string[]; tz: string; pending: boolean; error?: string }) {
  const t = useT()
  const lang = useLang()
  const T = t.backups.sched
  const mine = browserTimezone()
  return (
    <div className="rounded-lg bg-fill-weak p-3.5" aria-live="polite">
      <div className="flex items-start gap-2.5">
        <CalendarClock className="mt-0.5 size-4 shrink-0 text-description" />
        <div className="min-w-0">
          <div className="text-xs text-description">{T.preview}</div>
          <div className="text-base font-medium text-title">{summary}</div>
          {error ? (
            <p className="mt-1 font-desc text-xs text-danger-fg" role="alert">{error}</p>
          ) : pending ? (
            <p className="mt-1 font-desc text-xs text-description">{T.checking}</p>
          ) : runs.length > 0 ? (
            <div className="mt-2">
              <div className="text-xs text-description">{T.nextRuns}</div>
              <ul className="mt-1 flex flex-col gap-0.5 text-sm tabular-nums text-subtitle">
                {runs.map((r) => (
                  <li key={r} className="flex flex-wrap items-center gap-x-2">
                    <span>{fmtRun(lang, r, tz)}</span>
                    {mine && mine !== tz && (
                      <span className="flex items-center gap-1 text-xs text-description">
                        <Globe className="size-3" />
                        {T.yourTime(fmtRun(lang, r))}
                      </span>
                    )}
                  </li>
                ))}
              </ul>
            </div>
          ) : null}
        </div>
      </div>
    </div>
  )
}

/** Save / reset buttons for a picker editing a stored schedule. */
export function ScheduleActions({ dirty, saving, onSave, onReset }: { dirty: boolean; saving: boolean; onSave: () => void; onReset: () => void }) {
  const t = useT()
  if (!dirty) return null
  return (
    <div className="flex justify-end gap-2">
      <Button variant="secondary" size="sm" disabled={saving} onClick={onReset}>{t.backups.sched.reset}</Button>
      <Button variant="primary" size="sm" loading={saving} onClick={onSave}>{t.backups.sched.save}</Button>
    </div>
  )
}

import * as React from 'react'
import { useQuery } from '@tanstack/react-query'
import { HardDrive, Layers } from 'lucide-react'
import { q } from '@/lib/queries'
import { storageApi, storageKey } from '@/lib/storage'
import type { StaticConfig, StaticStorageBackend } from '@/lib/types'
import { cleanArgs } from '@/lib/command'
import { cn } from '@/lib/utils'
import { useT } from '@/i18n'
import { CommandEditor } from './command-editor'
import { Dot } from './common'
import { Spinner } from './ui/button'
import { Callout } from './ui/feedback'
import { Checkbox, Field, Input, NativeSelect } from './ui/input'
import { Switch } from './ui/menu'

export const DEFAULT_STATIC_BUCKET = 'static-sites'
const CREATE_NEW_BUCKET = '__create_new__'

export interface StaticSiteFormValue {
  outputDir: string
  buildCommand: string[]
  spaFallback: boolean
  cleanUrls: boolean
  notFoundPage: string
  /** '' = inherit org/platform default. */
  storageBackend: '' | 'local' | 'internal_s3'
  storageBucket: string
  autoEnableStorage: boolean
}

export function defaultStaticForm(c?: StaticConfig | null): StaticSiteFormValue {
  const backend = c?.storage_backend === 'local' || c?.storage_backend === 'internal_s3' ? c.storage_backend : ''
  return {
    outputDir: c?.output_dir ?? '',
    buildCommand: [...(c?.build_command ?? [])],
    spaFallback: c ? c.spa_fallback : true,
    cleanUrls: c ? c.clean_urls : true,
    notFoundPage: c?.not_found_page ?? '/404.html',
    storageBackend: backend,
    storageBucket: c?.storage_bucket || DEFAULT_STATIC_BUCKET,
    autoEnableStorage: backend === 'internal_s3' ? true : false,
  }
}

export function toStaticConfigInput(v: StaticSiteFormValue, existing?: StaticConfig | null): StaticConfig {
  const cmd = cleanArgs(v.buildCommand)
  const internal = v.storageBackend === 'internal_s3'
  const bucket = internal ? (v.storageBucket.trim() || DEFAULT_STATIC_BUCKET) : ''
  return {
    output_dir: v.outputDir.trim(),
    ...(cmd.length > 0 ? { build_command: cmd } : {}),
    spa_fallback: v.spaFallback,
    clean_urls: v.cleanUrls,
    not_found_page: v.notFoundPage.trim() || '/404.html',
    ...(existing?.redirects?.length ? { redirects: existing.redirects } : {}),
    ...(existing?.headers?.length ? { headers: existing.headers } : {}),
    ...(v.storageBackend ? { storage_backend: v.storageBackend as StaticStorageBackend } : {}),
    ...(internal ? { storage_bucket: bucket, auto_enable_storage: v.autoEnableStorage } : {}),
  }
}

/**
 * Resolves a project's Object Storage (VaultS3) status & bucket list and renders the right
 * bucket binding flow across all 3 states:
 *   1) Not enabled -> inline callout explaining auto-enable + pre-filled editable bucket name
 *   2) Provisioning -> inline provisioning status + desired bucket name
 *   3) Ready -> dropdown of existing buckets + "+ Create new bucket..." inline input
 */
export function InternalS3BucketPicker({
  org,
  projectId,
  bucket,
  onBucketChange,
  autoEnable,
  onAutoEnableChange,
  disabled,
  idPrefix = 'static-s3',
}: {
  org: string
  projectId: string
  bucket: string
  onBucketChange: (bucket: string) => void
  autoEnable: boolean
  onAutoEnableChange: (v: boolean) => void
  disabled?: boolean
  idPrefix?: string
}) {
  const t = useT()
  const st = t.staticSite.storage
  const envs = useQuery({ ...q.environments(org, projectId), enabled: !!org && !!projectId })
  const prodId = envs.data?.items.find((e) => e.kind === 'production')?.id ?? ''
  const storageCtx = React.useMemo(
    () => ({ org, project: projectId, environment: prodId }),
    [org, projectId, prodId],
  )
  const view = useQuery({
    queryKey: [...storageKey(storageCtx), 'view'],
    queryFn: () => storageApi.view(storageCtx),
    enabled: !!org && !!projectId && !!prodId,
    retry: false,
    refetchInterval: (query) => (query.state.data?.status === 'provisioning' ? 5_000 : false),
  })

  const status = view.data?.status ?? 'none'
  const enabled = !!view.data?.enabled
  const buckets = view.data?.buckets ?? []
  const isReady = enabled && status === 'ready'
  const isProvisioning = enabled && status === 'provisioning'
  const isFailed = status === 'failed'
  const isDisabledOrNone = !enabled || status === 'none' || status === 'disabled'

  const [creatingNew, setCreatingNew] = React.useState(false)

  // When storage is not enabled or failed, default autoEnable to true so saving works in one smooth step.
  const prevStateKey = React.useRef('')
  React.useEffect(() => {
    const key = `${projectId}:${status}:${enabled}:${buckets.length}`
    if (!view.data || prevStateKey.current === key) return
    prevStateKey.current = key
    if (!bucket.trim()) {
      onBucketChange(buckets[0]?.name || DEFAULT_STATIC_BUCKET)
    }
    if (isDisabledOrNone || isFailed) {
      if (!autoEnable) onAutoEnableChange(true)
      setCreatingNew(false)
    } else if (isReady) {
      if (buckets.length === 0) {
        setCreatingNew(true)
        if (!autoEnable) onAutoEnableChange(true)
      } else {
        const exists = buckets.some((b) => b.name === bucket)
        setCreatingNew(!exists && !!bucket)
        if (!exists && !autoEnable) onAutoEnableChange(true)
      }
    }
  }, [view.data, projectId, status, enabled, buckets, bucket, autoEnable, isDisabledOrNone, isFailed, isReady, onBucketChange, onAutoEnableChange])

  if (!projectId) return null

  if (envs.isPending || (!!prodId && view.isPending)) {
    return (
      <div className="flex items-center gap-2 rounded-lg bg-fill-weak px-3.5 py-2.5 font-desc text-sm text-description">
        <Spinner />
        <span>{st.loadingStorage}</span>
      </div>
    )
  }

  const effectiveBucket = bucket.trim() || DEFAULT_STATIC_BUCKET

  return (
    <div className="flex flex-col gap-3 rounded-lg bg-fill-weak p-4" data-testid="internal-s3-picker">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <span className="inline-flex items-center gap-1.5 text-sm font-medium text-title">
          <HardDrive className="size-4 text-description" />
          VaultS3
        </span>
        <span className="inline-flex items-center gap-1.5 font-desc text-xs text-description">
          <Dot
            tone={isReady ? 'ok' : isProvisioning ? 'progress' : isFailed ? 'danger' : 'neutral'}
            pulse={isProvisioning}
          />
          {t.storage.status[status]}
        </span>
      </div>

      {isDisabledOrNone && (
        <>
          <Callout tone="info" title={st.autoEnableTitle}>
            {st.autoEnableBody(effectiveBucket)}
          </Callout>
          <Field label={st.bucketLabel} hint={st.bucketHint} htmlFor={`${idPrefix}-bucket`}>
            <Input
              id={`${idPrefix}-bucket`}
              disabled={disabled}
              value={bucket}
              placeholder={st.bucketPlaceholder}
              onChange={(e) => onBucketChange(e.target.value.toLowerCase())}
              className="font-mono"
            />
          </Field>
          <label className="flex cursor-pointer items-center gap-2 font-desc text-xs text-subtitle">
            <Checkbox
              checked={autoEnable}
              disabled={disabled}
              onChange={(e) => onAutoEnableChange(e.target.checked)}
            />
            <span>{st.autoEnableCheckbox}</span>
          </label>
        </>
      )}

      {isProvisioning && (
        <>
          <Callout tone="info" title={st.provisioningTitle} action={<Spinner />}>
            {st.provisioningBody(effectiveBucket)}
          </Callout>
          <Field label={st.bucketLabel} hint={st.bucketHint} htmlFor={`${idPrefix}-bucket`}>
            <Input
              id={`${idPrefix}-bucket`}
              disabled={disabled}
              value={bucket}
              placeholder={st.bucketPlaceholder}
              onChange={(e) => onBucketChange(e.target.value.toLowerCase())}
              className="font-mono"
            />
          </Field>
        </>
      )}

      {isFailed && (
        <>
          <Callout tone="warn" title={st.failedTitle}>
            {st.failedBody(view.data?.error ?? '')}
          </Callout>
          <Field label={st.bucketLabel} hint={st.bucketHint} htmlFor={`${idPrefix}-bucket`}>
            <Input
              id={`${idPrefix}-bucket`}
              disabled={disabled}
              value={bucket}
              placeholder={st.bucketPlaceholder}
              onChange={(e) => onBucketChange(e.target.value.toLowerCase())}
              className="font-mono"
            />
          </Field>
        </>
      )}

      {isReady && (
        <>
          {buckets.length > 0 ? (
            <div className="flex flex-col gap-3">
              <Field label={st.bucketLabel} htmlFor={`${idPrefix}-bucket-select`}>
                <NativeSelect
                  id={`${idPrefix}-bucket-select`}
                  disabled={disabled}
                  value={creatingNew ? CREATE_NEW_BUCKET : buckets.some((b) => b.name === bucket) ? bucket : CREATE_NEW_BUCKET}
                  onChange={(e) => {
                    const next = e.target.value
                    if (next === CREATE_NEW_BUCKET) {
                      setCreatingNew(true)
                      onAutoEnableChange(true)
                      if (buckets.some((b) => b.name === bucket)) {
                        onBucketChange(DEFAULT_STATIC_BUCKET)
                      }
                    } else {
                      setCreatingNew(false)
                      onBucketChange(next)
                    }
                  }}
                >
                  {buckets.map((b) => (
                    <option key={b.id} value={b.name}>
                      {b.name}
                    </option>
                  ))}
                  <option value={CREATE_NEW_BUCKET}>{st.createNewBucketOption}</option>
                </NativeSelect>
              </Field>
              {creatingNew && (
                <Field label={st.newBucketLabel} hint={st.bucketHint} htmlFor={`${idPrefix}-new-bucket`}>
                  <Input
                    id={`${idPrefix}-new-bucket`}
                    disabled={disabled}
                    value={bucket}
                    placeholder={st.bucketPlaceholder}
                    onChange={(e) => {
                      onBucketChange(e.target.value.toLowerCase())
                      onAutoEnableChange(true)
                    }}
                    className="font-mono"
                  />
                </Field>
              )}
            </div>
          ) : (
            <>
              <p className="font-desc text-xs text-description">{st.readyEmpty}</p>
              <Field label={st.newBucketLabel} hint={st.bucketHint} htmlFor={`${idPrefix}-new-bucket`}>
                <Input
                  id={`${idPrefix}-new-bucket`}
                  disabled={disabled}
                  value={bucket}
                  placeholder={st.bucketPlaceholder}
                  onChange={(e) => {
                    onBucketChange(e.target.value.toLowerCase())
                    onAutoEnableChange(true)
                  }}
                  className="font-mono"
                />
              </Field>
            </>
          )}
        </>
      )}
    </div>
  )
}

/**
 * Form fields for configuring a zero-container static site (used in new-service wizard
 * and service settings).
 */
export function StaticSiteFields({
  org,
  projectId,
  value,
  onChange,
  disabled,
  showBuildFields = true,
  idPrefix = 'static',
}: {
  org: string
  projectId: string
  value: StaticSiteFormValue
  onChange: (v: StaticSiteFormValue) => void
  disabled?: boolean
  showBuildFields?: boolean
  idPrefix?: string
}) {
  const t = useT()
  const ss = t.staticSite
  const st = ss.storage

  const storageOptions: { key: '' | 'local' | 'internal_s3'; name: string; hint: string }[] = [
    { key: '', name: st.backends.inherit.name, hint: st.backends.inherit.hint },
    { key: 'local', name: st.backends.local.name, hint: st.backends.local.hint },
    { key: 'internal_s3', name: st.backends.internal_s3.name, hint: st.backends.internal_s3.hint },
  ]

  return (
    <div className="flex flex-col gap-5">
      {showBuildFields && (
        <div className="grid gap-4 sm:grid-cols-2">
          <Field label={ss.outputDir} hint={ss.outputDirHint} htmlFor={`${idPrefix}-output-dir`}>
            <Input
              id={`${idPrefix}-output-dir`}
              disabled={disabled}
              value={value.outputDir}
              placeholder="dist"
              onChange={(e) => onChange({ ...value, outputDir: e.target.value })}
              className="font-mono"
            />
          </Field>
          <Field label={ss.notFoundPage} hint={ss.notFoundPageHint} htmlFor={`${idPrefix}-not-found`}>
            <Input
              id={`${idPrefix}-not-found`}
              disabled={disabled}
              value={value.notFoundPage}
              placeholder="/404.html"
              onChange={(e) => onChange({ ...value, notFoundPage: e.target.value })}
              className="font-mono"
            />
          </Field>
          <div className="sm:col-span-2">
            <Field label={ss.buildCommand} hint={ss.buildCommandHint}>
              <CommandEditor
                id={`${idPrefix}-build-cmd`}
                label={ss.buildCommand}
                disabled={disabled}
                value={value.buildCommand}
                onChange={(buildCommand) => onChange({ ...value, buildCommand })}
              />
            </Field>
          </div>
        </div>
      )}

      {!showBuildFields && (
        <Field label={ss.notFoundPage} hint={ss.notFoundPageHint} htmlFor={`${idPrefix}-not-found`}>
          <Input
            id={`${idPrefix}-not-found`}
            disabled={disabled}
            value={value.notFoundPage}
            placeholder="/404.html"
            onChange={(e) => onChange({ ...value, notFoundPage: e.target.value })}
            className="font-mono sm:max-w-72"
          />
        </Field>
      )}

      <div className="divide-y divide-border-light rounded-lg bg-fill-weak">
        <div className="flex items-center justify-between gap-4 px-3.5 py-2.5">
          <div className="min-w-0">
            <div className="text-base font-medium text-title">{ss.spaFallback}</div>
            <p className="mt-0.5 font-desc text-xs text-description">{ss.spaFallbackHint}</p>
          </div>
          <Switch
            aria-label={ss.spaFallback}
            disabled={disabled}
            checked={value.spaFallback}
            onCheckedChange={(spaFallback) => onChange({ ...value, spaFallback })}
          />
        </div>
        <div className="flex items-center justify-between gap-4 px-3.5 py-2.5">
          <div className="min-w-0">
            <div className="text-base font-medium text-title">{ss.cleanUrls}</div>
            <p className="mt-0.5 font-desc text-xs text-description">{ss.cleanUrlsHint}</p>
          </div>
          <Switch
            aria-label={ss.cleanUrls}
            disabled={disabled}
            checked={value.cleanUrls}
            onCheckedChange={(cleanUrls) => onChange({ ...value, cleanUrls })}
          />
        </div>
      </div>

      <div className="flex flex-col gap-3 border-t border-border-light pt-5">
        <div>
          <div className="flex items-center gap-1.5 text-base font-medium text-title">
            <Layers className="size-4 text-description" />
            {st.serviceTitle}
          </div>
          <p className="mt-0.5 font-desc text-xs text-description">{st.serviceHint}</p>
        </div>
        <div role="radiogroup" aria-label={st.serviceTitle} className="grid gap-2 sm:grid-cols-3">
          {storageOptions.map((opt) => {
            const active = value.storageBackend === opt.key
            return (
              <button
                key={opt.key || 'inherit'}
                type="button"
                role="radio"
                aria-checked={active}
                disabled={disabled}
                onClick={() =>
                  onChange({
                    ...value,
                    storageBackend: opt.key,
                    ...(opt.key === 'internal_s3'
                      ? {
                          storageBucket: value.storageBucket || DEFAULT_STATIC_BUCKET,
                          autoEnableStorage: true,
                        }
                      : {}),
                  })
                }
                className={cn(
                  'flex items-start gap-2.5 rounded-md border border-border-light bg-surface-medium px-3 py-2.5 text-left transition-[border-color,background-color] duration-100 hover:border-border hover:bg-fill-weak disabled:cursor-not-allowed disabled:opacity-50',
                  active && 'border-primary bg-fill-weak hover:border-primary',
                )}
              >
                <span className={cn('mt-0.5 grid size-4 shrink-0 place-items-center rounded-full border border-border', active && 'border-primary')}>
                  {active && <span className="size-2 rounded-full bg-primary" />}
                </span>
                <span className="min-w-0">
                  <span className="block text-sm font-medium text-title">{opt.name}</span>
                  <span className="mt-0.5 block font-desc text-xs text-description">{opt.hint}</span>
                </span>
              </button>
            )
          })}
        </div>

        {value.storageBackend === 'internal_s3' && (
          <InternalS3BucketPicker
            org={org}
            projectId={projectId}
            bucket={value.storageBucket}
            onBucketChange={(storageBucket) => onChange({ ...value, storageBucket })}
            autoEnable={value.autoEnableStorage}
            onAutoEnableChange={(autoEnableStorage) => onChange({ ...value, autoEnableStorage })}
            disabled={disabled}
            idPrefix={`${idPrefix}-s3`}
          />
        )}
      </div>
    </div>
  )
}

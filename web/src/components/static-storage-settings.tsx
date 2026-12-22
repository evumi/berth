import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { HardDrive, RotateCcw } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { StaticStorageBackend, StaticStorageConfigInput, StaticStorageConfigView, StaticStoragePrepareResult } from '@/lib/types'
import { cn } from '@/lib/utils'
import { useT } from '@/i18n'
import { toastError } from './toast-error'
import { useMe } from './shell'
import { ErrorState } from './common'
import { SEC_BODY, SEC_FOOT, SEC_HEAD } from './project-settings'
import { DEFAULT_STATIC_BUCKET, InternalS3BucketPicker } from './static-site-fields'
import { Badge } from './ui/badge'
import { Button } from './ui/button'
import { Card, CardBody, CardFooter, CardHeader } from './ui/card'
import { Callout, Skeleton, toast } from './ui/feedback'
import { Field, Input, NativeSelect } from './ui/input'

interface FormState {
  backend: StaticStorageBackend
  orgId: string
  projectId: string
  bucket: string
  endpoint: string
  region: string
  prefix: string
  accessKey: string
  secretKey: string
  retainCount: string
  autoEnableStorage: boolean
}

function toState(v: StaticStorageConfigView | undefined, fallbackOrg: string): FormState {
  return {
    backend: v?.backend ?? 'local',
    orgId: v?.org_id || fallbackOrg,
    projectId: v?.project_id ?? '',
    bucket: v?.bucket || DEFAULT_STATIC_BUCKET,
    endpoint: v?.endpoint ?? '',
    region: v?.region ?? '',
    prefix: v?.prefix ?? '',
    accessKey: v?.access_key ?? '',
    secretKey: '',
    retainCount: String(v?.retain_count || 5),
    autoEnableStorage: true,
  }
}

function formatPrepareMessage(t: ReturnType<typeof useT>, prep?: StaticStoragePrepareResult): string | null {
  if (!prep) return null
  const st = t.staticSite.storage
  const bucket = prep.bucket || DEFAULT_STATIC_BUCKET
  if (prep.auto_enabled) return st.prepareAutoEnabled(bucket, prep.storage_status ?? '')
  if (prep.bucket_created) return st.prepareBucketCreated(bucket)
  if (prep.storage_status === 'provisioning') return st.prepareProvisioning(bucket)
  if (prep.bucket_bound) return st.prepareBucketBound(bucket)
  return null
}

/**
 * Configures the canonical .site static bundle storage backend for either the whole platform
 * (admin default) or one org (optional override over the platform default).
 */
export function StaticStorageSettingsCard({
  scope,
  org,
  canEdit,
}: {
  scope: 'platform' | 'org'
  org: string
  canEdit: boolean
}) {
  const t = useT()
  const st = t.staticSite.storage
  const me = useMe()
  const qc = useQueryClient()

  const query = useQuery({
    queryKey: scope === 'platform' ? qk.platformStaticStorage : qk.orgStaticStorage(org),
    queryFn: () => (scope === 'platform' ? api.platformStaticStorage() : api.orgStaticStorage(org)),
    retry: false,
  })
  const [form, setForm] = React.useState<FormState>(() => toState(query.data, org))
  const [prepare, setPrepare] = React.useState<StaticStoragePrepareResult | undefined>(undefined)

  React.useEffect(() => {
    if (query.data) setForm(toState(query.data, org))
  }, [query.data, org])

  const targetOrg = scope === 'platform' ? (form.orgId || org) : org
  const projects = useQuery({
    ...q.projects(targetOrg),
    enabled: form.backend === 'internal_s3' && !!targetOrg,
  })
  const projectList = projects.data?.items ?? []

  // Auto-select the first project when switching to internal_s3 if none is picked yet.
  React.useEffect(() => {
    if (form.backend === 'internal_s3' && !form.projectId && projectList.length > 0) {
      setForm((prev) => ({ ...prev, projectId: projectList[0]!.id }))
    }
  }, [form.backend, form.projectId, projectList])

  React.useEffect(() => {
    return () => {
      // Clear any typed plaintext S3 secret from component state on unmount (Hard Rule 3).
      setForm((prev) => (prev.secretKey ? { ...prev, secretKey: '' } : prev))
    }
  }, [])

  const save = useMutation({
    // Closes over component state (never passes secretKey in mutation.variables) and disables
    // MutationCache retention so plaintext S3 credentials never persist in query caches.
    mutationFn: () => {
      const f = form
      const secret = f.secretKey.trim()
      if (f.secretKey) {
        setForm((prev) => ({ ...prev, secretKey: '' }))
      }
      const retain = Math.max(1, Math.min(50, Math.floor(Number(f.retainCount) || 5)))
      const body: StaticStorageConfigInput = {
        backend: f.backend,
        retain_count: retain,
      }
      if (f.backend === 'internal_s3') {
        if (scope === 'platform') body.org_id = targetOrg
        body.project_id = f.projectId.trim()
        body.bucket = f.bucket.trim() || DEFAULT_STATIC_BUCKET
        if (f.prefix.trim()) body.prefix = f.prefix.trim()
        body.auto_enable_storage = f.autoEnableStorage
      } else if (f.backend === 'external_s3') {
        body.endpoint = f.endpoint.trim()
        body.bucket = f.bucket.trim()
        body.region = f.region.trim()
        if (f.prefix.trim()) body.prefix = f.prefix.trim()
        body.access_key = f.accessKey.trim()
        if (secret) body.secret_key = secret
      }
      return scope === 'platform' ? api.putPlatformStaticStorage(body) : api.putOrgStaticStorage(org, body)
    },
    gcTime: 0,
    onSuccess: (res) => {
      qc.setQueryData(scope === 'platform' ? qk.platformStaticStorage : qk.orgStaticStorage(org), res)
      if (res.project_id && targetOrg) {
        void qc.invalidateQueries({ queryKey: ['org', targetOrg, 'project', res.project_id, 'storage'] })
        void qc.invalidateQueries({ queryKey: qk.capabilities(targetOrg, res.project_id) })
      }
      setForm(toState(res, org))
      setPrepare(res.prepare)
      toast(formatPrepareMessage(t, res.prepare) ?? st.saveOk)
    },
    onError: (e) => {
      setForm((prev) => (prev.secretKey ? { ...prev, secretKey: '' } : prev))
      toastError(t, e)
    },
  })

  const reset = useMutation({
    mutationFn: () => api.deleteOrgStaticStorage(org),
    onSuccess: () => {
      setPrepare(undefined)
      void qc.invalidateQueries({ queryKey: qk.orgStaticStorage(org) })
      toast(st.resetOk)
    },
    onError: (e) => toastError(t, e),
  })

  if (query.isPending) {
    return (
      <Card>
        {scope === 'org' && <CardHeader className={SEC_HEAD} title={st.orgTitle} />}
        <CardBody className={SEC_BODY}>
          <Skeleton className="h-32 w-full" />
        </CardBody>
      </Card>
    )
  }
  if (query.isError) {
    return (
      <Card>
        {scope === 'org' && <CardHeader className={SEC_HEAD} title={st.orgTitle} />}
        <CardBody className={SEC_BODY}>
          <ErrorState error={query.error} onRetry={() => void query.refetch()} />
        </CardBody>
      </Card>
    )
  }

  const data = query.data
  const backends: StaticStorageBackend[] = ['local', 'internal_s3', 'external_s3']
  const prepareMsg = formatPrepareMessage(t, prepare)

  return (
    <Card data-testid={`static-storage-${scope}`}>
      <CardHeader
        className={SEC_HEAD}
        title={
          scope === 'org' ? (
            <span className="flex flex-wrap items-center gap-2">
              <HardDrive className="size-4 text-description" />
              <span>{st.orgTitle}</span>
              <Badge tone={data.overridden ? 'ok' : 'neutral'}>
                {data.overridden ? st.overriddenBadge : st.inheritedBadge}
              </Badge>
            </span>
          ) : undefined
        }
        description={scope === 'platform' ? st.platformHint : st.orgHint}
      />
      <form
        onSubmit={(e) => {
          e.preventDefault()
          save.mutate()
        }}
      >
        <CardBody className={cn(SEC_BODY, 'flex flex-col gap-5')}>
          {prepareMsg && <Callout tone="info">{prepareMsg}</Callout>}

          <div>
            <div className="mb-2 text-sm font-medium text-title">{st.backendLabel}</div>
            <div role="radiogroup" aria-label={st.backendLabel} className="grid gap-2 sm:grid-cols-3">
              {backends.map((b) => {
                const active = form.backend === b
                return (
                  <button
                    key={b}
                    type="button"
                    role="radio"
                    aria-checked={active}
                    disabled={!canEdit}
                    onClick={() =>
                      setForm((prev) => ({
                        ...prev,
                        backend: b,
                        ...(b === 'internal_s3'
                          ? { bucket: prev.bucket || DEFAULT_STATIC_BUCKET, autoEnableStorage: true }
                          : {}),
                      }))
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
                      <span className="block text-sm font-medium text-title">{st.backends[b].name}</span>
                      <span className="mt-0.5 block font-desc text-xs text-description">{st.backends[b].hint}</span>
                    </span>
                  </button>
                )
              })}
            </div>
          </div>

          {form.backend === 'internal_s3' && (
            <div className="flex flex-col gap-4">
              <div className="grid gap-4 sm:grid-cols-2">
                {scope === 'platform' && me.orgs.length > 1 && (
                  <Field label={st.orgSelect} htmlFor={`ss-${scope}-org`}>
                    <NativeSelect
                      id={`ss-${scope}-org`}
                      disabled={!canEdit}
                      value={targetOrg}
                      onChange={(e) => setForm((prev) => ({ ...prev, orgId: e.target.value, projectId: '' }))}
                    >
                      {me.orgs.map((m) => (
                        <option key={m.org.id} value={m.org.id}>
                          {m.org.name}
                        </option>
                      ))}
                    </NativeSelect>
                  </Field>
                )}
                <Field label={st.projectSelect} htmlFor={`ss-${scope}-project`}>
                  {projectList.length > 0 ? (
                    <NativeSelect
                      id={`ss-${scope}-project`}
                      disabled={!canEdit}
                      value={form.projectId}
                      onChange={(e) => setForm((prev) => ({ ...prev, projectId: e.target.value }))}
                    >
                      <option value="" disabled>
                        {st.projectSelectPlaceholder}
                      </option>
                      {projectList.map((p) => (
                        <option key={p.id} value={p.id}>
                          {p.name}
                        </option>
                      ))}
                    </NativeSelect>
                  ) : (
                    <p className="font-desc text-sm text-description">{st.noProjects}</p>
                  )}
                </Field>
                <Field label={st.prefix} htmlFor={`ss-${scope}-prefix`}>
                  <Input
                    id={`ss-${scope}-prefix`}
                    disabled={!canEdit}
                    value={form.prefix}
                    placeholder={st.prefixPlaceholder}
                    onChange={(e) => setForm((prev) => ({ ...prev, prefix: e.target.value }))}
                    className="font-mono"
                  />
                </Field>
              </div>

              {form.projectId && (
                <InternalS3BucketPicker
                  org={targetOrg}
                  projectId={form.projectId}
                  bucket={form.bucket}
                  onBucketChange={(bucket) => setForm((prev) => ({ ...prev, bucket }))}
                  autoEnable={form.autoEnableStorage}
                  onAutoEnableChange={(autoEnableStorage) => setForm((prev) => ({ ...prev, autoEnableStorage }))}
                  disabled={!canEdit}
                  idPrefix={`ss-${scope}-s3`}
                />
              )}
            </div>
          )}

          {form.backend === 'external_s3' && (
            <div className="grid gap-4 sm:grid-cols-2">
              <div className="sm:col-span-2">
                <Field label={st.endpoint} hint={st.endpointHint} htmlFor={`ss-${scope}-endpoint`}>
                  <Input
                    id={`ss-${scope}-endpoint`}
                    disabled={!canEdit}
                    value={form.endpoint}
                    placeholder={st.endpointPlaceholder}
                    onChange={(e) => setForm((prev) => ({ ...prev, endpoint: e.target.value }))}
                    className="font-mono"
                  />
                </Field>
              </div>
              <Field label={st.bucketLabel} htmlFor={`ss-${scope}-ext-bucket`}>
                <Input
                  id={`ss-${scope}-ext-bucket`}
                  disabled={!canEdit}
                  value={form.bucket}
                  placeholder={st.bucketPlaceholder}
                  onChange={(e) => setForm((prev) => ({ ...prev, bucket: e.target.value }))}
                  className="font-mono"
                />
              </Field>
              <Field label={st.region} htmlFor={`ss-${scope}-region`}>
                <Input
                  id={`ss-${scope}-region`}
                  disabled={!canEdit}
                  value={form.region}
                  placeholder={st.regionPlaceholder}
                  onChange={(e) => setForm((prev) => ({ ...prev, region: e.target.value }))}
                  className="font-mono"
                />
              </Field>
              <Field label={st.accessKey} htmlFor={`ss-${scope}-ak`}>
                <Input
                  id={`ss-${scope}-ak`}
                  disabled={!canEdit}
                  value={form.accessKey}
                  onChange={(e) => setForm((prev) => ({ ...prev, accessKey: e.target.value }))}
                  className="font-mono"
                />
              </Field>
              <Field
                label={st.secretKey}
                hint={data.has_secret && data.secret_last4 ? st.secretKeyHintSaved(data.secret_last4) : st.secretKeyHintNew}
                htmlFor={`ss-${scope}-sk`}
              >
                <Input
                  id={`ss-${scope}-sk`}
                  type="password"
                  autoComplete="new-password"
                  disabled={!canEdit}
                  value={form.secretKey}
                  placeholder={data.has_secret && data.secret_last4 ? `••••••••${data.secret_last4}` : ''}
                  onChange={(e) => setForm((prev) => ({ ...prev, secretKey: e.target.value }))}
                  className="font-mono"
                />
              </Field>
              <Field label={st.prefix} htmlFor={`ss-${scope}-ext-prefix`}>
                <Input
                  id={`ss-${scope}-ext-prefix`}
                  disabled={!canEdit}
                  value={form.prefix}
                  placeholder={st.prefixPlaceholder}
                  onChange={(e) => setForm((prev) => ({ ...prev, prefix: e.target.value }))}
                  className="font-mono"
                />
              </Field>
            </div>
          )}

          <div className="sm:max-w-xs">
            <Field label={st.retainCount} hint={st.retainCountHint} htmlFor={`ss-${scope}-retain`}>
              <Input
                id={`ss-${scope}-retain`}
                type="number"
                min={1}
                max={50}
                disabled={!canEdit}
                value={form.retainCount}
                onChange={(e) => setForm((prev) => ({ ...prev, retainCount: e.target.value }))}
              />
            </Field>
          </div>
        </CardBody>

        {canEdit && (
          <CardFooter className={SEC_FOOT}>
            <div>
              {scope === 'org' && data.overridden && (
                <Button
                  type="button"
                  size="sm"
                  variant="ghost"
                  loading={reset.isPending}
                  onClick={() => reset.mutate()}
                >
                  <RotateCcw />
                  {st.resetToDefault}
                </Button>
              )}
            </div>
            <div className="flex shrink-0 gap-2">
              <Button
                type="button"
                size="sm"
                variant="ghost"
                onClick={() => {
                  setForm(toState(data, org))
                  setPrepare(undefined)
                }}
              >
                {t.common.cancel}
              </Button>
              <Button type="submit" size="sm" variant="primary" loading={save.isPending}>
                {t.common.save}
              </Button>
            </div>
          </CardFooter>
        )}
      </form>
    </Card>
  )
}

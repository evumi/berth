import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { FileCode2, KeyRound, Plus, RefreshCw, Trash2, Upload } from 'lucide-react'
import { fmtDateTime, useLang, useT } from '@/i18n'
import { useOTelSentryText } from '@/i18n/otel-sentry'
import { api } from '@/lib/api'
import { otelAPI } from '@/lib/otel'
import { qk } from '@/lib/queries'
import { CopyButton, ErrorState, Mono, Segmented } from '@/components/common'
import { SEC_BODY, SEC_HEAD } from '@/components/project-settings'
import { toastError } from '@/components/toast-error'
import { canEditArchitecture, useEffectiveProjectRole } from '@/components/shell'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardHeader } from '@/components/ui/card'
import { Skeleton, toast } from '@/components/ui/feedback'
import { Field, Input } from '@/components/ui/input'

function fmtBytes(n: number): string {
  if (n < 1024) return `${n} B`
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KiB`
  return `${(n / (1024 * 1024)).toFixed(2)} MiB`
}

type SentrySDKTab = 'nextjs' | 'browser' | 'python' | 'go'

function sdkSnippet(sdk: SentrySDKTab, dsn: string): string {
  switch (sdk) {
    case 'nextjs':
      return `import * as Sentry from "@sentry/nextjs";\nSentry.init({ dsn: process.env.SENTRY_DSN || "${dsn}" });`
    case 'browser':
      return `import * as Sentry from "@sentry/browser";\nSentry.init({ dsn: "${dsn}" });`
    case 'python':
      return `import sentry_sdk\nsentry_sdk.init(dsn="${dsn}")`
    case 'go':
      return `sentry.Init(sentry.ClientOptions{Dsn: "${dsn}"})`
  }
}

export function ServiceSentrySourceMapsPanel({
  org,
  projectId,
  serviceId,
  environmentId,
}: {
  org: string
  projectId: string
  serviceId: string
  environmentId: string
}) {
  const T = useT()
  const lang = useLang()
  const t = useOTelSentryText()
  const qc = useQueryClient()
  const canEdit = canEditArchitecture(useEffectiveProjectRole(org, projectId))

  const dsnKey = ['org', org, 'otel-sentry-dsn', serviceId, environmentId] as const
  const smKey = ['org', org, 'otel-sourcemaps', serviceId] as const

  // Keep plaintext DSN strictly in temporary component state, never in shared query cache (AGENTS.md rule 3).
  const [revealedDSN, setRevealedDSN] = React.useState<string | null>(null)
  const scopeKey = `${org}:${serviceId}:${environmentId}`
  const scopeRef = React.useRef(scopeKey)
  scopeRef.current = scopeKey
  React.useEffect(() => {
    setRevealedDSN(null)
    return () => setRevealedDSN(null)
  }, [org, serviceId, environmentId])

  const dsnQuery = useQuery({
    queryKey: dsnKey,
    gcTime: 0,
    staleTime: 0,
    queryFn: async () => {
      const v = await otelAPI.serviceSentryDSN(org, serviceId, environmentId)
      if (scopeRef.current === scopeKey) {
        setRevealedDSN(v.dsn ?? null)
      }
      return { ...v, dsn: undefined }
    },
  })
  const smQuery = useQuery({
    queryKey: smKey,
    queryFn: () => otelAPI.serviceSourceMaps(org, serviceId),
  })

  const createDSN = useMutation({
    mutationFn: () => otelAPI.createServiceSentryDSN(org, serviceId, environmentId),
    onSuccess: (v) => {
      setRevealedDSN(v.dsn ?? null)
      qc.setQueryData(dsnKey, { ...v, dsn: undefined })
      toast(t.dsnCreated)
    },
    onError: (e) => toastError(T, e),
  })

  const deleteDSN = useMutation({
    mutationFn: () => otelAPI.deleteServiceSentryDSN(org, serviceId, environmentId),
    onSuccess: () => {
      setRevealedDSN(null)
      qc.setQueryData(dsnKey, { enabled: false })
      toast(t.dsnRevoked)
    },
    onError: (e) => toastError(T, e),
  })

  const injectEnv = useMutation({
    mutationFn: (value: string) =>
      api.putVariables(org, environmentId, [{ service_id: serviceId, key: 'SENTRY_DSN', value }]),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: qk.variables(org, environmentId) })
      toast(t.dsnInjected)
    },
    onError: (e) => toastError(T, e),
  })

  const [sdkTab, setSdkTab] = React.useState<SentrySDKTab>('nextjs')
  const [release, setRelease] = React.useState('')
  const [filePath, setFilePath] = React.useState('')
  const [mapText, setMapText] = React.useState('')
  const [mapFileName, setMapFileName] = React.useState('')
  const fileRef = React.useRef<HTMLInputElement>(null)

  React.useEffect(() => {
    setRelease('')
    setFilePath('')
    setMapText('')
    setMapFileName('')
    if (fileRef.current) fileRef.current.value = ''
  }, [org, serviceId])

  const uploadSM = useMutation({
    mutationFn: () =>
      otelAPI.uploadServiceSourceMaps(org, serviceId, {
        release: release.trim(),
        files: [{ path: filePath.trim(), map: mapText }],
      }),
    onSuccess: () => {
      setFilePath('')
      setMapText('')
      setMapFileName('')
      void qc.invalidateQueries({ queryKey: smKey })
      toast(t.smUploaded)
    },
    onError: (e) => toastError(T, e),
  })

  const deleteSM = useMutation({
    mutationFn: (id: string) => otelAPI.deleteServiceSourceMap(org, serviceId, id),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: smKey })
      toast(t.smDeleted)
    },
    onError: (e) => toastError(T, e),
  })

  const dsn = dsnQuery.data
  const activeDSN = dsn?.enabled ? revealedDSN : null
  const maps = smQuery.data?.items ?? []
  const snippet = activeDSN ? sdkSnippet(sdkTab, activeDSN) : ''

  return (
    <div className="grid gap-5 lg:grid-cols-2" data-testid="otel-sentry-panel">
      <Card>
        <CardHeader
          className={SEC_HEAD}
          icon={<KeyRound />}
          title={t.dsnTitle}
          description={t.dsnDescription}
          actions={
            dsnQuery.isSuccess ? (
              <Badge tone={dsn?.enabled ? 'ok' : 'neutral'}>
                {dsn?.enabled ? t.dsnConfigured : t.dsnOff}
              </Badge>
            ) : undefined
          }
        />
        <CardBody className={`${SEC_BODY} flex flex-col gap-4`}>
          {dsnQuery.isPending ? (
            <Skeleton className="h-16 w-full rounded-lg" />
          ) : dsnQuery.isError ? (
            <ErrorState error={dsnQuery.error} onRetry={() => dsnQuery.refetch()} />
          ) : dsn?.enabled ? (
            <>
              {activeDSN ? (
                <div className="flex flex-col gap-2">
                  <span className="font-desc text-xs text-description">{t.dsnLabel}</span>
                  <div className="flex items-center gap-2 rounded-lg border border-border-light bg-fill-weak px-3 py-2">
                    <Mono className="min-w-0 flex-1 truncate text-xs text-title" data-testid="sentry-dsn-value">{activeDSN}</Mono>
                    <CopyButton value={activeDSN} />
                  </div>
                  {dsn.project_num != null && (
                    <span className="font-desc text-xs text-description">
                      {t.dsnProjectNum}: <Mono className="text-xs text-body">{dsn.project_num}</Mono>
                    </span>
                  )}
                </div>
              ) : (
                <div className="flex flex-col gap-1.5">
                  {dsn.dsn_masked && (
                    <Mono className="rounded-lg border border-border-light bg-fill-weak px-3 py-2 text-xs text-subtitle">
                      {dsn.dsn_masked}
                    </Mono>
                  )}
                  <p className="font-desc text-sm text-description">{t.dsnViewerNote}</p>
                </div>
              )}
              {canEdit && (
                <div className="flex flex-wrap items-center gap-2">
                  {activeDSN && (
                    <Button
                      type="button"
                      size="sm"
                      variant="primary"
                      loading={injectEnv.isPending}
                      onClick={() => injectEnv.mutate(activeDSN)}
                    >
                      <Plus />
                      {t.dsnInjectEnv}
                    </Button>
                  )}
                  <Button type="button" size="sm" loading={createDSN.isPending} onClick={() => createDSN.mutate()}>
                    <RefreshCw />
                    {t.dsnRotate}
                  </Button>
                  <Button
                    type="button"
                    size="sm"
                    variant="danger-ghost"
                    loading={deleteDSN.isPending}
                    onClick={() => deleteDSN.mutate()}
                  >
                    <Trash2 />
                    {t.dsnRevoke}
                  </Button>
                </div>
              )}
              {snippet && (
                <div className="flex flex-col gap-2 border-t border-border-light pt-3">
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <span className="font-desc text-xs font-medium text-description">{t.dsnQuickstart}</span>
                    <Segmented<SentrySDKTab>
                      size="sm"
                      aria-label={t.dsnQuickstart}
                      value={sdkTab}
                      onChange={setSdkTab}
                      options={[
                        { value: 'nextjs', label: 'Next.js' },
                        { value: 'browser', label: 'Browser' },
                        { value: 'python', label: 'Python' },
                        { value: 'go', label: 'Go' },
                      ]}
                    />
                  </div>
                  <div className="relative rounded-lg border border-border-light bg-fill-weak p-3 pr-10">
                    <pre className="overflow-x-auto font-mono text-xs leading-relaxed text-title">{snippet}</pre>
                    <CopyButton value={snippet} className="absolute top-2 right-2" />
                  </div>
                </div>
              )}
            </>
          ) : (
            <div className="flex flex-col items-start gap-3">
              <p className="font-desc text-sm text-description">{t.dsnEmpty}</p>
              {canEdit && (
                <Button type="button" size="sm" variant="primary" loading={createDSN.isPending} onClick={() => createDSN.mutate()} data-testid="generate-sentry-dsn">
                  <KeyRound />
                  {t.dsnGenerate}
                </Button>
              )}
            </div>
          )}
        </CardBody>
      </Card>

      <Card>
        <CardHeader className={SEC_HEAD} icon={<FileCode2 />} title={t.smTitle} description={t.smDescription} />
        <CardBody className={`${SEC_BODY} flex flex-col gap-4`}>
          {canEdit && (
            <form
              className="flex flex-col gap-3 rounded-lg border border-border-light bg-fill-weak p-3.5"
              onSubmit={(e) => {
                e.preventDefault()
                uploadSM.mutate()
              }}
            >
              <div className="grid gap-3 sm:grid-cols-2">
                <Field label={t.smRelease} htmlFor="sm-release">
                  <Input
                    id="sm-release"
                    className="font-mono"
                    placeholder={t.smReleasePlaceholder}
                    value={release}
                    onChange={(e) => setRelease(e.target.value)}
                  />
                </Field>
                <Field label={t.smFilePath} htmlFor="sm-path">
                  <Input
                    id="sm-path"
                    className="font-mono"
                    placeholder={t.smFilePathPlaceholder}
                    value={filePath}
                    onChange={(e) => setFilePath(e.target.value)}
                  />
                </Field>
              </div>
              <div className="flex flex-wrap items-center justify-between gap-2">
                <div className="flex items-center gap-2">
                  <input
                    ref={fileRef}
                    type="file"
                    accept=".map,application/json"
                    className="hidden"
                    onChange={async (e) => {
                      const f = e.target.files?.[0]
                      e.target.value = ''
                      if (!f) return
                      if (f.size > 12 * 1024 * 1024) {
                        toast('Source map file exceeds 12 MiB limit', 'danger')
                        return
                      }
                      setMapFileName(f.name)
                      setMapText(await f.text())
                      if (!filePath.trim()) {
                        setFilePath('/' + f.name.replace(/\.map$/i, ''))
                      }
                    }}
                  />
                  <Button type="button" size="sm" onClick={() => fileRef.current?.click()}>
                    <Upload />
                    {mapFileName || t.smFile}
                  </Button>
                </div>
                <Button
                  type="submit"
                  size="sm"
                  variant="primary"
                  disabled={!release.trim() || !filePath.trim() || !mapText.trim()}
                  loading={uploadSM.isPending}
                >
                  {t.smUpload}
                </Button>
              </div>
            </form>
          )}

          {smQuery.isPending ? (
            <Skeleton className="h-16 w-full rounded-lg" />
          ) : smQuery.isError ? (
            <ErrorState error={smQuery.error} onRetry={() => smQuery.refetch()} />
          ) : maps.length === 0 ? (
            <div className="flex flex-col gap-2">
              <p className="font-desc text-sm text-description">{t.smEmpty}</p>
              <div className="flex items-center gap-2 rounded-lg border border-border-light bg-fill-weak px-3 py-2">
                <Mono className="min-w-0 flex-1 truncate text-xs text-subtitle">{t.smCliHint(serviceId)}</Mono>
                <CopyButton value={t.smCliHint(serviceId)} />
              </div>
            </div>
          ) : (
            <ul className="divide-y divide-border-light border-y border-border-light">
              {maps.map((m) => (
                <li key={m.id} className="flex flex-wrap items-center justify-between gap-2 py-2.5 text-sm">
                  <div className="min-w-0 flex-1">
                    <div className="flex flex-wrap items-center gap-2">
                      <Mono className="truncate text-xs font-medium text-title">{m.file_path}</Mono>
                      <Badge tone="neutral">{m.release}</Badge>
                    </div>
                    <p className="font-desc text-xs text-description">
                      {fmtBytes(m.size_bytes)} · {fmtDateTime(lang, m.created_at)}
                    </p>
                  </div>
                  {canEdit && (
                    <Button
                      type="button"
                      size="sm"
                      variant="danger-ghost"
                      disabled={deleteSM.isPending}
                      onClick={() => deleteSM.mutate(m.id)}
                    >
                      <Trash2 />
                      {t.smDelete}
                    </Button>
                  )}
                </li>
              ))}
            </ul>
          )}
        </CardBody>
      </Card>
    </div>
  )
}

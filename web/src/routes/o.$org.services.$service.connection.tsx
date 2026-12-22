import * as React from 'react'
import { Link, createFileRoute } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Eye, EyeOff, Globe, Info, KeyRound, Link2, Network, PenLine, Plus, Server, ShieldCheck, Trash2, Unlink, X } from 'lucide-react'
import { ApiError, api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { DatabaseConnection, DatabaseCredentials, DatabaseKind, DatabaseView, ExternalAccessResult, PreviewDatabaseMode } from '@/lib/types'
import { PASSWORD_PLACEHOLDER, isOpenCidr, isValidCidr, localizeUrlTemplate, maskUrlTemplate, reservedPort } from '@/lib/dbconn'
import { fmtDateTime, useLang, useT } from '@/i18n'
import { toastError } from '@/components/toast-error'
import { can, useMe, useOrgRole } from '@/components/shell'
import { useServiceEnv } from '@/components/service-ctx'
import { CopyButton, ErrorState, Mono, Segmented } from '@/components/common'
import { ConfirmDialog } from '@/components/confirm'
import { SEC_BODY, SEC_FOOT, SEC_HEAD } from '@/components/project-settings'
import { SourceIcon } from '@/components/source'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardFooter, CardHeader } from '@/components/ui/card'
import { Field, Input, NativeSelect } from '@/components/ui/input'
import { Switch, Tooltip } from '@/components/ui/menu'
import { Callout, EmptyState, Skeleton, toast } from '@/components/ui/feedback'
import { cn } from '@/lib/utils'
import { isReplicableDatabase } from '@/lib/database-cluster'
import { platformCertGate } from '@/lib/platform-cert'

export const Route = createFileRoute('/o/$org/services/$service/connection')({
  component: ConnectionTab,
})

/** Revealed credentials are dropped after this long without a new reveal. */
const REVEAL_TTL_MS = 5 * 60_000

type Creds = {
  /** The revealed credentials, or null. Never stored in the query cache. */
  value: DatabaseCredentials | null
  /** Fetches (once) and returns them; undefined on error (already toasted). */
  get: () => Promise<DatabaseCredentials | undefined>
  /** The environment has no credentials yet (409). */
  missing: boolean
  /** Members and owners only. */
  allowed: boolean
}

/**
 * The database's credentials, revealed on demand (POST .../connection/reveal, audited). They live
 * in this component's state only: cleared when the environment or the external address changes,
 * on unmount, and after REVEAL_TTL_MS.
 */
function useCredentials(org: string, serviceId: string, envId: string, scope: string, allowed: boolean): Creds {
  const t = useT()
  // Tagged with the scope they were revealed for: a value from another scope is never shown,
  // not even for the one render before an effect could clear it.
  const [state, setState] = React.useState<{ scope: string; value: DatabaseCredentials | null; missing: boolean }>({ scope, value: null, missing: false })
  const value = state.scope === scope ? state.value : null
  const missing = state.scope === scope && state.missing
  const pending = React.useRef<{ scope: string; promise: Promise<DatabaseCredentials | undefined> } | null>(null)
  const current = React.useRef(scope)
  React.useEffect(() => {
    current.current = scope
    // Drop the old scope's password from memory too.
    setState((s) => (s.scope === scope ? s : { scope, value: null, missing: false }))
  }, [scope])
  React.useEffect(() => {
    if (!value) return
    const clear = () => setState((s) => (s.value === value ? { ...s, value: null } : s))
    const id = setTimeout(clear, REVEAL_TTL_MS)
    const onVisibility = () => {
      if (document.visibilityState === 'hidden') clear()
    }
    document.addEventListener('visibilitychange', onVisibility)
    return () => {
      clearTimeout(id)
      document.removeEventListener('visibilitychange', onVisibility)
    }
  }, [value])
  const get = React.useCallback(async () => {
    if (value) return value
    if (pending.current?.scope === scope) return pending.current.promise
    const at = scope
    const promise: Promise<DatabaseCredentials | undefined> = api
      .revealCredentials(org, serviceId, envId)
      .then(
        (c) => {
          if (current.current !== at) return undefined
          setState({ scope: at, value: c, missing: false })
          return c
        },
        (e) => {
          // A late answer for an environment the page has left is not this page's problem.
          if (current.current !== at) return undefined
          if (e instanceof ApiError && e.status === 409) setState({ scope: at, value: null, missing: true })
          else toastError(t, e)
          return undefined
        },
      )
      .finally(() => {
        if (pending.current?.promise === promise) pending.current = null
      })
    pending.current = { scope: at, promise }
    return promise
  }, [value, scope, org, serviceId, envId, t])
  return { value, get, missing, allowed }
}

function ConnectionTab() {
  const t = useT()
  const { org, svc, env } = useServiceEnv()
  const qc = useQueryClient()
  const role = useOrgRole(org)
  const canWrite = can(role, 'member')
  const isDb = svc.source.type === 'database'
  const links = useQuery({ ...q.links(org, svc.id), enabled: isDb })
  const conn = useQuery({ ...q.connection(org, svc.id, env.id), enabled: isDb })
  const services = useQuery(q.services(org, svc.project_id))
  const [pick, setPick] = React.useState('')
  const [unlinking, setUnlinking] = React.useState<string | null>(null)
  // Kept here: the external card remounts with the saved state after a save.
  const [saved, setSaved] = React.useState<ExternalAccessResult | null>(null)
  const ext = conn.data?.external
  const creds = useCredentials(org, svc.id, env.id, `${env.id}|${ext?.enabled}|${ext?.host}|${ext?.port}|${ext?.tls}`, canWrite)

  const add = useMutation({
    mutationFn: (target: string) => api.addLink(org, svc.id, target),
    onSuccess: (v) => {
      qc.setQueryData(qk.links(org, svc.id), v)
      setPick('')
      toast(t.db.linked((v.link_variables ?? [v.url_variable]).join(', ')))
    },
    onError: (e) => toastError(t, e),
  })
  const remove = useMutation({
    mutationFn: (target: string) => api.deleteLink(org, svc.id, target),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: qk.links(org, svc.id) })
      setUnlinking(null)
    },
    onError: (e) => toastError(t, e),
  })

  if (!isDb) return <EmptyState icon={Network} title={t.db.notDatabase} />
  if (links.isError) return <ErrorState error={links.error} onRetry={() => links.refetch()} />
  if (conn.isError) return <ErrorState error={conn.error} onRetry={() => conn.refetch()} />

  const others = (services.data?.items ?? []).filter((s) => s.id !== svc.id && s.source.type !== 'database')
  const linked = links.data?.link_to ?? []
  // Every variable a linked service gets (libSQL: URL and token).
  const linkVars = links.data?.link_variables ?? conn.data?.internal.link_variables
  const urlKey = linkVars?.join(', ') ?? links.data?.url_variable ?? conn.data?.internal.url_variable ?? ''
  const nameOf = (id: string) => others.find((s) => s.id === id)?.name ?? services.data?.items.find((s) => s.id === id)?.name ?? id
  const kind = (svc.source.database_kind ?? 'postgres') as DatabaseKind
  const rolling = isReplicableDatabase(svc) && svc.replicas >= (kind === 'mongodb' ? 3 : 2)

  return (
    <div className="grid items-start gap-8 lg:grid-cols-[minmax(0,1fr)_340px]">
      <div className="flex min-w-0 flex-col gap-6">
        {conn.data ? <InternalCard org={org} serviceId={svc.id} envId={env.id} envKind={env.kind} kind={kind} conn={conn.data} creds={creds} /> : <CardSkeleton />}
        {conn.data ? (
          <ExternalCard
            key={JSON.stringify(conn.data.external)}
            org={org}
            serviceId={svc.id}
            kind={kind}
            conn={conn.data}
            canWrite={canWrite}
            creds={creds}
            result={saved}
            onSaved={(r) => {
              setSaved(r)
              qc.setQueryData(qk.connection(org, svc.id, r.connection.environment_id), r.connection)
              if (r.redeploy.queued) void qc.invalidateQueries({ queryKey: ['org', org, 'service', svc.id] })
            }}
          />
        ) : (
          <CardSkeleton />
        )}
      </div>

      <div className="flex flex-col gap-6 lg:border-l lg:border-border-light lg:pl-6">
        <Callout tone={rolling ? 'info' : 'warn'} title={rolling ? t.db.rollingTitle : t.db.statefulTitle}>
          {rolling ? t.db.rollingBody : isReplicableDatabase(svc) ? t.db.clusterCreateHint : t.db.statefulBody}
        </Callout>
        {links.data && (
          <PreviewModeCard org={org} serviceId={svc.id} view={links.data} canEdit={can(role, 'owner')} onSaved={(v) => qc.setQueryData(qk.links(org, svc.id), v)} />
        )}
        {links.data && (kind === 'postgres' || kind === 'redis') && (
          <OrgShareCard
            org={org}
            serviceId={svc.id}
            kind={kind}
            view={links.data}
            canEdit={can(role, 'owner')}
            canUnlink={canWrite}
            onSaved={(v) => qc.setQueryData(qk.links(org, svc.id), v)}
          />
        )}
        <Card className="border-t border-border-light pt-6">
          <CardHeader className={SEC_HEAD} icon={<Link2 />} title={t.db.linksTitle} description={urlKey ? t.db.linksSubtitle(urlKey) : undefined} />
          {links.isPending ? (
            <CardBody className={SEC_BODY}>
              <Skeleton className="h-4 w-40" />
            </CardBody>
          ) : (
            <>
              {linked.length === 0 ? (
                <CardBody className={SEC_BODY}>
                  <p className="font-desc text-sm text-description">{t.db.noLinks}</p>
                </CardBody>
              ) : (
                <ul className="mt-3 divide-y divide-border-light border-t border-border-light">
                  {linked.map((id) => {
                    const s = services.data?.items.find((x) => x.id === id)
                    return (
                      <li key={id} className="flex min-h-12 items-center gap-3 py-2">
                        {s ? <SourceIcon service={s} className="size-7" /> : <Link2 className="size-4 text-description" />}
                        <Link to="/o/$org/services/$service" params={{ org, service: id }} className="min-w-0 flex-1 truncate rounded-xs text-base font-medium text-title hover:underline hover:underline-offset-4">
                          {nameOf(id)}
                        </Link>
                        {canWrite && (id === svc.owner_service_id ? (
                          // The service this database was created with keeps its link.
                          <span title={t.db.unlinkLocked}>
                            <Button size="icon-sm" variant="danger-ghost" disabled aria-label={t.db.unlinkLocked}>
                              <Unlink />
                            </Button>
                          </span>
                        ) : (
                          <Button size="icon-sm" variant="danger-ghost" aria-label={`${t.db.unlink} ${nameOf(id)}`} onClick={() => setUnlinking(id)}>
                            <Unlink />
                          </Button>
                        ))}
                      </li>
                    )
                  })}
                </ul>
              )}
              {canWrite && (
                <div className="mt-3 flex items-center gap-2 border-t border-border-light pt-3">
                  <NativeSelect inputSize="md" value={pick} onChange={(e) => setPick(e.target.value)} className="min-w-0 flex-1" aria-label={t.db.linkPick}>
                    <option value="">{t.db.linkPick}</option>
                    {others
                      .filter((s) => !linked.includes(s.id))
                      .map((s) => (
                        <option key={s.id} value={s.id}>
                          {s.name}
                        </option>
                      ))}
                  </NativeSelect>
                  <Button disabled={!pick} loading={add.isPending} onClick={() => add.mutate(pick)}>
                    {t.db.link}
                  </Button>
                </div>
              )}
            </>
          )}
        </Card>
      </div>

      <ConfirmDialog
        open={!!unlinking}
        onOpenChange={(o) => !o && setUnlinking(null)}
        title={t.db.unlinkTitle(unlinking ? nameOf(unlinking) : '')}
        body={t.db.unlinkBody(urlKey)}
        confirmLabel={
          <>
            <Trash2 />
            {t.db.unlink}
          </>
        }
        danger
        loading={remove.isPending}
        onConfirm={() => unlinking && remove.mutate(unlinking)}
      />
    </div>
  )
}

function CardSkeleton() {
  return (
    <Card>
      <CardBody className="flex flex-col gap-3 py-5">
        <Skeleton className="h-4 w-40" />
        <Skeleton className="h-9 w-full" />
      </CardBody>
    </Card>
  )
}

const MASK = '•'.repeat(16)

/**
 * One read-only value with its actions inside a pill, like a read-only input. A secret value is
 * masked until the eye is pressed; `secret.get` fetches it then.
 */
function CredField({
  label,
  value,
  secret,
  copy,
  extra,
  hint,
  className,
  testId,
}: {
  label: string
  /** Shown as is (or while a secret is hidden: its masked form). */
  value: string
  secret?: { get: () => Promise<string | undefined>; revealed?: string; allowed: boolean }
  /** What the copy button copies; omitted: no copy button. */
  copy?: string | (() => Promise<string | undefined>)
  extra?: React.ReactNode
  hint?: React.ReactNode
  className?: string
  testId?: string
}) {
  const t = useT()
  const id = React.useId()
  const [shown, setShown] = React.useState(false)
  const [busy, setBusy] = React.useState(false)
  const visible = secret && shown && secret.revealed !== undefined
  // Hidden again when the revealed value is dropped (environment switch, TTL).
  React.useEffect(() => {
    if (secret && secret.revealed === undefined && !busy) setShown(false)
  }, [secret, busy])
  async function toggle() {
    if (!secret) return
    if (shown) return setShown(false)
    setBusy(true)
    try {
      if ((await secret.get()) !== undefined) setShown(true)
    } finally {
      setBusy(false)
    }
  }
  const text = visible ? secret.revealed! : value
  return (
    <div className={cn('flex min-w-0 flex-col gap-1.5', className)} data-testid={testId}>
      <span id={id} className="text-sm font-medium text-subtitle">
        {label}
      </span>
      <div
        role="group"
        aria-labelledby={id}
        className="flex h-9 min-w-0 items-center gap-0.5 rounded-full border border-border-light bg-fill-weak pl-3.5 pr-0.5"
      >
        <span className={cn('min-w-0 flex-1 truncate font-mono text-sm', secret && !visible ? 'tracking-wider text-description' : 'text-title')} data-secret={secret ? (visible ? 'shown' : 'hidden') : undefined}>
          {text}
        </span>
        {secret?.allowed && (
          <Tooltip content={shown ? t.dbConn.hide : t.dbConn.show}>
            <Button type="button" size="icon-sm" variant="ghost" loading={busy} aria-pressed={shown} aria-label={`${shown ? t.dbConn.hide : t.dbConn.show} ${label}`} onClick={toggle}>
              {!busy && (shown ? <EyeOff /> : <Eye />)}
            </Button>
          </Tooltip>
        )}
        {copy !== undefined && <CopyButton value={copy} ariaLabel={`${t.common.copy} ${label}`} />}
        {extra}
      </div>
      {hint && <p className="font-desc text-xs text-description">{hint}</p>}
    </div>
  )
}

function InternalCard({
  org,
  serviceId,
  envId,
  envKind,
  kind,
  conn,
  creds,
}: {
  org: string
  serviceId: string
  envId: string
  envKind: string
  kind: DatabaseKind
  conn: DatabaseConnection
  creds: Creds
}) {
  const t = useT()
  const i = conn.internal
  const c = creds.value
  const secretGet = (pick: (c: DatabaseCredentials) => string) => async () => {
    const v = await creds.get()
    return v ? pick(v) : undefined
  }
  // Redis has no database name to choose and MongoDB's is the auth database: not shown.
  const hasDatabase = kind === 'postgres' || kind === 'mysql'
  // libSQL has no user: the auth token is the credential, and its URL carries none.
  const token = kind === 'libsql'
  const plainUrl = !i.url_template.includes(PASSWORD_PLACEHOLDER)
  const linkVars = i.link_variables ?? (i.url_variable ? [i.url_variable] : [])
  if (i.ready === false) return (
    <Card data-testid="db-internal">
      <CardHeader className={SEC_HEAD} icon={<KeyRound />} title={t.dbConn.internalTitle} />
      <CardBody className={SEC_BODY}><Callout tone="info">{t.dbConn.notReady}</Callout></CardBody>
    </Card>
  )
  return (
    <Card data-testid="db-internal">
      <CardHeader className={SEC_HEAD} icon={<KeyRound />} title={t.dbConn.internalTitle} description={t.dbConn.internalSubtitle} />
      <CardBody className={cn(SEC_BODY, 'flex flex-col gap-4 pb-4')}>
        {creds.missing && <Callout tone="info">{envKind === 'preview' ? t.db.credsPreview : t.dbConn.noCredentials}</Callout>}
        <div className="grid grid-cols-1 gap-x-5 gap-y-4 sm:grid-cols-2">
          {!token && <CredField label={t.dbConn.user} value={c?.user || i.user} copy={c?.user || i.user} />}
          {hasDatabase && <CredField label={t.dbConn.database} value={c?.database || i.database} copy={c?.database || i.database} />}
          <CredField
            label={token ? t.dbConn.authToken : t.dbConn.password}
            testId="db-password"
            value={MASK}
            secret={{ get: secretGet((x) => x.password), revealed: c?.password, allowed: creds.allowed }}
            copy={creds.allowed ? secretGet((x) => x.password) : undefined}
            extra={
              creds.allowed && (
                <Tooltip content={token ? t.dbConn.editToken : t.dbConn.editPassword}>
                  <Button size="icon-sm" variant="ghost" asChild>
                    <Link
                      to="/o/$org/services/$service/variables"
                      params={{ org, service: serviceId }}
                      search={envKind === 'production' ? {} : { env: envId }}
                      aria-label={token ? t.dbConn.editToken : t.dbConn.editPassword}
                    >
                      <PenLine />
                    </Link>
                  </Button>
                </Tooltip>
              )
            }
          />
          <CredField label={t.dbConn.internalPort} value={String(i.port)} copy={String(i.port)} />
          <CredField label={t.dbConn.internalHost} value={i.host} copy={i.host} />
          <CredField
            className="sm:col-span-2"
            label={t.dbConn.internalUrl}
            testId="db-internal-url"
            value={plainUrl ? i.url_template : creds.allowed ? maskUrlTemplate(i.url_template) : localizeUrlTemplate(i.url_template, t.dbConn.passwordPlaceholder)}
            secret={!plainUrl && creds.allowed ? { get: secretGet((x) => x.internal_url), revealed: c?.internal_url, allowed: true } : undefined}
            copy={plainUrl ? i.url_template : creds.allowed ? secretGet((x) => x.internal_url) : localizeUrlTemplate(i.url_template, t.dbConn.passwordPlaceholder)}
            hint={token ? t.dbConn.libsqlUrlHint : undefined}
          />
        </div>
      </CardBody>
      <div className="flex flex-col gap-1 border-t border-border-light py-3 font-desc text-xs text-description">
        {linkVars.length > 0 && (
          <p className="flex items-start gap-1.5">
            <Link2 className="mt-px size-3.5 shrink-0" />
            <span>
              {t.db.urlHintBefore}{' '}
              {linkVars.map((k, n) => (
                <React.Fragment key={k}>
                  {n > 0 && ' '}
                  <Mono className="rounded-xs bg-fill-weak px-1 py-px font-medium text-subtitle">{k}</Mono>
                </React.Fragment>
              ))}{' '}
              {t.db.urlHintAfter}
            </span>
          </p>
        )}
        <p className="flex items-start gap-1.5">
          <Info className="mt-px size-3.5 shrink-0" />
          <span>{token ? t.dbConn.tokenNote : t.db.passwordNote}</span>
        </p>
        <p className="flex items-start gap-1.5">
          <ShieldCheck className="mt-px size-3.5 shrink-0" />
          <span>{creds.allowed ? t.dbConn.revealAudited : t.dbConn.viewerNoReveal}</span>
        </p>
      </div>
    </Card>
  )
}

type PortMode = 'auto' | 'custom'

/** Client-side check of one allowlist row; the API stays authoritative. */
function rowError(t: ReturnType<typeof useT>, rows: string[], i: number): string | undefined {
  const v = rows[i]!.trim()
  if (!v) return undefined
  if (!isValidCidr(v)) return t.dbConn.allowInvalid
  if (rows.findIndex((x) => x.trim() === v) < i) return t.dbConn.allowDuplicate
  return undefined
}

function ExternalCard({
  org,
  serviceId,
  kind,
  conn,
  canWrite,
  creds,
  result,
  onSaved,
}: {
  org: string
  serviceId: string
  kind: DatabaseKind
  conn: DatabaseConnection
  canWrite: boolean
  creds: Creds
  result: ExternalAccessResult | null
  onSaved: (r: ExternalAccessResult) => void
}) {
  const t = useT()
  const me = useMe()
  const qc = useQueryClient()
  const ext = conn.external
  const [enabled, setEnabled] = React.useState(ext.enabled)
  const lang = useLang()
  const [downloading, setDownloading] = React.useState(false)
  async function downloadCa() {
    setDownloading(true)
    try {
      const pem = await api.externalCaCertificate(org, serviceId)
      const url = URL.createObjectURL(new Blob([pem], { type: 'application/x-pem-file' }))
      const link = document.createElement('a')
      link.href = url
      link.download = 'ca.pem'
      link.click()
      setTimeout(() => URL.revokeObjectURL(url), 1000)
    } catch (e) { toastError(t, e) } finally { setDownloading(false) }
  }
  const [mode, setMode] = React.useState<PortMode>(ext.requested_port ? 'custom' : 'auto')
  const [portText, setPortText] = React.useState(ext.requested_port ? String(ext.requested_port) : '')
  const [rows, setRows] = React.useState<string[]>(ext.allow_cidrs.length ? ext.allow_cidrs : [])
  const [tlsIssuer, setTlsIssuer] = React.useState<'self_signed' | 'platform'>(ext.tls_issuer ?? 'self_signed')
  const [serverErr, setServerErr] = React.useState<{ field: string; message: string } | null>(null)
  const [issuerErr, setIssuerErr] = React.useState<{ code: string; message: string } | null>(null)
  const [confirming, setConfirming] = React.useState(false)
  const editable = canWrite && ext.available
  // External access is TLS-only; kinds without a TLS listener cannot be exposed.
  const exposable = ext.tls_supported !== false

  const port = mode === 'auto' ? 0 : Number(portText)
  const portErr =
    mode === 'custom' && enabled
      ? !/^\d+$/.test(portText) || port < 1024 || port > 65535
        ? t.dbConn.portInvalid
        : reservedPort(port)
          ? t.dbConn.portReserved
          : serverErr?.field === 'port'
            ? serverErr.message
            : undefined
      : undefined
  const cidrs = rows.map((r) => r.trim()).filter(Boolean)
  const rowErrs = rows.map((_, i) => rowError(t, rows, i) ?? (serverErr?.field === `allow_cidrs[${cidrs.indexOf(rows[i]!.trim())}]` && rows[i]!.trim() ? serverErr.message : undefined))
  // The server refuses the platform issuer until its certificate is issued; say why before
  // anything is submitted rather than after a refused save.
  const certGate = platformCertGate(ext.platform_certificate, !!me.platform_admin)
  const platformBlocked = ext.tls && tlsIssuer === 'platform' && certGate.blocked
  const invalid = !!portErr || rowErrs.some(Boolean) || platformBlocked

  // Access, port and TLS issuer changes recreate the container; allowlist-only edits apply live.
  const issuerChanged = tlsIssuer !== (ext.tls_issuer ?? 'self_signed')
  const recreate = enabled !== ext.enabled || (enabled && port !== ext.requested_port) || issuerChanged
  const dirty = recreate || cidrs.join('\n') !== ext.allow_cidrs.join('\n')
  const openToAll = enabled && (cidrs.length === 0 || cidrs.some(isOpenCidr))

  const save = useMutation({
    mutationFn: () => api.putExternalAccess(org, serviceId, { enabled, port: enabled ? port : 0, allow_cidrs: cidrs, tls_issuer: tlsIssuer }),
    onSuccess: (r) => {
      setConfirming(false)
      setServerErr(null)
      setIssuerErr(null)
      toast(r.redeploy.queued ? t.dbConn.redeployQueued : r.allowlist_applied ? t.dbConn.allowlistApplied : t.dbConn.saved)
      onSaved(r)
    },
    onError: (e) => {
      setConfirming(false)
      if (e instanceof ApiError && e.field && (e.field === 'port' || e.field.startsWith('allow_cidrs'))) {
        setServerErr({ field: e.field, message: e.message })
        return
      }
      if (e instanceof ApiError && (e.field === 'tls_issuer' || e.code === 'certificate_pending')) {
        setIssuerErr({ code: e.code, message: `${e.code === 'certificate_pending' ? t.dbConn.certificatePending : e.message}. ${t.dbConn.platformCertNotSaved}` })
        // The refusal means the certificate state changed since the page loaded: show the current one.
        void qc.invalidateQueries({ queryKey: qk.connection(org, serviceId, conn.environment_id) })
        return
      }
      toastError(t, e)
    },
  })

  function submit() {
    if (invalid || !dirty) return
    if (recreate || (openToAll && cidrs.join('\n') !== ext.allow_cidrs.join('\n'))) setConfirming(true)
    else save.mutate()
  }

  const placed = ext.enabled && ext.port > 0 && conn.internal.ready !== false
  // libSQL: no credentials in the URL, nothing to reveal.
  const plainUrl = !!ext.url_template && !ext.url_template.includes(PASSWORD_PLACEHOLDER)
  const securityPort = mode === 'custom' ? (portErr ? '' : portText) : ext.enabled && ext.port && !ext.requested_port ? String(ext.port) : ''
  const externalGet = async () => {
    const v = await creds.get()
    return v?.external_url || undefined
  }

  return (
    <Card className="border-t border-border-light pt-6" data-testid="db-external">
      <CardHeader
        className={SEC_HEAD}
        icon={<Globe />}
        title={t.dbConn.externalTitle}
        description={t.dbConn.externalSubtitle}
        actions={
          <label className="flex cursor-pointer items-center gap-2 text-base font-medium text-title">
            <span>{t.dbConn.enable}</span>
            <Switch
              checked={enabled}
              disabled={!editable || (!exposable && !enabled)}
              onCheckedChange={(v) => {
                setEnabled(v)
                setServerErr(null)
              }}
              aria-label={t.dbConn.enable}
            />
          </label>
        }
      />
      <CardBody className={cn(SEC_BODY, 'flex flex-col gap-4')}>
        {!ext.available ? (
          <Callout tone="info">{t.dbConn.productionOnly}</Callout>
        ) : (
          <>
            {!canWrite && <p className="font-desc text-sm text-description">{t.dbConn.readOnly}</p>}
            {ext.enabled && ext.allowlist_enforced === false && (
              <Callout tone="danger" title={t.dbConn.warnNotEnforcedTitle}>
                {t.dbConn.warnNotEnforcedBody}
                {(ext.allowlist_error_code || ext.allowlist_error) && (
                  <span className="mt-1 block text-sm text-description">
                    {t.dbConn.warnNotEnforcedReason(t.dbConn.notEnforcedReasons[ext.allowlist_error_code] ?? ext.allowlist_error)}
                  </span>
                )}
              </Callout>
            )}
            {ext.state === 'closing' && ext.closing_ports?.length > 0 && (
              <div data-testid="db-external-closing">
                <Callout tone="info" title={t.dbConn.closingTitle}>
                  {t.dbConn.closingBody(ext.closing_ports.join(', '))}
                </Callout>
              </div>
            )}
            {!enabled && <p className="font-desc text-base text-description">{t.dbConn.enableHint}</p>}
            {enabled && (
              <>
                <div className="grid grid-cols-1 gap-x-5 gap-y-4 sm:grid-cols-2">
                  <Field
                    label={t.dbConn.externalPort}
                    htmlFor="ext-port"
                    error={portErr}
                    hint={mode === 'auto' ? (ext.enabled && ext.port && !ext.requested_port ? `${t.dbConn.portAutoHint} (${ext.port})` : t.dbConn.portAutoHint) : t.dbConn.portCustomHint}
                    className="[&>label]:text-sm [&>label]:text-subtitle"
                  >
                    <div className="flex min-h-9 flex-wrap items-center gap-2">
                      <Segmented
                        size="sm"
                        value={mode}
                        onChange={(v) => {
                          if (!editable) return
                          setMode(v)
                          setServerErr(null)
                        }}
                        options={[
                          { value: 'auto', label: t.dbConn.portAuto },
                          { value: 'custom', label: t.dbConn.portCustom },
                        ]}
                      />
                      {mode === 'custom' && (
                        <Input
                          id="ext-port"
                          inputSize="sm"
                          inputMode="numeric"
                          className="w-28 font-mono text-sm"
                          placeholder={t.dbConn.portPlaceholder}
                          value={portText}
                          disabled={!editable}
                          aria-invalid={!!portErr || undefined}
                          onChange={(e) => {
                            setPortText(e.target.value.replace(/[^\d]/g, '').slice(0, 5))
                            setServerErr(null)
                          }}
                        />
                      )}
                    </div>
                  </Field>
                  {placed && ext.host ? (
                    <CredField label={t.dbConn.externalHost} value={ext.host} copy={ext.host} hint={t.dbConn.hostSource[ext.host_source ?? '']} testId="db-external-host" />
                  ) : (
                    <div className="flex min-w-0 flex-col gap-1.5">
                      <span className="text-sm font-medium text-subtitle">{t.dbConn.externalHost}</span>
                      <div className="flex h-9 items-center rounded-full border border-dashed border-border-light px-3.5 font-desc text-sm text-description">
                        <span className="truncate">{ext.enabled ? '—' : t.dbConn.addressPending}</span>
                      </div>
                    </div>
                  )}
                  {placed && ext.host && (
                    <CredField
                      className="sm:col-span-2"
                      label={t.dbConn.externalUrl}
                      testId="db-external-url"
                      value={plainUrl ? ext.url_template : creds.allowed ? maskUrlTemplate(ext.url_template) : localizeUrlTemplate(ext.url_template, t.dbConn.passwordPlaceholder)}
                      secret={!plainUrl && creds.allowed ? { get: externalGet, revealed: creds.value?.external_url || undefined, allowed: true } : undefined}
                      copy={plainUrl ? ext.url_template : creds.allowed ? externalGet : localizeUrlTemplate(ext.url_template, t.dbConn.passwordPlaceholder)}
                    />
                  )}
                </div>
                {ext.enabled && !ext.host && (
                  <Callout
                    tone="warn"
                    title={t.dbConn.hostUnknownTitle}
                    action={
                      me.platform_admin && (
                        <Button size="sm" variant="secondary" asChild>
                          <Link to="/o/$org/nodes" params={{ org }}>
                            <Server />
                            {t.dbConn.hostUnknownLink}
                          </Link>
                        </Button>
                      )
                    }
                  >
                    {t.dbConn.hostUnknownBody}
                  </Callout>
                )}
                <p className="-mt-1 flex items-start gap-1.5 font-desc text-xs text-description">
                  <Info className="mt-px size-3.5 shrink-0" />
                  {t.dbConn.warnSecurityGroup(securityPort)}
                </p>
              </>
            )}
            <div className="flex flex-col gap-3 border-t border-border-light pt-4" data-testid="db-external-tls">
              <span className="text-sm font-medium text-title">{t.dbConn.tlsTitle}</span>
              {exposable ? <p className="font-desc text-xs text-description">{t.dbConn.tlsHint}</p> : <Callout tone="info">{t.dbConn.tlsUnsupported}</Callout>}
              {ext.tls && <>
                <Callout tone="info">{t.dbConn.tlsRequired}</Callout>
                {kind === 'mysql' && <p className="font-desc text-sm text-subtitle" data-testid="db-external-mysql-tls">{t.dbConn.tlsMysql}</p>}
                <div className="flex flex-col gap-1.5" data-testid="db-external-tls-issuer">
                  <span className="text-sm font-medium text-subtitle">{t.dbConn.tlsIssuerTitle}</span>
                  <Segmented
                    size="sm"
                    value={tlsIssuer}
                    onChange={(v) => {
                      if (!editable) return
                      setTlsIssuer(v)
                      setIssuerErr(null)
                    }}
                    options={[
                      { value: 'self_signed', label: t.dbConn.tlsIssuerSelfSigned },
                      { value: 'platform', label: t.dbConn.tlsIssuerPlatform },
                    ]}
                  />
                  <p className="font-desc text-xs text-description">{tlsIssuer === 'platform' ? t.dbConn.tlsIssuerPlatformHint : t.dbConn.tlsIssuerHint}</p>
                  {platformBlocked && certGate.message && (
                    <div data-testid="db-external-platform-blocked" data-status={ext.platform_certificate?.status ?? 'off'}>
                      <Callout
                        tone={certGate.tone}
                        action={
                          certGate.action === 'settings' && (
                            <Button size="sm" variant="secondary" asChild>
                              <Link to="/o/$org/settings/platform" params={{ org }} search={{ section: 'providers' }}>
                                {t.dbConn.platformCertSettings}
                              </Link>
                            </Button>
                          )
                        }
                      >
                        {t.dbConn.platformCert[certGate.message]}
                        {certGate.action === 'contact' && <span className="mt-1 block text-sm text-description">{t.dbConn.platformCertContact}</span>}
                      </Callout>
                    </div>
                  )}
                  {issuerErr && <Callout tone="danger">{issuerErr.message}</Callout>}
                </div>
                {ext.tls_expires_at && <p className="font-desc text-sm text-subtitle">{t.dbConn.tlsExpires(fmtDateTime(lang, ext.tls_expires_at))}</p>}
                {ext.tls_issuer === 'platform' ? (
                  <div className="flex flex-col gap-2" data-testid="db-external-platform-hosts">
                    {!!ext.tls_hosts?.length && <p className="font-desc text-sm text-subtitle">{t.dbConn.tlsHostsLabel}: <span className="font-mono">{ext.tls_hosts.join(', ')}</span></p>}
                    <DnsCheckButton org={org} serviceId={serviceId} />
                  </div>
                ) : (
                  canWrite && ext.tls_expires_at && <Button size="sm" className="self-start" loading={downloading} onClick={() => void downloadCa()} data-testid="db-external-ca">{t.dbConn.downloadCa}</Button>
                )}
              </>}
              {!!ext.legacy_plaintext_ports?.length && (
                <div data-testid="db-external-legacy-plaintext"><Callout tone="warn">{t.dbConn.legacyPlaintextPorts(ext.legacy_plaintext_ports.join(', '))}</Callout></div>
              )}
            </div>
                <div className="flex flex-col gap-1.5 border-t border-border-light pt-4" data-testid="db-external-allowlist">
                  <span className="text-sm font-medium text-subtitle">{t.dbConn.allowTitle}</span>
                  <p className="font-desc text-xs text-description">{t.dbConn.allowHint}</p>
                  {rows.length > 0 && (
                    <ul className="mt-1 grid grid-cols-1 gap-2 sm:grid-cols-2" aria-label={t.dbConn.allowTitle}>
                      {rows.map((r, i) => (
                        <li key={i} className="flex min-w-0 flex-col gap-1">
                          <div className="flex items-center gap-1">
                            <Input
                              inputSize="sm"
                              className="font-mono text-sm"
                              value={r}
                              placeholder={t.dbConn.allowPlaceholder}
                              disabled={!editable}
                              aria-label={`${t.dbConn.allowTitle} ${i + 1}`}
                              aria-invalid={!!rowErrs[i] || undefined}
                              onChange={(e) => {
                                const next = [...rows]
                                next[i] = e.target.value
                                setRows(next)
                                setServerErr(null)
                              }}
                            />
                            {editable && (
                              <Button size="icon-sm" variant="danger-ghost" aria-label={`${t.dbConn.allowRemove} ${r || i + 1}`} onClick={() => setRows(rows.filter((_, j) => j !== i))}>
                                <X />
                              </Button>
                            )}
                          </div>
                          {rowErrs[i] && (
                            <p className="font-desc text-xs text-danger-fg" role="alert">
                              {rowErrs[i]}
                            </p>
                          )}
                        </li>
                      ))}
                    </ul>
                  )}
                  {editable && rows.length < 50 && (
                    <Button size="sm" variant="ghost" className="-ml-2 self-start" onClick={() => setRows([...rows, ''])}>
                      <Plus />
                      {t.dbConn.allowAdd}
                    </Button>
                  )}
                </div>
                {openToAll && (
                  <Callout tone="warn" title={t.dbConn.warnOpenTitle}>
                    {t.dbConn.warnOpenBody}
                  </Callout>
                )}
            {result && <SaveResult org={org} serviceId={serviceId} result={result} />}
          </>
        )}
      </CardBody>
      {editable && (
        <CardFooter className={cn(SEC_FOOT, 'gap-3')}>
          <p className="min-w-0 flex-1 font-desc text-sm text-description">{recreate ? <span className="text-warning-fg">{t.dbConn.warnRecreate}</span> : !dirty ? t.dbConn.noChanges : null}</p>
          <Button variant="primary" disabled={!dirty || invalid} loading={save.isPending && !confirming} onClick={submit}>
            {t.dbConn.save}
          </Button>
        </CardFooter>
      )}
      <ConfirmDialog
        open={confirming}
        onOpenChange={setConfirming}
        title={enabled !== ext.enabled ? t.dbConn.confirmTitle(enabled) : openToAll ? t.dbConn.warnOpenTitle : issuerChanged ? t.dbConn.confirmIssuerTitle : t.dbConn.confirmPortTitle}
        body={
          <>
            {openToAll && <span className="mb-2 block text-warning-fg">{t.dbConn.confirmOpen}</span>}
            {recreate && <><span className="block">{t.dbConn.warnRecreate}</span><span className="block">{t.dbConn.confirmBody}</span></>}
          </>
        }
        confirmLabel={t.dbConn.confirm}
        loading={save.isPending}
        onConfirm={() => save.mutate()}
      />
    </Card>
  )
}

function SaveResult({ org, serviceId, result }: { org: string; serviceId: string; result: ExternalAccessResult }) {
  const t = useT()
  const extra = (
    <>
      {result.warnings.some((w) => w.code === 'allowlist_internal_range') && <Callout tone="warn">{t.dbConn.warnInternalRange}</Callout>}
      {result.warnings.some((w) => w.code === 'closing_not_applied') && <Callout tone="warn">{t.dbConn.closingNotApplied}</Callout>}
    </>
  )
  if (result.warnings.some((w) => w.code === 'allowlist_internal_range' || w.code === 'closing_not_applied')) {
    return (
      <div className="flex flex-col gap-3">
        <SaveResultMain org={org} serviceId={serviceId} result={result} />
        {extra}
      </div>
    )
  }
  return <SaveResultMain org={org} serviceId={serviceId} result={result} />
}

function SaveResultMain({ org, serviceId, result }: { org: string; serviceId: string; result: ExternalAccessResult }) {
  const t = useT()
  if (result.redeploy.queued)
    return (
      <Callout
        tone="ok"
        action={
          <Button size="sm" variant="ghost" asChild>
            <Link to="/o/$org/services/$service" params={{ org, service: serviceId }}>
              {t.dbConn.redeployLink}
            </Link>
          </Button>
        }
      >
        {t.dbConn.redeployQueued}
      </Callout>
    )
  if (result.warnings.some((w) => w.code === 'service_paused')) return <Callout tone="info">{t.dbConn.paused}</Callout>
  if (result.warnings.some((w) => w.code === 'not_deployed')) return <Callout tone="info">{t.dbConn.notDeployed}</Callout>
  if (result.warnings.some((w) => w.code === 'redeploy_unavailable')) return <Callout tone="warn">{t.dbConn.redeployUnavailable}</Callout>
  if (result.allowlist_applied) return <Callout tone="ok">{t.dbConn.allowlistApplied}</Callout>
  return null
}

/** POST .../external-access/dns-check: compares the platform hostname's resolution against the database's own node. */
function DnsCheckButton({ org, serviceId }: { org: string; serviceId: string }) {
  const t = useT()
  const check = useMutation({ mutationFn: () => api.checkExternalAccessDNS(org, serviceId), onError: (e) => toastError(t, e) })
  return (
    <div className="flex flex-col gap-2" data-testid="db-external-dns-check">
      <Button type="button" size="sm" variant="secondary" className="self-start" loading={check.isPending} onClick={() => check.mutate()}>
        {t.dbConn.dnsCheck}
      </Button>
      {check.data && (
        <div className="flex flex-col gap-1.5 rounded-lg bg-fill-weak p-3 font-desc text-sm text-subtitle">
          <p>{t.dbConn.dnsCheckHost}: <Mono className="text-title">{check.data.host}</Mono></p>
          <p>{t.dbConn.dnsCheckExpected}: <Mono className="text-title">{check.data.expected.join(', ') || '—'}</Mono></p>
          <p>{t.dbConn.dnsCheckActual}: <Mono className="text-title">{check.data.actual.join(', ') || '—'}</Mono></p>
          <p role="status"><Badge tone={check.data.ok ? 'ok' : 'warn'}>{check.data.ok ? t.dbConn.dnsCheckOk : t.dbConn.dnsCheckMismatch}</Badge></p>
        </div>
      )}
    </div>
  )
}

/** Whether the project's previews share one copy of the database (PUT .../preview-database, owners). */
function PreviewModeCard({ org, serviceId, view, canEdit, onSaved }: { org: string; serviceId: string; view: DatabaseView; canEdit: boolean; onSaved: (v: DatabaseView) => void }) {
  const t = useT()
  const mode: PreviewDatabaseMode = view.preview_mode === 'shared' ? 'shared' : 'environment'
  const save = useMutation({
    mutationFn: (m: PreviewDatabaseMode) => api.putPreviewDatabase(org, serviceId, m),
    onSuccess: (r) => {
      onSaved({ ...view, preview_mode: r.mode, preview_gateway_port: r.gateway_port })
      toast(t.db.previewSwitched(r.rewritten.length, r.customized.length))
    },
    onError: (e) => toastError(t, e),
  })
  return (
    <Card className="border-t border-border-light pt-6">
      <CardHeader className={SEC_HEAD} icon={<Server />} title={t.db.previewTitle} />
      <CardBody className={cn(SEC_BODY, 'flex flex-col gap-3')}>
        <span title={canEdit ? undefined : t.db.previewOwnerOnly}>
          <Segmented
            size="sm"
            aria-label={t.db.previewTitle}
            value={mode}
            onChange={(m) => canEdit && !save.isPending && m !== mode && save.mutate(m)}
            options={[
              { value: 'shared', label: t.db.previewShared },
              { value: 'environment', label: t.db.previewEnvironment },
            ]}
          />
        </span>
        <p className="font-desc text-sm text-description">{mode === 'shared' ? t.db.previewSharedBody : t.db.previewEnvironmentBody}</p>
      </CardBody>
    </Card>
  )
}

/** Whether the org's other projects may link to this database (PUT .../org-share, owners), and
 * which of their services do. */
function OrgShareCard({
  org,
  serviceId,
  kind,
  view,
  canEdit,
  canUnlink,
  onSaved,
}: {
  org: string
  serviceId: string
  kind: DatabaseKind
  view: DatabaseView
  canEdit: boolean
  canUnlink: boolean
  onSaved: (v: DatabaseView) => void
}) {
  const t = useT()
  const qc = useQueryClient()
  const shared = !!view.org_shared
  const consumers = view.shared_consumers ?? []
  const [unlinking, setUnlinking] = React.useState<{ id: string; name: string } | null>(null)
  const save = useMutation({
    mutationFn: (on: boolean) => api.putOrgShare(org, serviceId, on),
    onSuccess: (v) => {
      onSaved(v)
      toast(v.org_shared ? t.db.orgShareOn : t.db.orgShareOff)
    },
    onError: (e) => toastError(t, e),
  })
  const remove = useMutation({
    mutationFn: (target: string) => api.deleteLink(org, serviceId, target),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: qk.links(org, serviceId) })
      setUnlinking(null)
    },
    onError: (e) => toastError(t, e),
  })
  // Unsharing is refused while another project's service is linked: say so before the click.
  const locked = shared && consumers.length > 0
  const title = !canEdit ? t.db.previewOwnerOnly : locked ? t.db.orgShareUnshareLocked : undefined
  return (
    <Card className="border-t border-border-light pt-6">
      <CardHeader className={SEC_HEAD} icon={<Globe />} title={t.db.orgShareTitle} />
      <CardBody className={cn(SEC_BODY, 'flex flex-col gap-3')}>
        <label className="flex cursor-pointer items-center justify-between gap-3" title={title}>
          <span className="text-base font-medium text-title">{t.db.orgShareLabel}</span>
          <Switch
            checked={shared}
            disabled={!canEdit || locked || save.isPending}
            onCheckedChange={(on) => save.mutate(on)}
            aria-label={t.db.orgShareLabel}
          />
        </label>
        <p className="font-desc text-sm text-description">{shared ? t.db.orgShareOnBody(kind) : t.db.orgShareOffBody}</p>
        {shared && (
          <div className="flex flex-col gap-1 border-t border-border-light pt-3">
            <span className="text-sm font-medium text-title">{t.db.orgShareConsumers}</span>
            {consumers.length === 0 ? (
              <p className="font-desc text-sm text-description">{t.db.orgShareNoConsumers}</p>
            ) : (
              <ul className="divide-y divide-border-light">
                {consumers.map((c) => (
                  <li key={c.service_id} className="flex min-h-10 items-center gap-2 py-1.5">
                    <Link
                      to="/o/$org/services/$service"
                      params={{ org, service: c.service_id }}
                      className="min-w-0 flex-1 truncate rounded-xs text-sm font-medium text-title hover:underline hover:underline-offset-4"
                    >
                      {c.service_name}
                      <span className="ml-1.5 font-normal text-description">{t.db.sharedFrom(c.project_name)}</span>
                    </Link>
                    {canUnlink && (
                      <Button size="icon-sm" variant="danger-ghost" aria-label={`${t.db.unlink} ${c.service_name}`} onClick={() => setUnlinking({ id: c.service_id, name: c.service_name })}>
                        <Unlink />
                      </Button>
                    )}
                  </li>
                ))}
              </ul>
            )}
          </div>
        )}
      </CardBody>
      <ConfirmDialog
        open={!!unlinking}
        onOpenChange={(o) => !o && setUnlinking(null)}
        title={t.db.unlinkTitle(unlinking?.name ?? '')}
        body={t.db.sharedUnlinkBody}
        confirmLabel={
          <>
            <Trash2 />
            {t.db.unlink}
          </>
        }
        danger
        loading={remove.isPending}
        onConfirm={() => unlinking && remove.mutate(unlinking.id)}
      />
    </Card>
  )
}

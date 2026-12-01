import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ListOrdered, Plus } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { API_TOKEN_EXPIRY, API_TOKEN_NAME_MAX, API_TOKEN_PERMISSIONS, apiTokenState, checkApiTokenForm } from '@/lib/api-tokens'
import type { ApiToken, ApiTokenPermission } from '@/lib/types'
import { errorText, fmtDate, fmtDateTime, relTime, useLang, useT } from '@/i18n'
import { envLabel, visibleEnvs } from './preview'
import { toastError } from './shell'
import { CopyButton, Dot, PageActions } from './common'
import { ConfirmDialog } from './confirm'
import { Badge } from './ui/badge'
import { Button } from './ui/button'
import { Card, CardBody, CardFooter } from './ui/card'
import { DataTable, TableSkeleton, columnHelper } from './ui/data-table'
import { Dialog, DialogContent } from './ui/dialog'
import { Checkbox, Field, Input, NativeSelect } from './ui/input'
import { Callout, toast } from './ui/feedback'
import { SEC_FOOT } from './project-settings'

const col = columnHelper<ApiToken>()

/**
 * The project's API tokens (Cloudflare Queues REST compatibility): list, create (the secret is
 * shown once), revoke. Viewers see the list only.
 */
export function ApiTokenSettings({ org, project, canWrite }: { org: string; project: string; canWrite: boolean }) {
  const t = useT()
  const T = t.apiTokens
  const lang = useLang()
  const qc = useQueryClient()
  const tokens = useQuery(q.apiTokens(org, project))
  const [creating, setCreating] = React.useState(false)
  const [revoking, setRevoking] = React.useState<ApiToken>()
  const revoke = useMutation({
    mutationFn: (id: string) => api.revokeApiToken(org, project, id),
    onSuccess: () => {
      setRevoking(undefined)
      toast(T.revoked)
      void qc.invalidateQueries({ queryKey: qk.apiTokens(org, project) })
    },
    onError: (e) => toastError(t, e),
  })
  const items = tokens.data?.items ?? []
  // One fact per column, so a token can be read across instead of parsed out of a sentence.
  // Who created it and when is on the name's tooltip: it is rarely what one scans for.
  const columns = React.useMemo(
    () => [
      col.display({
        id: 'name',
        header: T.name,
        cell: ({ row: { original: x } }) => (
          <div className="min-w-0" title={T.createdBy(x.created_by_email || x.created_by, fmtDateTime(lang, x.created_at))}>
            <div className="truncate text-base font-medium text-title">{x.name}</div>
            <code className="font-mono text-xs text-description" title={T.prefix}>
              {x.prefix}…
            </code>
          </div>
        ),
      }),
      col.display({ id: 'environment', header: T.environment, cell: ({ row: { original: x } }) => <Badge tone="outline">{x.environment_name}</Badge> }),
      col.display({
        id: 'permissions',
        header: T.permissions,
        cell: ({ row: { original: x } }) => <span className="text-body">{x.permissions.map((p) => T.permShort[p]).join(T.listJoin)}</span>,
      }),
      col.display({
        id: 'expires',
        header: T.expires,
        cell: ({ row: { original: x } }) =>
          x.expires_at ? (
            <span className="whitespace-nowrap tabular-nums text-body" title={fmtDateTime(lang, x.expires_at)}>
              {fmtDate(lang, x.expires_at)}
            </span>
          ) : (
            <span className="text-description">{T.never}</span>
          ),
      }),
      col.display({
        id: 'lastUsed',
        header: T.lastUsedHead,
        cell: ({ row: { original: x } }) =>
          x.last_used_at ? (
            <span className="whitespace-nowrap text-body" title={fmtDateTime(lang, x.last_used_at)}>
              {relTime(lang, x.last_used_at)}
            </span>
          ) : (
            <span className="text-description">{T.neverUsed}</span>
          ),
      }),
      col.display({
        id: 'status',
        header: T.status,
        cell: ({ row: { original: x } }) => {
          const st = apiTokenState(x)
          return (
            <span className="inline-flex items-center gap-1.5 whitespace-nowrap text-body">
              <Dot tone={st === 'active' ? 'ok' : 'neutral'} />
              {T.state[st]}
            </span>
          )
        },
      }),
      ...(canWrite
        ? [
            col.display({
              id: 'actions',
              header: () => <span className="sr-only">{T.actions}</span>,
              cell: ({ row: { original: x } }) => (
                <div className="flex justify-end">
                  <Button size="sm" variant="ghost" onClick={() => setRevoking(x)} aria-label={`${T.revoke} ${x.name}`}>
                    {T.revoke}
                  </Button>
                </div>
              ),
            }),
          ]
        : []),
    ],
    [T, lang, canWrite],
  )
  return (
    <Card data-testid="api-tokens">
      {/* The page header names this page and says what tokens are for; the one action sits in it. */}
      {canWrite && (
        <PageActions>
          <Button variant="primary" onClick={() => setCreating(true)}>
            <Plus />
            {T.create}
          </Button>
        </PageActions>
      )}
      <CardBody className="flex flex-col gap-4 py-0">
        {!canWrite && <Callout>{t.common.readonlyHint}</Callout>}
        {tokens.isPending ? (
          <TableSkeleton rows={3} cols={6} />
        ) : items.length === 0 ? (
          <p className="font-desc text-sm text-description">{T.empty}</p>
        ) : (
          <DataTable
            columns={columns}
            data={items}
            getRowId={(x) => x.id}
            meta={{ actions: { className: 'w-0' }, lastUsed: { hideOnMobile: true }, permissions: { hideOnMobile: true }, expires: { hideOnMobile: true } }}
          />
        )}
      </CardBody>
      <CardFooter className={`${SEC_FOOT} mt-4`}>
        <span className="min-w-0 font-desc text-sm text-description">{T.usageHint}</span>
        <Button size="sm" variant="outline" className="shrink-0" asChild>
          <Link to="/o/$org/projects/$project/queues" params={{ org, project }}>
            <ListOrdered />
            {T.openQueues}
          </Link>
        </Button>
      </CardFooter>
      {creating && <CreateApiTokenDialog org={org} project={project} onClose={() => setCreating(false)} />}
      <ConfirmDialog
        open={!!revoking}
        onOpenChange={(v) => !v && setRevoking(undefined)}
        title={T.revokeTitle(revoking?.name ?? '')}
        body={T.revokeBody}
        confirmLabel={T.revoke}
        danger
        loading={revoke.isPending}
        onConfirm={() => revoking && revoke.mutate(revoking.id)}
      />
    </Card>
  )
}

type FormField = 'name' | 'environment_id' | 'permissions' | 'expires_in_days' | 'form'

function CreateApiTokenDialog({ org, project, onClose }: { org: string; project: string; onClose: () => void }) {
  const t = useT()
  const T = t.apiTokens
  const qc = useQueryClient()
  const envs = useQuery(q.environments(org, project))
  const shown = visibleEnvs(envs.data?.items ?? [])
  const [name, setName] = React.useState('')
  const [env, setEnv] = React.useState('')
  const [perms, setPerms] = React.useState<ApiTokenPermission[]>(['queues:send'])
  const [days, setDays] = React.useState<string>('90')
  const [error, setError] = React.useState<{ field: FormField; text: string }>()
  const [secret, setSecret] = React.useState<string>()
  const envId = env || shown[0]?.id || ''
  const create = useMutation({
    gcTime: 0,
    mutationFn: () =>
      api.createApiToken(org, project, { name: name.trim(), environment_id: envId, permissions: perms, expires_in_days: days === 'never' ? null : Number(days) }),
    onSuccess: (r) => {
      setSecret(r.secret)
      void qc.invalidateQueries({ queryKey: qk.apiTokens(org, project) })
    },
    onError: (e) => {
      const f = e instanceof ApiError && e.field && ['name', 'environment_id', 'permissions', 'expires_in_days'].includes(e.field) ? (e.field as FormField) : 'form'
      setError({ field: f, text: errorText(t, e) })
    },
  })
  React.useEffect(() => () => create.reset(), [])
  const submit = () => {
    const bad = checkApiTokenForm({ name, permissions: perms, environment_id: envId })
    if (bad) return setError({ field: bad, text: bad === 'name' ? T.nameError : bad === 'permissions' ? T.permissionsError : T.environmentError })
    setError(undefined)
    create.mutate()
  }
  const err = (f: FormField) => (error?.field === f ? error.text : undefined)
  return (
    <Dialog open onOpenChange={(v) => !v && onClose()}>
      <DialogContent
        title={secret ? T.createdTitle : T.createTitle}
        description={secret ? undefined : T.createDesc}
        className="sm:max-w-[520px]"
        footer={
          secret ? (
            <Button variant="primary" onClick={onClose}>
              {T.done}
            </Button>
          ) : (
            <>
              <Button onClick={onClose}>{t.common.cancel}</Button>
              <Button variant="primary" loading={create.isPending} onClick={submit}>
                <Plus />
                {T.create}
              </Button>
            </>
          )
        }
      >
        {secret ? (
          <div className="flex flex-col gap-3" data-testid="api-token-secret">
            <div className="flex min-w-0 items-center gap-2">
              <Input readOnly value={secret} aria-label={T.createdTitle} className="font-mono text-sm" onFocus={(e) => e.currentTarget.select()} />
              <CopyButton value={secret} label={t.common.copy} className="shrink-0" />
            </div>
            <Callout tone="warn">{T.createdWarn}</Callout>
          </div>
        ) : (
          <form
            className="flex flex-col gap-4"
            onSubmit={(e) => {
              e.preventDefault()
              submit()
            }}
          >
            <Field label={T.name} htmlFor="tok-name" error={err('name')}>
              <Input
                id="tok-name"
                value={name}
                maxLength={API_TOKEN_NAME_MAX}
                onChange={(e) => setName(e.target.value)}
                placeholder={T.namePlaceholder}
                autoComplete="off"
                aria-invalid={!!err('name') || undefined}
              />
            </Field>
            <Field label={T.environment} htmlFor="tok-env" error={err('environment_id')}>
              <NativeSelect id="tok-env" value={envId} onChange={(e) => setEnv(e.target.value)}>
                {shown.map((e) => (
                  <option key={e.id} value={e.id}>
                    {envLabel(t, e)}
                  </option>
                ))}
              </NativeSelect>
            </Field>
            <fieldset className="flex flex-col gap-1.5">
              <legend className="mb-1.5 text-base font-medium text-title">{T.permissions}</legend>
              {API_TOKEN_PERMISSIONS.map((p) => (
                <label key={p} className="flex items-center gap-2 text-base text-title">
                  <Checkbox
                    type="checkbox"
                    className="size-4 shrink-0 accent-primary"
                    checked={perms.includes(p)}
                    onChange={(e) => setPerms((cur) => (e.target.checked ? [...cur.filter((x) => x !== p), p] : cur.filter((x) => x !== p)))}
                  />
                  {T.perm[p]}
                  <code className="font-mono text-xs text-description">{p}</code>
                </label>
              ))}
              {err('permissions') && (
                <p className="font-desc text-xs text-danger-fg" role="alert">
                  {err('permissions')}
                </p>
              )}
            </fieldset>
            <Field label={T.expiry} htmlFor="tok-expiry" error={err('expires_in_days')} className="sm:w-48">
              <NativeSelect id="tok-expiry" value={days} onChange={(e) => setDays(e.target.value)}>
                {API_TOKEN_EXPIRY.map((d) => (
                  <option key={String(d)} value={d === null ? 'never' : String(d)}>
                    {T.expiryOption(d)}
                  </option>
                ))}
              </NativeSelect>
            </Field>
            {error?.field === 'form' && <Callout tone="danger">{error.text}</Callout>}
          </form>
        )}
      </DialogContent>
    </Dialog>
  )
}

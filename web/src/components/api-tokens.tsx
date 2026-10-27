import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { KeyRound, ListOrdered, Plus } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { API_TOKEN_EXPIRY, API_TOKEN_NAME_MAX, API_TOKEN_PERMISSIONS, apiTokenState, checkApiTokenForm } from '@/lib/api-tokens'
import type { ApiToken, ApiTokenPermission } from '@/lib/types'
import { errorText, fmtDateTime, relTime, useLang, useT } from '@/i18n'
import { visibleEnvs } from './preview'
import { toastError } from './shell'
import { CopyButton } from './common'
import { ConfirmDialog } from './confirm'
import { Badge } from './ui/badge'
import { Button } from './ui/button'
import { Card, CardBody, CardFooter } from './ui/card'
import { Dialog, DialogContent } from './ui/dialog'
import { Checkbox, Field, Input, NativeSelect } from './ui/input'
import { Callout, Skeleton, toast } from './ui/feedback'
import { SEC_BODY, SEC_FOOT } from './project-settings'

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
  return (
    <Card data-testid="api-tokens">
      <CardBody className={`${SEC_BODY} flex flex-col gap-3 pt-5 max-sm:pt-4`}>
        <div className="flex items-start justify-between gap-3">
          <div className="min-w-0">
            <h3 className="flex items-center gap-1.5 text-base font-medium text-title">
              <KeyRound className="size-4 text-description" aria-hidden />
              {T.title}
            </h3>
            <p className="mt-0.5 font-desc text-xs text-description">{T.hint}</p>
          </div>
          {canWrite && (
            <Button size="sm" variant="primary" className="shrink-0" onClick={() => setCreating(true)}>
              <Plus />
              {T.create}
            </Button>
          )}
        </div>
        {!canWrite && <Callout>{t.common.readonlyHint}</Callout>}
        {tokens.isPending ? (
          <div className="flex flex-col gap-2 rounded-lg border border-border-light p-3">
            <Skeleton className="h-4 w-48" />
            <Skeleton className="h-4 w-32" />
          </div>
        ) : items.length === 0 ? (
          <p className="rounded-lg border border-dashed border-border px-3 py-4 text-center font-desc text-sm text-description">{T.empty}</p>
        ) : (
          <ul aria-label={T.listTitle} className="divide-y divide-border-light overflow-hidden rounded-lg border border-border-light">
            {items.map((x) => {
              const st = apiTokenState(x)
              return (
                <li key={x.id} className="flex flex-wrap items-center gap-x-3 gap-y-2 px-3.5 py-2.5" data-testid="api-token-row">
                  <div className="min-w-0 flex-1">
                    <div className="flex min-w-0 flex-wrap items-center gap-1.5">
                      <span className="truncate text-base font-medium text-title">{x.name}</span>
                      <Badge tone="outline">{x.environment_name}</Badge>
                      {x.permissions.map((p) => (
                        <Badge key={p} tone="accent">
                          {T.permShort[p]}
                        </Badge>
                      ))}
                    </div>
                    <div className="mt-0.5 font-desc text-xs text-description [overflow-wrap:anywhere]">
                      <code className="font-mono text-title" title={T.prefix}>
                        {x.prefix}…
                      </code>
                      {' · '}
                      {T.createdBy(x.created_by_email || x.created_by, relTime(lang, x.created_at))}
                      {' · '}
                      {!x.expires_at ? (
                        T.never
                      ) : (
                        <span title={fmtDateTime(lang, x.expires_at)} className="whitespace-nowrap">
                          {st === 'active' ? T.expiresIn(relTime(lang, x.expires_at)) : T.expiredAt(fmtDateTime(lang, x.expires_at))}
                        </span>
                      )}
                      {' · '}
                      {x.last_used_at ? <span title={fmtDateTime(lang, x.last_used_at)}>{T.lastUsed(relTime(lang, x.last_used_at))}</span> : T.neverUsed}
                    </div>
                  </div>
                  <Badge tone={st === 'active' ? 'ok' : 'outline'}>{T.state[st]}</Badge>
                  {canWrite && (
                    <Button size="sm" variant="outline" onClick={() => setRevoking(x)} aria-label={`${T.revoke} ${x.name}`}>
                      {T.revoke}
                    </Button>
                  )}
                </li>
              )
            })}
          </ul>
        )}
      </CardBody>
      <CardFooter className={SEC_FOOT}>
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
                    {e.name}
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

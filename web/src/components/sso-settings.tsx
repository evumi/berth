import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { api, ApiError } from '@/lib/api'
import type { PlatformSso, SsoProviderId, SsoProviderInput, SsoProviderView } from '@/lib/types'
import { errorText, fmtDateTime, useLang, useT } from '@/i18n'
import { useSecurityText } from '@/i18n/security'
import { CopyButton, ErrorState } from './common'
import { SEC_BODY, SEC_FOOT, SEC_HEAD } from './project-settings'
import { SettingsSkeleton } from './settings-skeleton'
import { Button } from './ui/button'
import { Card, CardBody, CardFooter, CardHeader } from './ui/card'
import { Callout, toast } from './ui/feedback'
import { Field, Input } from './ui/input'
import { Switch } from './ui/menu'

const SSO_KEY = ['platform-sso'] as const

/** System settings → Single sign-on: Google and one generic OIDC provider. */
export function SsoSettingsSection() {
  const s = useSecurityText()
  const state = useQuery({ queryKey: SSO_KEY, queryFn: api.platformSso })
  if (state.isPending) return <SettingsSkeleton />
  if (state.isError) return <ErrorState error={state.error} onRetry={() => state.refetch()} />
  const find = (id: SsoProviderId): SsoProviderView =>
    state.data.providers.find((p) => p.id === id) ?? { id, enabled: false, issuer: '', client_id: '', display_name: id === 'google' ? 'Google' : '', scopes: [], secret_set: false, secret_last4: '' }
  return (
    <div className="flex min-w-0 flex-col gap-8" data-testid="sso-settings">
      <p className="max-w-2xl font-desc text-sm text-description">{s.adminHint}</p>
      {(['google', 'oidc'] as const).map((id) => {
        const p = find(id)
        // Remount after a save so the form starts from what the server stored.
        return <ProviderForm key={`${id}:${p.updated_at ?? ''}`} provider={p} callback={state.data.callback_urls[id] ?? ''} />
      })}
    </div>
  )
}

function ProviderForm({ provider: p, callback }: { provider: SsoProviderView; callback: string }) {
  const s = useSecurityText(), t = useT(), lang = useLang(), qc = useQueryClient()
  const oidc = p.id === 'oidc'
  const scopesText = (p.scopes ?? []).join(' ')
  const [enabled, setEnabled] = React.useState(p.enabled)
  const [clientId, setClientId] = React.useState(p.client_id)
  const [issuer, setIssuer] = React.useState(p.issuer)
  const [displayName, setDisplayName] = React.useState(p.display_name)
  const [scopes, setScopes] = React.useState(scopesText)
  // undefined: keep the saved secret; a string: replace it with this.
  const [secret, setSecret] = React.useState<string | undefined>(p.secret_set ? undefined : '')
  const secretRef = React.useRef<HTMLInputElement>(null)
  const replacing = secret !== undefined
  const focusSecret = React.useRef(false)
  React.useEffect(() => {
    if (replacing && focusSecret.current) secretRef.current?.focus()
    focusSecret.current = false
  }, [replacing])
  const dirty = enabled !== p.enabled || clientId !== p.client_id || (replacing && secret !== '') ||
    (oidc && (issuer !== p.issuer || displayName !== p.display_name || scopes.trim() !== scopesText))
  const save = useMutation({
    gcTime: 0,
    mutationFn: () => {
      const body: SsoProviderInput = { enabled, client_id: clientId.trim() }
      if (replacing && secret !== '') body.client_secret = secret
      if (oidc) {
        body.issuer = issuer.trim()
        body.display_name = displayName.trim()
        body.scopes = scopes.split(/[\s,]+/).filter(Boolean)
      }
      return api.savePlatformSso(p.id, body)
    },
    onSuccess: (view) => {
      qc.setQueryData<PlatformSso>(SSO_KEY, (old) => old && { ...old, providers: [...old.providers.filter((x) => x.id !== view.id), view] })
      void qc.invalidateQueries({ queryKey: ['auth-methods'] })
      toast(s.saved)
    },
  })
  const err = save.error instanceof ApiError ? save.error : undefined
  const fieldErr = (f: string) => (err?.field === f ? errorText(t, err) : undefined)
  const needs = enabled && (!clientId.trim() || (!p.secret_set && !secret))
  const fid = (f: string) => `sso-${p.id}-${f}`
  return (
    <Card data-testid={`sso-provider-${p.id}`}>
      <form onSubmit={(e) => { e.preventDefault(); if (dirty) save.mutate() }}>
        <CardHeader className={SEC_HEAD} title={oidc ? s.oidc : s.google} description={oidc ? s.oidcHint : s.googleHint} />
        <CardBody className={`${SEC_BODY} space-y-5`}>
          <label className="flex cursor-pointer items-center justify-between gap-4 text-base font-medium text-title">
            {oidc ? s.enableOidc : s.enableGoogle}
            <Switch aria-label={oidc ? s.enableOidc : s.enableGoogle} checked={enabled} disabled={save.isPending} onCheckedChange={setEnabled} />
          </label>
          <div className="grid gap-5 sm:grid-cols-2">
            {oidc && <>
              <Field label={s.displayName} htmlFor={fid('name')} hint={s.displayNameHint} error={fieldErr('display_name')}>
                <Input id={fid('name')} required maxLength={40} placeholder="Corp SSO" value={displayName} disabled={save.isPending} aria-invalid={!!fieldErr('display_name') || undefined} onChange={(e) => setDisplayName(e.target.value)} />
              </Field>
              <Field label={s.issuer} htmlFor={fid('issuer')} hint={s.issuerHint} error={fieldErr('issuer')}>
                <Input id={fid('issuer')} type="url" inputMode="url" autoCapitalize="none" spellCheck={false} maxLength={2048} placeholder="https://idp.example.com" value={issuer} disabled={save.isPending} aria-invalid={!!fieldErr('issuer') || undefined} onChange={(e) => setIssuer(e.target.value)} />
              </Field>
            </>}
            <Field label={s.clientId} htmlFor={fid('client')} error={fieldErr('client_id')}>
              <Input id={fid('client')} autoCapitalize="none" spellCheck={false} autoComplete="off" maxLength={512} value={clientId} disabled={save.isPending} aria-invalid={!!fieldErr('client_id') || undefined} onChange={(e) => setClientId(e.target.value)} />
            </Field>
            <Field label={replacing && p.secret_set ? s.newSecret : s.clientSecret} htmlFor={fid('secret')} hint={replacing ? s.secretHint : undefined} error={fieldErr('client_secret')}>
              {replacing ? (
                <div className="flex min-w-0 gap-2">
                  <Input ref={secretRef} id={fid('secret')} type="password" autoComplete="new-password" maxLength={1024} value={secret} disabled={save.isPending} aria-invalid={!!fieldErr('client_secret') || undefined} onChange={(e) => setSecret(e.target.value)} />
                  {p.secret_set && <Button type="button" variant="ghost" disabled={save.isPending} onClick={() => setSecret(undefined)}>{s.keepSecret}</Button>}
                </div>
              ) : (
                <div className="flex min-w-0 flex-wrap items-center gap-2">
                  <span id={fid('secret')} className="inline-flex h-10 min-w-0 flex-1 items-center rounded-sm bg-fill-weak px-3 font-mono text-sm text-subtitle">
                    {p.secret_set ? `•••• ${p.secret_last4}` : s.secretNone}
                  </span>
                  <Button type="button" variant="outline" disabled={save.isPending} aria-label={`${s.replace} ${s.clientSecret}`} onClick={() => { focusSecret.current = true; setSecret('') }}>{s.replace}</Button>
                </div>
              )}
            </Field>
            {oidc && (
              <Field label={s.scopes} htmlFor={fid('scopes')} hint={s.scopesHint} error={fieldErr('scopes')} className="sm:col-span-2">
                <Input id={fid('scopes')} autoCapitalize="none" spellCheck={false} maxLength={1024} placeholder="openid email profile" value={scopes} disabled={save.isPending} aria-invalid={!!fieldErr('scopes') || undefined} onChange={(e) => setScopes(e.target.value)} />
              </Field>
            )}
          </div>
          {callback && (
            <Field label={oidc ? s.redirectUri : s.googleRedirectUri} htmlFor={fid('callback')} hint={s.redirectHint}>
              <div className="flex min-w-0 gap-2">
                <Input id={fid('callback')} value={callback} readOnly className="font-mono text-sm" onFocus={(e) => e.target.select()} />
                <CopyButton value={callback} ariaLabel={oidc ? s.redirectUri : s.googleRedirectUri} />
              </div>
            </Field>
          )}
          {needs && <Callout>{s.enableNeeds}</Callout>}
          {err && !err.field && <Callout tone="danger">{errorText(t, err)}</Callout>}
          {err?.field && !['display_name', 'issuer', 'client_id', 'client_secret', 'scopes'].includes(err.field) && <Callout tone="danger">{errorText(t, err)}</Callout>}
        </CardBody>
        <CardFooter className={SEC_FOOT}>
          <span className="font-desc text-xs text-description">{p.updated_at ? `${s.updated} ${fmtDateTime(lang, p.updated_at)}` : ''}</span>
          <Button type="submit" size="sm" variant="primary" loading={save.isPending} disabled={!dirty}>{t.common.save}</Button>
        </CardFooter>
      </form>
    </Card>
  )
}

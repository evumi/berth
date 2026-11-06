import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { AtSign, UserRound, Fingerprint, KeyRound, Link2, Plus, ShieldCheck } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { normalizeEmail, PASSKEY_MAX, PASSKEY_NAME_MAX, passwordProblem, signInMethodCount, EMAIL_MAX, NAME_MAX } from '@/lib/account-security'
import { isStepUpCancelled } from '@/lib/step-up'
import type { AccountSecurity, AccountSso, PasskeyItem } from '@/lib/types'
import { createPasskey, webauthnSupported } from '@/lib/webauthn'
import { errorText, fmtDateTime, relTime, useLang, useT } from '@/i18n'
import { useSecurityText } from '@/i18n/security'
import { ErrorState } from './common'
import { ConfirmDialog } from './confirm'
import { toastError } from './shell'
import { passkeyErrorText, SECURITY_KEY, StepUpProvider, useStepUp } from './step-up'
import { Badge } from './ui/badge'
import { Button } from './ui/button'
import { Card } from './ui/card'
import { Dialog, DialogContent } from './ui/dialog'
import { Callout, EmptyState, Skeleton, toast } from './ui/feedback'
import { Checkbox, Field, Input } from './ui/input'
import { SEC_BODY } from './project-settings'

/** Errors a mutation shows; a dismissed step-up prompt is not one. */
const shown = (e: unknown) => (e && !isStepUpCancelled(e) ? e : null)
const onlyReal = (t: ReturnType<typeof useT>) => (e: unknown) => { if (!isStepUpCancelled(e)) toastError(t, e) }

function Section({ icon: Icon, title, hint, actions, children, testId }: { icon: React.ComponentType<{ className?: string; 'aria-hidden'?: boolean }>; title: React.ReactNode; hint?: React.ReactNode; actions?: React.ReactNode; children: React.ReactNode; testId?: string }) {
  const id = React.useId()
  return (
    <Card data-testid={testId}>
      <section aria-labelledby={id} className={`${SEC_BODY} flex flex-col gap-3 pt-5 max-sm:pt-4`}>
        <div className="flex flex-wrap items-start justify-between gap-x-3 gap-y-2">
          <div className="min-w-0 flex-1">
            <h3 id={id} className="flex items-center gap-1.5 text-base font-medium text-title">
              <Icon className="size-4 text-description" aria-hidden />
              {title}
            </h3>
            {hint && <p className="mt-0.5 max-w-2xl font-desc text-xs text-description">{hint}</p>}
          </div>
          {actions && <div className="flex shrink-0 flex-wrap gap-2">{actions}</div>}
        </div>
        {children}
      </section>
    </Card>
  )
}

/** The account page's security settings. `linkResult` is what an SSO link round trip returned. */
export function AccountSecuritySection({ org, linkError, onDismissLinkError }: { org: string; linkError?: string; onDismissLinkError: () => void }) {
  const s = useSecurityText()
  const security = useQuery({ queryKey: SECURITY_KEY, queryFn: api.accountSecurity })
  if (security.isPending) {
    return (
      <div className="flex flex-col gap-3" aria-busy aria-label={s.loading}>
        {[0, 1, 2].map((i) => <div key={i} className="flex flex-col gap-2 rounded-lg border border-border-light p-4"><Skeleton className="h-4 w-40" /><Skeleton className="h-4 w-72 max-w-full" /><Skeleton className="h-9 w-full max-w-md" /></div>)}
      </div>
    )
  }
  if (security.isError) return <ErrorState error={security.error} onRetry={() => security.refetch()} />
  const sec = security.data
  return (
    <StepUpProvider>
      <div className="flex min-w-0 flex-col gap-6" data-testid="account-security">
        <NameSection sec={sec} />
        <EmailSection sec={sec} />
        <PasswordSection key={String(sec.password_set)} sec={sec} />
        <PasskeysSection sec={sec} />
        <SsoSection sec={sec} org={org} linkError={linkError} onDismissLinkError={onDismissLinkError} />
      </div>
    </StepUpProvider>
  )
}

function NameSection({ sec }: { sec: AccountSecurity }) {
  const s = useSecurityText(), t = useT(), qc = useQueryClient()
  const [name, setName] = React.useState(sec.name)
  React.useEffect(() => setName(sec.name), [sec.name])
  const next = name.trim()
  const save = useMutation({
    mutationFn: () => api.updateProfile(next),
    onSuccess: (r) => {
      setName(r.user.name)
      qc.setQueryData<AccountSecurity>(SECURITY_KEY, (old) => old && { ...old, name: r.user.name })
      void qc.invalidateQueries({ queryKey: ['me'] })
      toast(s.nameSaved)
    },
  })
  const fieldErr = save.error instanceof ApiError && save.error.field === 'name' ? errorText(t, save.error) : undefined
  return (
    <Section icon={UserRound} title={s.nameTitle} hint={s.nameHint} testId="security-name">
      <form className="flex max-w-md flex-col gap-3" onSubmit={(ev) => { ev.preventDefault(); if (next && next !== sec.name) save.mutate() }}>
        <Field label={s.nameLabel} htmlFor="security-name" hint={s.nameFieldHint} error={fieldErr}>
          <Input id="security-name" autoComplete="name" required maxLength={NAME_MAX} value={name} disabled={save.isPending} aria-invalid={!!fieldErr || undefined} onChange={(ev) => { setName(ev.target.value); save.reset() }} />
        </Field>
        {save.error && !fieldErr && <Callout tone="danger">{errorText(t, save.error)}</Callout>}
        <div><Button type="submit" variant="primary" loading={save.isPending} disabled={!next || next === sec.name}>{s.save}</Button></div>
      </form>
    </Section>
  )
}

function EmailSection({ sec }: { sec: AccountSecurity }) {
  const s = useSecurityText(), t = useT(), qc = useQueryClient(), guard = useStepUp()
  const [email, setEmail] = React.useState(sec.email)
  React.useEffect(() => setEmail(sec.email), [sec.email])
  const next = normalizeEmail(email)
  const save = useMutation({
    mutationFn: () => guard(() => api.changeEmail(next)),
    onSuccess: (r) => {
      setEmail(r.user.email)
      qc.setQueryData<AccountSecurity>(SECURITY_KEY, (old) => old && { ...old, email: r.user.email })
      void qc.invalidateQueries({ queryKey: ['me'] })
      toast(s.emailSaved)
    },
  })
  const e = shown(save.error)
  const fieldErr = e instanceof ApiError ? (e.code === 'conflict' ? s.emailTaken : e.field === 'email' ? errorText(t, e) : undefined) : undefined
  return (
    <Section icon={AtSign} title={s.emailTitle} hint={s.emailHint} testId="security-email">
      <form className="flex max-w-md flex-col gap-3" onSubmit={(ev) => { ev.preventDefault(); if (next !== sec.email) save.mutate() }}>
        <Field label={s.emailLabel} htmlFor="security-email" hint={s.emailFieldHint} error={fieldErr}>
          <Input id="security-email" type="email" autoComplete="username" autoCapitalize="none" spellCheck={false} required maxLength={EMAIL_MAX} value={email} disabled={save.isPending} aria-invalid={!!fieldErr || undefined} onChange={(ev) => { setEmail(ev.target.value); save.reset() }} />
        </Field>
        {e && !fieldErr && <Callout tone="danger">{errorText(t, e)}</Callout>}
        <div><Button type="submit" variant="primary" loading={save.isPending} disabled={!next || next === sec.email}>{s.save}</Button></div>
      </form>
    </Section>
  )
}

function PasswordSection({ sec }: { sec: AccountSecurity }) {
  const s = useSecurityText(), t = useT(), qc = useQueryClient(), guard = useStepUp()
  const [current, setCurrent] = React.useState(''), [next, setNext] = React.useState(''), [confirm, setConfirm] = React.useState('')
  const [signOutOthers, setSignOutOthers] = React.useState(true)
  const [touched, setTouched] = React.useState(false)
  const problem = passwordProblem(next)
  const change = useMutation({
    gcTime: 0,
    mutationFn: () => {
      const body = { current_password: sec.password_set ? current : '', new_password: next, sign_out_others: signOutOthers }
      // With a password the current one is the confirmation; without one the server wants step-up.
      return sec.password_set ? api.changePassword(body) : guard(() => api.changePassword(body))
    },
    onSuccess: (r) => {
      setCurrent(''); setNext(''); setConfirm(''); setTouched(false)
      toast(sec.password_set ? s.passwordChanged : s.passwordSet)
      if (r.signed_out_others) {
        toast(s.othersSignedOut, 'info')
        void qc.invalidateQueries({ queryKey: ['cli-grants'] })
      }
      void qc.invalidateQueries({ queryKey: SECURITY_KEY })
    },
  })
  const e = shown(change.error)
  const field = e instanceof ApiError ? e.field : undefined
  const currentErr = field === 'current_password' ? s.wrongPassword : undefined
  const newErr = field === 'new_password' ? errorText(t, e) : touched && next && problem ? (problem === 'short' ? s.passwordShort : s.passwordLong) : undefined
  const confirmErr = confirm && confirm !== next ? s.mismatch : undefined
  const ready = (!sec.password_set || !!current) && !problem && next === confirm
  return (
    <Section icon={KeyRound} title={sec.password_set ? s.passwordTitle : s.setPasswordTitle} hint={sec.password_set ? s.passwordHint : s.noPasswordHint} testId="security-password">
      <form className="flex max-w-md flex-col gap-3" onSubmit={(ev) => { ev.preventDefault(); setTouched(true); if (ready) change.mutate() }}>
        {/* Lets password managers attach the new password to the right account. */}
        <input type="text" name="username" autoComplete="username" value={sec.email} readOnly hidden />
        {sec.password_set && (
          <Field label={s.currentPassword} htmlFor="security-current-password" error={currentErr}>
            <Input id="security-current-password" type="password" autoComplete="current-password" required maxLength={1024} value={current} disabled={change.isPending} aria-invalid={!!currentErr || undefined} onChange={(ev) => { setCurrent(ev.target.value); change.reset() }} />
          </Field>
        )}
        <Field label={s.newPassword} htmlFor="security-new-password" hint={s.passwordRule} error={newErr}>
          <Input id="security-new-password" type="password" autoComplete="new-password" required minLength={8} value={next} disabled={change.isPending} aria-invalid={!!newErr || undefined} onBlur={() => setTouched(true)} onChange={(ev) => { setNext(ev.target.value); change.reset() }} />
        </Field>
        <Field label={s.confirmPassword} htmlFor="security-confirm-password" error={confirmErr}>
          <Input id="security-confirm-password" type="password" autoComplete="new-password" required value={confirm} disabled={change.isPending} aria-invalid={!!confirmErr || undefined} onChange={(ev) => setConfirm(ev.target.value)} />
        </Field>
        <label className="flex items-start gap-2.5">
          <Checkbox className="mt-0.5" checked={signOutOthers} disabled={change.isPending} onChange={(ev) => setSignOutOthers(ev.target.checked)} aria-describedby="security-sign-out-hint" />
          <span className="min-w-0">
            <span className="block text-base text-title">{s.signOutOthers}</span>
            <span id="security-sign-out-hint" className="block font-desc text-xs text-description">{s.signOutOthersHint}</span>
          </span>
        </label>
        {e && !currentErr && field !== 'new_password' && <Callout tone="danger">{errorText(t, e)}</Callout>}
        <div><Button type="submit" variant="primary" loading={change.isPending} disabled={!ready}>{sec.password_set ? s.changePassword : s.setPassword}</Button></div>
      </form>
    </Section>
  )
}

function useWebAuthnSupport() {
  // Read after mount: the first render may be the prerendered shell.
  const [supported, setSupported] = React.useState<boolean | null>(null)
  React.useEffect(() => setSupported(webauthnSupported()), [])
  return supported
}

function PasskeysSection({ sec }: { sec: AccountSecurity }) {
  const s = useSecurityText(), t = useT(), qc = useQueryClient(), guard = useStepUp()
  const supported = useWebAuthnSupport()
  const [adding, setAdding] = React.useState(false)
  const [renaming, setRenaming] = React.useState<PasskeyItem>()
  const [removing, setRemoving] = React.useState<PasskeyItem>()
  const items = sec.passkeys.items
  const last = signInMethodCount(sec) <= 1
  const full = items.length >= PASSKEY_MAX
  const lastId = React.useId()
  const remove = useMutation({
    mutationFn: (id: string) => guard(() => api.deletePasskey(id)),
    onSuccess: () => {
      setRemoving(undefined)
      toast(s.removed)
      void qc.invalidateQueries({ queryKey: SECURITY_KEY })
    },
    onError: onlyReal(t),
  })
  const canAdd = sec.passkeys.available && supported === true && !full
  return (
    <Section
      icon={Fingerprint}
      title={s.passkeysTitle}
      hint={sec.passkeys.rp_id ? s.passkeysHint(sec.passkeys.rp_id) : s.passkeysHintNoRp}
      testId="security-passkeys"
      actions={<Button size="sm" variant="outline" disabled={!canAdd} onClick={() => setAdding(true)}><Plus aria-hidden />{s.addPasskey}</Button>}
    >
      {!sec.passkeys.available ? <Callout>{s.passkeysUnavailable}</Callout> : supported === false ? <Callout>{s.passkeysUnsupported}</Callout> : full ? <Callout>{s.passkeyLimit(PASSKEY_MAX)}</Callout> : null}
      {items.length === 0 ? (
        <EmptyState icon={Fingerprint} title={s.noPasskeys} body={s.noPasskeysHint} className="rounded-lg border border-dashed border-border py-8" />
      ) : (
        <ul aria-label={s.passkeysTitle} className="divide-y divide-border-light rounded-lg border border-border-light">
          {items.map((p) => <PasskeyRow key={p.id} passkey={p} last={last} lastId={lastId} onRename={() => setRenaming(p)} onRemove={() => setRemoving(p)} />)}
        </ul>
      )}
      {last && items.length > 0 && <p id={lastId} className="font-desc text-xs text-description">{s.lastMethod}</p>}
      {adding && <AddPasskeyDialog onClose={() => setAdding(false)} />}
      {renaming && <RenamePasskeyDialog passkey={renaming} onClose={() => setRenaming(undefined)} />}
      <ConfirmDialog
        open={!!removing}
        onOpenChange={(v) => !v && setRemoving(undefined)}
        title={s.removeTitle(removing?.name ?? '')}
        body={s.removeBody}
        confirmLabel={s.remove}
        danger
        loading={remove.isPending}
        onConfirm={() => removing && remove.mutate(removing.id)}
      />
    </Section>
  )
}

function PasskeyRow({ passkey: p, last, lastId, onRename, onRemove }: { passkey: PasskeyItem; last: boolean; lastId: string; onRename: () => void; onRemove: () => void }) {
  const s = useSecurityText(), lang = useLang()
  return (
    <li className="flex flex-wrap items-center gap-x-3 gap-y-2 px-3.5 py-3" data-testid="passkey-row">
      <Fingerprint className="size-4 shrink-0 text-description" aria-hidden />
      <div className="min-w-0 flex-1 basis-48">
        <div className="flex min-w-0 flex-wrap items-center gap-1.5">
          <span className="min-w-0 text-base font-medium text-title [overflow-wrap:anywhere]">{p.name}</span>
          {p.backup_state && <Badge tone="outline" title={s.syncedHint}>{s.synced}</Badge>}
        </div>
        <div className="mt-0.5 font-desc text-xs text-description">
          <span title={fmtDateTime(lang, p.created_at)}>{s.created} {relTime(lang, p.created_at)}</span>
          {' · '}
          {p.last_used_at ? <span title={fmtDateTime(lang, p.last_used_at)}>{s.lastUsed} {relTime(lang, p.last_used_at)}</span> : s.neverUsed}
        </div>
      </div>
      <div className="flex shrink-0 gap-2 max-sm:ml-7">
        <Button size="sm" variant="outline" onClick={onRename} aria-label={`${s.rename} ${p.name}`}>{s.rename}</Button>
        <Button size="sm" variant="danger-ghost" disabled={last} aria-describedby={last ? lastId : undefined} onClick={onRemove} aria-label={`${s.remove} ${p.name}`}>{s.remove}</Button>
      </div>
    </li>
  )
}

function AddPasskeyDialog({ onClose }: { onClose: () => void }) {
  const s = useSecurityText(), t = useT(), qc = useQueryClient(), guard = useStepUp()
  const [name, setName] = React.useState('')
  const add = useMutation({
    gcTime: 0,
    mutationFn: async () => {
      const begin = await guard(() => api.passkeyBegin())
      const credential = await createPasskey(begin.options.publicKey)
      return guard(() => api.passkeyFinish(begin.flow, credential, name.trim()))
    },
    onSuccess: () => {
      toast(s.passkeyAdded)
      void qc.invalidateQueries({ queryKey: SECURITY_KEY })
      onClose()
    },
  })
  const e = shown(add.error)
  const nameErr = e instanceof ApiError && e.field === 'name' ? errorText(t, e) : undefined
  return (
    <Dialog open onOpenChange={(open) => { if (!open && !add.isPending) onClose() }}>
      <DialogContent
        title={s.addPasskey}
        description={s.addPasskeyHint}
        dismissible={!add.isPending}
        footer={<>
          <Button type="button" disabled={add.isPending} onClick={onClose}>{t.common.cancel}</Button>
          <Button type="submit" form="add-passkey-form" variant="primary" loading={add.isPending}>{s.continue}</Button>
        </>}
      >
        <form id="add-passkey-form" className="flex flex-col gap-4" onSubmit={(ev) => { ev.preventDefault(); if (!add.isPending) add.mutate() }}>
          <Field label={s.passkeyName} htmlFor="passkey-name" hint={s.passkeyNameHint} error={nameErr}>
            <Input id="passkey-name" autoFocus maxLength={PASSKEY_NAME_MAX} placeholder={s.passkeyNamePlaceholder} value={name} disabled={add.isPending} onChange={(ev) => setName(ev.target.value)} />
          </Field>
          {e && !nameErr && <Callout tone="danger">{passkeyErrorText(s, t, e)}</Callout>}
        </form>
      </DialogContent>
    </Dialog>
  )
}

function RenamePasskeyDialog({ passkey, onClose }: { passkey: PasskeyItem; onClose: () => void }) {
  const s = useSecurityText(), t = useT(), qc = useQueryClient()
  const [name, setName] = React.useState(passkey.name)
  const rename = useMutation({
    mutationFn: () => api.renamePasskey(passkey.id, name.trim()),
    onSuccess: () => {
      toast(s.renamed)
      qc.setQueryData<AccountSecurity>(SECURITY_KEY, (old) => old && { ...old, passkeys: { ...old.passkeys, items: old.passkeys.items.map((p) => (p.id === passkey.id ? { ...p, name: name.trim() } : p)) } })
      void qc.invalidateQueries({ queryKey: SECURITY_KEY })
      onClose()
    },
  })
  const nameErr = rename.error instanceof ApiError && rename.error.field === 'name' ? errorText(t, rename.error) : undefined
  return (
    <Dialog open onOpenChange={(open) => { if (!open && !rename.isPending) onClose() }}>
      <DialogContent
        title={s.renameTitle}
        dismissible={!rename.isPending}
        footer={<>
          <Button type="button" disabled={rename.isPending} onClick={onClose}>{t.common.cancel}</Button>
          <Button type="submit" form="rename-passkey-form" variant="primary" loading={rename.isPending} disabled={!name.trim() || name.trim() === passkey.name}>{s.save}</Button>
        </>}
      >
        <form id="rename-passkey-form" className="flex flex-col gap-4" onSubmit={(ev) => { ev.preventDefault(); if (name.trim() && !rename.isPending) rename.mutate() }}>
          <Field label={s.passkeyName} htmlFor="passkey-rename" error={nameErr}>
            <Input id="passkey-rename" autoFocus required maxLength={PASSKEY_NAME_MAX} value={name} disabled={rename.isPending} onChange={(ev) => setName(ev.target.value)} />
          </Field>
          {rename.error && !nameErr && <Callout tone="danger">{errorText(t, rename.error)}</Callout>}
        </form>
      </DialogContent>
    </Dialog>
  )
}

function SsoSection({ sec, org, linkError, onDismissLinkError }: { sec: AccountSecurity; org: string; linkError?: string; onDismissLinkError: () => void }) {
  const s = useSecurityText(), t = useT(), qc = useQueryClient(), guard = useStepUp()
  const [unlinking, setUnlinking] = React.useState<AccountSso>()
  const last = signInMethodCount(sec) <= 1
  const lastId = React.useId()
  const link = useMutation({
    mutationFn: (p: AccountSso) => guard(() => api.linkSso(p.id, `/o/${encodeURIComponent(org)}/account`)),
    // Leave the pending state on: the browser is navigating to the provider.
    onSuccess: (r) => new Promise<void>(() => window.location.assign(r.url)),
    onError: onlyReal(t),
  })
  const unlink = useMutation({
    mutationFn: (p: AccountSso) => guard(() => api.unlinkSso(p.id)),
    onSuccess: () => {
      setUnlinking(undefined)
      toast(s.unlinked)
      void qc.invalidateQueries({ queryKey: SECURITY_KEY })
    },
    onError: onlyReal(t),
  })
  const lastLinked = (p: AccountSso) => last && !!p.linked && p.enabled
  return (
    <Section icon={ShieldCheck} title={s.ssoTitle} hint={s.ssoHint} testId="security-sso">
      {linkError && (
        <Callout tone="danger" action={<Button size="sm" variant="ghost" onClick={onDismissLinkError}>{t.common.close}</Button>}>
          {(s.linkErrors as Record<string, string>)[linkError] ?? s.linkErrors.other}
        </Callout>
      )}
      {sec.sso.length === 0 ? (
        <p className="font-desc text-sm text-description">{s.ssoNone}</p>
      ) : (
        <ul aria-label={s.ssoTitle} className="divide-y divide-border-light rounded-lg border border-border-light">
          {sec.sso.map((p) => (
            <SsoRow
              key={p.id}
              provider={p}
              lastLinked={lastLinked(p)}
              lastId={lastId}
              linking={link.isPending && link.variables?.id === p.id}
              busy={link.isPending}
              onLink={() => link.mutate(p)}
              onUnlink={() => setUnlinking(p)}
            />
          ))}
        </ul>
      )}
      {sec.sso.some(lastLinked) && <p id={lastId} className="font-desc text-xs text-description">{s.lastMethod}</p>}
      <ConfirmDialog
        open={!!unlinking}
        onOpenChange={(v) => !v && setUnlinking(undefined)}
        title={s.unlinkTitle(unlinking?.name ?? '')}
        body={s.unlinkBody(unlinking?.linked?.email ?? '')}
        confirmLabel={s.unlink}
        danger
        loading={unlink.isPending}
        onConfirm={() => unlinking && unlink.mutate(unlinking)}
      />
    </Section>
  )
}

function SsoRow({ provider: p, lastLinked, lastId, linking, busy, onLink, onUnlink }: { provider: AccountSso; lastLinked: boolean; lastId: string; linking: boolean; busy: boolean; onLink: () => void; onUnlink: () => void }) {
  const s = useSecurityText(), lang = useLang()
  return (
    <li className="flex flex-wrap items-center gap-x-3 gap-y-2 px-3.5 py-3" data-testid="sso-row">
      <Link2 className="size-4 shrink-0 text-description" aria-hidden />
      <div className="min-w-0 flex-1 basis-48">
        <div className="flex min-w-0 flex-wrap items-center gap-1.5">
          <span className="min-w-0 text-base font-medium text-title [overflow-wrap:anywhere]">{p.name}</span>
          {!p.enabled && <Badge tone="outline" title={s.providerDisabledHint}>{s.providerDisabled}</Badge>}
        </div>
        <div className="mt-0.5 font-desc text-xs text-description [overflow-wrap:anywhere]">
          {p.linked ? <>
            <span className="text-subtitle">{s.linkedAs(p.linked.email)}</span>
            {' · '}
            <span title={fmtDateTime(lang, p.linked.created_at)}>{s.linkedOn} {relTime(lang, p.linked.created_at)}</span>
            {' · '}
            {p.linked.last_used_at ? <span title={fmtDateTime(lang, p.linked.last_used_at)}>{s.lastUsed} {relTime(lang, p.linked.last_used_at)}</span> : s.neverUsed}
          </> : s.notLinked}
        </div>
        {!p.enabled && <p className="mt-1 font-desc text-xs text-description">{s.providerDisabledHint}</p>}
      </div>
      <div className="flex shrink-0 gap-2 max-sm:ml-7">
        {p.linked ? (
          <Button size="sm" variant="danger-ghost" disabled={lastLinked} aria-describedby={lastLinked ? lastId : undefined} onClick={onUnlink} aria-label={`${s.unlink} ${p.name}`}>{s.unlink}</Button>
        ) : p.enabled ? (
          <Button size="sm" variant="outline" loading={linking} disabled={busy} onClick={onLink} aria-label={`${s.link} ${p.name}`}>{s.link}</Button>
        ) : null}
      </div>
    </li>
  )
}


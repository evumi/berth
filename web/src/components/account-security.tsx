import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Pencil, Plus, Trash2 } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { normalizeEmail, PASSKEY_MAX, PASSKEY_NAME_MAX, passwordProblem, signInMethodCount, EMAIL_MAX, NAME_MAX } from '@/lib/account-security'
import { isStepUpCancelled } from '@/lib/step-up'
import type { AccountSecurity, AccountSso, PasskeyItem } from '@/lib/types'
import { createPasskey, webauthnSupported } from '@/lib/webauthn'
import { errorText, fmtDateTime, relTime, useLang, useT } from '@/i18n'
import { useSecurityText } from '@/i18n/security'
import { Dot, ErrorState } from './common'
import { ConfirmDialog } from './confirm'
import { LoadingSkeleton } from './loading'
import { SEC_BODY, SEC_FOOT, SEC_HEAD, SwitchRow } from './project-settings'
import { SettingsSkeleton } from './settings-skeleton'
import { toastError } from './shell'
import { passkeyErrorText, SECURITY_KEY, StepUpProvider, useStepUp } from './step-up'
import { Badge } from './ui/badge'
import { Button } from './ui/button'
import { Card, CardBody, CardFooter, CardHeader } from './ui/card'
import { Dialog, DialogContent } from './ui/dialog'
import { Callout, Skeleton, toast } from './ui/feedback'
import { Field, Input } from './ui/input'
import { ProofFields, proofBody, proofReady, TwoFactorSection, useProofError, type Proof } from './two-factor'

/** Errors a mutation shows; a dismissed step-up prompt is not one. */
const shown = (e: unknown) => (e && !isStepUpCancelled(e) ? e : null)
const onlyReal = (t: ReturnType<typeof useT>) => (e: unknown) => { if (!isStepUpCancelled(e)) toastError(t, e) }

// The same section rhythm as the org and project settings pages: 32px between sections, rows
// that run from the page's left edge to its right edge.
const SECTIONS = 'flex min-w-0 flex-col gap-8'
const ROWS = 'flex min-w-0 flex-col divide-y divide-border-light'
const ROW = 'flex min-w-0 items-center gap-3 py-3 first:pt-0 last:pb-0'
const EMPTY = 'rounded-lg border border-dashed border-border px-3 py-4 text-center font-desc text-sm text-description'

/** Loads the account's sign-in state once for whichever account tab is open. */
function SecurityData({ skeleton, testId, children }: { skeleton: React.ReactNode; testId: string; children: (sec: AccountSecurity) => React.ReactNode }) {
  const security = useQuery({ queryKey: SECURITY_KEY, queryFn: api.accountSecurity })
  if (security.isPending) return skeleton
  if (security.isError) return <ErrorState error={security.error} onRetry={() => security.refetch()} />
  return (
    <StepUpProvider>
      <div className={SECTIONS} data-testid={testId}>{children(security.data)}</div>
    </StepUpProvider>
  )
}

const profileSkeleton = (
  <LoadingSkeleton>
    <div className={SECTIONS}>
      {[0, 1].map((i) => (
        <div key={i} className="space-y-4">
          <div className="space-y-2"><Skeleton className="h-5 w-28" /><Skeleton className="h-4 w-64 max-w-full" /></div>
          <Skeleton className="h-10 w-full rounded-sm sm:max-w-md" />
          <div className="flex items-center justify-between gap-4 border-t border-border-light pt-4"><Skeleton className="h-3.5 w-40 max-w-full" /><Skeleton className="h-8 w-20 shrink-0 rounded-full" /></div>
        </div>
      ))}
    </div>
  </LoadingSkeleton>
)

/** The account page's profile tab: who the user is. */
export function AccountProfileSection() {
  return (
    <SecurityData skeleton={profileSkeleton} testId="account-profile">
      {(sec) => <>
        <NameSection sec={sec} />
        <EmailSection sec={sec} />
      </>}
    </SecurityData>
  )
}

/** The account page's security tab: how the user signs in. `linkError` is what an SSO link round trip returned. */
export function AccountSecuritySection({ org, linkError, onDismissLinkError }: { org: string; linkError?: string; onDismissLinkError: () => void }) {
  return (
    <SecurityData skeleton={<SettingsSkeleton variant="list" />} testId="account-security">
      {(sec) => <>
        <PasswordSection sec={sec} />
        <TwoFactorSection sec={sec} />
        <PasskeysSection sec={sec} />
        <SsoSection sec={sec} org={org} linkError={linkError} onDismissLinkError={onDismissLinkError} />
      </>}
    </SecurityData>
  )
}

/** One value with its own save bar: the title names the field, so the input carries no second label. */
function ValueSection({ title, description, hint, dirty, canSave, saving, onReset, onSave, testId, children }: {
  title: string
  description: React.ReactNode
  hint: React.ReactNode
  dirty: boolean
  canSave: boolean
  saving: boolean
  onReset: () => void
  onSave: () => void
  testId: string
  children: React.ReactNode
}) {
  const t = useT(), s = useSecurityText()
  return (
    <Card data-testid={testId}>
      <form onSubmit={(ev) => { ev.preventDefault(); if (canSave) onSave() }}>
        <CardHeader className={SEC_HEAD} title={title} description={description} />
        <CardBody className={`${SEC_BODY} flex flex-col gap-3`}>{children}</CardBody>
        <CardFooter className={SEC_FOOT}>
          <span className="min-w-0 font-desc text-sm text-description">{hint}</span>
          <div className="flex shrink-0 gap-2">
            <Button type="button" size="sm" variant="ghost" disabled={!dirty || saving} onClick={onReset}>{t.common.cancel}</Button>
            <Button type="submit" size="sm" variant="primary" disabled={!canSave} loading={saving}>{s.save}</Button>
          </div>
        </CardFooter>
      </form>
    </Card>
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
    <ValueSection
      title={s.nameTitle}
      description={s.nameHint}
      hint={s.nameFieldHint}
      dirty={name !== sec.name}
      canSave={!!next && next !== sec.name}
      saving={save.isPending}
      onReset={() => { setName(sec.name); save.reset() }}
      onSave={() => save.mutate()}
      testId="security-name"
    >
      <Field error={fieldErr}>
        <Input id="security-name" aria-label={s.nameTitle} autoComplete="name" required maxLength={NAME_MAX} className="sm:max-w-md" value={name} disabled={save.isPending} aria-invalid={!!fieldErr || undefined} onChange={(ev) => { setName(ev.target.value); save.reset() }} />
      </Field>
      {save.error && !fieldErr && <Callout tone="danger">{errorText(t, save.error)}</Callout>}
    </ValueSection>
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
    <ValueSection
      title={s.emailTitle}
      description={s.emailHint}
      hint={s.emailFieldHint}
      dirty={email !== sec.email}
      canSave={!!next && next !== sec.email}
      saving={save.isPending}
      onReset={() => { setEmail(sec.email); save.reset() }}
      onSave={() => save.mutate()}
      testId="security-email"
    >
      <Field error={fieldErr}>
        <Input id="security-email" aria-label={s.emailTitle} type="email" autoComplete="username" autoCapitalize="none" spellCheck={false} required maxLength={EMAIL_MAX} className="sm:max-w-md" value={email} disabled={save.isPending} aria-invalid={!!fieldErr || undefined} onChange={(ev) => { setEmail(ev.target.value); save.reset() }} />
      </Field>
      {e && !fieldErr && <Callout tone="danger">{errorText(t, e)}</Callout>}
    </ValueSection>
  )
}

// The password is one fact and one action, so the section is a line; the form opens on demand.
function PasswordSection({ sec }: { sec: AccountSecurity }) {
  const s = useSecurityText()
  const [open, setOpen] = React.useState(false)
  return (
    <Card data-testid="security-password">
      <CardHeader
        className={SEC_HEAD}
        title={s.passwordTitle}
        description={sec.password_set ? s.passwordState : s.noPasswordHint}
        actions={<Button size="sm" variant="outline" onClick={() => setOpen(true)}>{sec.password_set ? s.changePassword : s.setPassword}</Button>}
      />
      {open && <PasswordDialog sec={sec} onClose={() => setOpen(false)} />}
    </Card>
  )
}

function PasswordDialog({ sec, onClose }: { sec: AccountSecurity; onClose: () => void }) {
  const s = useSecurityText(), t = useT(), qc = useQueryClient(), guard = useStepUp()
  const [current, setCurrent] = React.useState(''), [next, setNext] = React.useState(''), [confirm, setConfirm] = React.useState('')
  const [signOutOthers, setSignOutOthers] = React.useState(true)
  const [touched, setTouched] = React.useState(false)
  // With two-factor on a code (or recovery code) confirms the change as well.
  const twoFactor = sec.two_factor.enabled
  const [proof, setProof] = React.useState<Proof>({ code: '' })
  const problem = passwordProblem(next)
  const change = useMutation({
    gcTime: 0,
    mutationFn: () => {
      const body = { current_password: sec.password_set ? current : '', new_password: next, sign_out_others: signOutOthers, ...(twoFactor ? proofBody(proof) : {}) }
      // With a password the current one is the confirmation; without one the server wants step-up.
      return sec.password_set ? api.changePassword(body) : guard(() => api.changePassword(body))
    },
    onSuccess: (r) => {
      toast(sec.password_set ? s.passwordChanged : s.passwordSet)
      if (r.signed_out_others) {
        toast(s.othersSignedOut, 'info')
        void qc.invalidateQueries({ queryKey: ['cli-grants'] })
      }
      void qc.invalidateQueries({ queryKey: SECURITY_KEY })
      onClose()
    },
  })
  const e = shown(change.error)
  const field = e instanceof ApiError ? e.field : undefined
  const currentErr = field === 'current_password' ? s.wrongPassword : undefined
  const newErr = field === 'new_password' ? errorText(t, e) : touched && next && problem ? (problem === 'short' ? s.passwordShort : s.passwordLong) : undefined
  const confirmErr = confirm && confirm !== next ? s.mismatch : undefined
  const proofErr = useProofError(change.error).text
  const ready = (!sec.password_set || !!current) && !problem && next === confirm && (!twoFactor || proofReady(proof))
  const label = sec.password_set ? s.changePassword : s.setPassword
  return (
    <Dialog open onOpenChange={(open) => { if (!open && !change.isPending) onClose() }}>
      <DialogContent
        title={label}
        description={sec.password_set ? s.passwordHint : undefined}
        dismissible={!change.isPending}
        footer={<>
          <Button type="button" disabled={change.isPending} onClick={onClose}>{t.common.cancel}</Button>
          <Button type="submit" form="password-form" variant="primary" loading={change.isPending} disabled={!ready}>{label}</Button>
        </>}
      >
        <form id="password-form" className="flex flex-col gap-4" onSubmit={(ev) => { ev.preventDefault(); setTouched(true); if (ready && !change.isPending) change.mutate() }}>
          {/* Lets password managers attach the new password to the right account. */}
          <input type="text" name="username" autoComplete="username" value={sec.email} readOnly hidden />
          {sec.password_set && (
            <Field label={s.currentPassword} htmlFor="security-current-password" error={currentErr}>
              <Input id="security-current-password" type="password" autoComplete="current-password" autoFocus required maxLength={1024} value={current} disabled={change.isPending} aria-invalid={!!currentErr || undefined} onChange={(ev) => { setCurrent(ev.target.value); change.reset() }} />
            </Field>
          )}
          <Field label={s.newPassword} htmlFor="security-new-password" hint={s.passwordRule} error={newErr}>
            <Input id="security-new-password" type="password" autoComplete="new-password" autoFocus={!sec.password_set} required minLength={8} value={next} disabled={change.isPending} aria-invalid={!!newErr || undefined} onBlur={() => setTouched(true)} onChange={(ev) => { setNext(ev.target.value); change.reset() }} />
          </Field>
          <Field label={s.confirmPassword} htmlFor="security-confirm-password" error={confirmErr}>
            <Input id="security-confirm-password" type="password" autoComplete="new-password" required value={confirm} disabled={change.isPending} aria-invalid={!!confirmErr || undefined} onChange={(ev) => setConfirm(ev.target.value)} />
          </Field>
          <SwitchRow id="security-sign-out-others" label={s.signOutOthers} hint={s.signOutOthersHint} checked={signOutOthers} disabled={change.isPending} onChange={setSignOutOthers} />
          {twoFactor && (
            <>
              <p className="font-desc text-xs text-description">{s.proofForChange}</p>
              <ProofFields idPrefix="password-proof" proof={proof} setProof={(p) => { setProof(p); change.reset() }} error={proofErr} disabled={change.isPending} autoFocus={false} />
            </>
          )}
          {e && !currentErr && field !== 'new_password' && !proofErr && <Callout tone="danger">{errorText(t, e)}</Callout>}
        </form>
      </DialogContent>
    </Dialog>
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
    <Card data-testid="security-passkeys">
      <CardHeader
        className={SEC_HEAD}
        title={s.passkeysTitle}
        description={s.passkeysHint}
        actions={<Button size="sm" variant="outline" disabled={!canAdd} onClick={() => setAdding(true)}><Plus aria-hidden />{s.addPasskey}</Button>}
      />
      <CardBody className={`${SEC_BODY} flex flex-col gap-3`}>
        {!sec.passkeys.available ? <Callout>{s.passkeysUnavailable}</Callout> : supported === false ? <Callout>{s.passkeysUnsupported}</Callout> : full ? <Callout>{s.passkeyLimit(PASSKEY_MAX)}</Callout> : null}
        {items.length === 0 ? (
          <p className={EMPTY}>{s.noPasskeys}</p>
        ) : (
          <ul aria-label={s.passkeysTitle} className={ROWS}>
            {items.map((p) => <PasskeyRow key={p.id} passkey={p} last={last} lastId={lastId} onRename={() => setRenaming(p)} onRemove={() => setRemoving(p)} />)}
          </ul>
        )}
        {last && items.length > 0 && <p id={lastId} className="font-desc text-xs text-description">{s.lastMethod}</p>}
      </CardBody>
      {adding && <AddPasskeyDialog twoFactor={sec.two_factor.enabled} onClose={() => setAdding(false)} />}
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
    </Card>
  )
}

function PasskeyRow({ passkey: p, last, lastId, onRename, onRemove }: { passkey: PasskeyItem; last: boolean; lastId: string; onRename: () => void; onRemove: () => void }) {
  const s = useSecurityText(), lang = useLang()
  return (
    <li className={ROW} data-testid="passkey-row">
      <div className="min-w-0 flex-1">
        <div className="flex min-w-0 items-center gap-1.5">
          <span className="min-w-0 truncate text-base font-medium text-title" title={p.name}>{p.name}</span>
          {p.backup_state && <Badge tone="outline" title={s.syncedHint}>{s.synced}</Badge>}
        </div>
        <p className="mt-0.5 font-desc text-xs text-description">
          <span title={fmtDateTime(lang, p.created_at)}>{s.created} {relTime(lang, p.created_at)}</span>
          {' · '}
          {p.last_used_at ? <span title={fmtDateTime(lang, p.last_used_at)}>{s.lastUsed} {relTime(lang, p.last_used_at)}</span> : s.neverUsed}
        </p>
      </div>
      <div className="flex shrink-0 gap-0.5">
        <Button size="icon-sm" variant="ghost" onClick={onRename} aria-label={`${s.rename} ${p.name}`} title={s.rename}><Pencil /></Button>
        <Button size="icon-sm" variant="ghost" disabled={last} aria-describedby={last ? lastId : undefined} onClick={onRemove} aria-label={`${s.remove} ${p.name}`} title={s.remove}><Trash2 /></Button>
      </div>
    </li>
  )
}

function AddPasskeyDialog({ twoFactor, onClose }: { twoFactor: boolean; onClose: () => void }) {
  const s = useSecurityText(), t = useT(), qc = useQueryClient(), guard = useStepUp()
  const [name, setName] = React.useState('')
  // With two-factor on the ceremony starts only with a code (or recovery code).
  const [proof, setProof] = React.useState<Proof>({ code: '' })
  const add = useMutation({
    gcTime: 0,
    mutationFn: async () => {
      const begin = await guard(() => api.passkeyBegin(twoFactor ? proofBody(proof) : undefined))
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
  const proofErr = useProofError(add.error).text
  return (
    <Dialog open onOpenChange={(open) => { if (!open && !add.isPending) onClose() }}>
      <DialogContent
        title={s.addPasskey}
        description={s.addPasskeyHint}
        dismissible={!add.isPending}
        footer={<>
          <Button type="button" disabled={add.isPending} onClick={onClose}>{t.common.cancel}</Button>
          <Button type="submit" form="add-passkey-form" variant="primary" loading={add.isPending} disabled={twoFactor && !proofReady(proof)}>{s.continue}</Button>
        </>}
      >
        <form id="add-passkey-form" className="flex flex-col gap-4" onSubmit={(ev) => { ev.preventDefault(); if (!add.isPending && (!twoFactor || proofReady(proof))) add.mutate() }}>
          <Field label={s.passkeyName} htmlFor="passkey-name" hint={s.passkeyNameHint} error={nameErr}>
            <Input id="passkey-name" autoFocus maxLength={PASSKEY_NAME_MAX} placeholder={s.passkeyNamePlaceholder} value={name} disabled={add.isPending} onChange={(ev) => setName(ev.target.value)} />
          </Field>
          {twoFactor && (
            <>
              <p className="font-desc text-xs text-description">{s.proofForChange}</p>
              <ProofFields idPrefix="passkey-proof" proof={proof} setProof={(p) => { setProof(p); add.reset() }} error={proofErr} disabled={add.isPending} autoFocus={false} />
            </>
          )}
          {e && !nameErr && !proofErr && <Callout tone="danger">{passkeyErrorText(s, t, e)}</Callout>}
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
  // With two-factor on, linking asks for a code first (signing in through SSO skips the code).
  const [codeFor, setCodeFor] = React.useState<AccountSso>()
  const link = useMutation({
    mutationFn: ({ p, proof }: { p: AccountSso; proof?: Proof }) => guard(() => api.linkSso(p.id, `/o/${encodeURIComponent(org)}/account`, proof && proofBody(proof))),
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
    <Card data-testid="security-sso">
      <CardHeader className={SEC_HEAD} title={s.ssoTitle} description={s.ssoHint} />
      <CardBody className={`${SEC_BODY} flex flex-col gap-3`}>
        {linkError && (
          <Callout tone="danger" action={<Button size="sm" variant="ghost" onClick={onDismissLinkError}>{t.common.close}</Button>}>
            {(s.linkErrors as Record<string, string>)[linkError] ?? s.linkErrors.other}
          </Callout>
        )}
        {sec.sso.length === 0 ? (
          <p className={EMPTY}>{s.ssoNone}</p>
        ) : (
          <ul aria-label={s.ssoTitle} className={ROWS}>
            {sec.sso.map((p) => (
              <SsoRow
                key={p.id}
                provider={p}
                lastLinked={lastLinked(p)}
                lastId={lastId}
                linking={link.isPending && link.variables?.p.id === p.id}
                busy={link.isPending}
                onLink={() => (sec.two_factor.enabled ? setCodeFor(p) : link.mutate({ p }))}
                onUnlink={() => setUnlinking(p)}
              />
            ))}
          </ul>
        )}
        {sec.sso.some(lastLinked) && <p id={lastId} className="font-desc text-xs text-description">{s.lastMethod}</p>}
        {sec.two_factor.enabled && sec.sso.length > 0 && <Callout tone="warn">{s.ssoSkipsTwoFactor}</Callout>}
      </CardBody>
      {codeFor && <LinkSsoDialog provider={codeFor} pending={link.isPending} error={link.error} onSubmit={(proof) => link.mutate({ p: codeFor, proof })} onClose={() => { setCodeFor(undefined); link.reset() }} />}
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
    </Card>
  )
}

function LinkSsoDialog({ provider, pending, error, onSubmit, onClose }: { provider: AccountSso; pending: boolean; error: unknown; onSubmit: (proof: Proof) => void; onClose: () => void }) {
  const s = useSecurityText(), t = useT()
  const [proof, setProof] = React.useState<Proof>({ code: '' })
  const { e, text } = useProofError(error)
  return (
    <Dialog open onOpenChange={(open) => { if (!open && !pending) onClose() }}>
      <DialogContent
        title={`${s.link} ${provider.name}`}
        description={s.proofForChange}
        className="sm:max-w-md"
        dismissible={!pending}
        footer={<>
          <Button type="button" disabled={pending} onClick={onClose}>{t.common.cancel}</Button>
          <Button type="submit" form="sso-link-form" variant="primary" loading={pending} disabled={!proofReady(proof)}>{s.continue}</Button>
        </>}
      >
        <form id="sso-link-form" className="flex flex-col gap-4" onSubmit={(ev) => { ev.preventDefault(); if (proofReady(proof) && !pending) onSubmit(proof) }}>
          <ProofFields idPrefix="sso-link" proof={proof} setProof={setProof} error={text} disabled={pending} />
          <Callout tone="warn">{s.ssoSkipsTwoFactor}</Callout>
          {e && !text && <Callout tone="danger">{errorText(t, e)}</Callout>}
        </form>
      </DialogContent>
    </Dialog>
  )
}

function SsoRow({ provider: p, lastLinked, lastId, linking, busy, onLink, onUnlink }: { provider: AccountSso; lastLinked: boolean; lastId: string; linking: boolean; busy: boolean; onLink: () => void; onUnlink: () => void }) {
  const s = useSecurityText(), lang = useLang()
  return (
    <li className={ROW} data-testid="sso-row">
      <div className="min-w-0 flex-1">
        <div className="flex min-w-0 items-center gap-1.5">
          <span className="min-w-0 truncate text-base font-medium text-title" title={p.name}>{p.name}</span>
          {!p.enabled && <Badge tone="outline" title={s.providerDisabledHint}>{s.providerDisabled}</Badge>}
        </div>
        <p className="mt-0.5 flex min-w-0 items-start gap-1.5 font-desc text-xs text-description">
          <Dot tone={p.linked && p.enabled ? 'ok' : 'neutral'} className="mt-[5px]" />
          <span className="min-w-0 [overflow-wrap:anywhere]">
            {p.linked ? <>
              <span className="text-subtitle">{s.linkedAs(p.linked.email)}</span>
              {' · '}
              <span title={fmtDateTime(lang, p.linked.created_at)}>{s.linkedOn} {relTime(lang, p.linked.created_at)}</span>
              {' · '}
              {p.linked.last_used_at ? <span title={fmtDateTime(lang, p.linked.last_used_at)}>{s.lastUsed} {relTime(lang, p.linked.last_used_at)}</span> : s.neverUsed}
            </> : s.notLinked}
          </span>
        </p>
        {/* Only a linked identity leaves the user something to do about a disabled provider. */}
        {!p.enabled && p.linked && <p className="mt-1 font-desc text-xs text-description">{s.providerDisabledHint}</p>}
      </div>
      {p.linked ? (
        <Button size="sm" variant="outline" className="shrink-0" disabled={lastLinked} aria-describedby={lastLinked ? lastId : undefined} onClick={onUnlink} aria-label={`${s.unlink} ${p.name}`}>{s.unlink}</Button>
      ) : p.enabled ? (
        <Button size="sm" variant="outline" className="shrink-0" loading={linking} disabled={busy} onClick={onLink} aria-label={`${s.link} ${p.name}`}>{s.link}</Button>
      ) : null}
    </li>
  )
}

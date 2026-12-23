import * as React from 'react'
import { Link, useNavigate } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { api, ApiError } from '@/lib/api'
import { q } from '@/lib/queries'
import type { InvitationInfo } from '@/lib/types'
import { errorText, useT } from '@/i18n'
import { useAccountText } from '@/i18n/accounts'
import { useSecurityText } from '@/i18n/security'
import { cleanCode, cleanRecoveryCode, formatRecoveryCode, isCode, isRecoveryCode } from '@/lib/two-factor'
import { AuthLayout } from './auth-layout'
import { Button } from './ui/button'
import { Field, Input } from './ui/input'
import { Callout, Skeleton } from './ui/feedback'

// Fragment credentials never reach access logs or Referer headers. Remove them from browser
// history after reading, and keep them only in the mounted page's state.
function useLinkToken() {
  const [link] = React.useState(() => {
    const p = new URLSearchParams(typeof window !== 'undefined' ? window.location.hash.slice(1) : '')
    return {org: p.get('org') ?? '', token: p.get('token') ?? ''}
  })
  React.useEffect(() => { window.history.replaceState(window.history.state, '', window.location.pathname + window.location.search) }, [])
  return link
}
function BackToLogin() {const a = useAccountText(); return <Link to="/login" className="mt-6 inline-block text-sm font-medium text-primary hover:underline">{a.login}</Link>}
function PasswordFields({ password, confirm, setPassword, setConfirm, disabled }: {password: string; confirm: string; setPassword: (v:string)=>void; setConfirm: (v:string)=>void; disabled: boolean}) {
  const a = useAccountText()
  return <><Field label={a.newPassword} htmlFor="new-password" hint={a.passwordHint}><Input id="new-password" type="password" autoComplete="new-password" required minLength={8} maxLength={1024} value={password} disabled={disabled} onChange={(e) => setPassword(e.target.value)} /></Field><Field label={a.confirmPassword} htmlFor="confirm-password" error={confirm && confirm !== password ? a.mismatch : undefined}><Input id="confirm-password" type="password" autoComplete="new-password" required minLength={8} maxLength={1024} value={confirm} disabled={disabled} onChange={(e) => setConfirm(e.target.value)} /></Field></>
}
export function RegisterPage() {
  const a = useAccountText(), t = useT(), qc = useQueryClient(), navigate = useNavigate()
  const state = useQuery({queryKey:['registration'],queryFn:api.registration,staleTime:0})
  const [email,setEmail] = React.useState(''), [name,setName] = React.useState(''), [org,setOrg] = React.useState('')
  const [slug,setSlug] = React.useState('')
  const [password,setPassword] = React.useState(''), [confirm,setConfirm] = React.useState('')
  const register = useMutation({gcTime:0,mutationFn: async () => {
    await api.register({email,name,org_name:org,org_slug:slug,password}); setPassword('');setConfirm('');qc.clear();await qc.fetchQuery(q.me());await navigate({to:'/console'})
  }})
  return <AuthLayout><h1 className="text-3xl font-medium text-title">{a.register}</h1><p className="mt-2 font-desc text-description">{a.registerHint}</p>
    {state.isPending ? <Skeleton className="mt-6 h-40 w-full" /> : state.isError ? <Callout tone="danger" className="mt-6">{errorText(t,state.error)}<Button onClick={() => state.refetch()}>{t.common.retry}</Button></Callout> : !state.data.allow_registration ? <Callout className="mt-6">{a.registrationClosed}</Callout> : <form className="mt-6 space-y-4" onSubmit={(e) => {e.preventDefault();if(password===confirm) register.mutate()}}>
      <Field label={t.auth.email} htmlFor="register-email"><Input id="register-email" type="email" autoComplete="username" required maxLength={254} value={email} disabled={register.isPending} onChange={(e) => setEmail(e.target.value)} /></Field>
      <Field label={a.name} htmlFor="register-name"><Input id="register-name" autoComplete="name" required maxLength={100} value={name} disabled={register.isPending} onChange={(e) => setName(e.target.value)} /></Field>
      <Field label={a.orgName} htmlFor="register-org"><Input id="register-org" required maxLength={100} value={org} disabled={register.isPending} onChange={(e) => setOrg(e.target.value)} /></Field>
      <Field label={t.nav.newOrgSlug} htmlFor="register-org-slug" hint={t.nav.newOrgSlugHint}><Input id="register-org-slug" minLength={5} maxLength={8} pattern="[a-z0-9]{5,8}" autoCapitalize="none" spellCheck={false} value={slug} disabled={register.isPending} onChange={(e) => setSlug(e.target.value.toLowerCase())} /></Field>
      <PasswordFields {...{password,confirm,setPassword,setConfirm}} disabled={register.isPending} />
      {register.error && <Callout tone="danger">{errorText(t,register.error)}</Callout>}
      <Button type="submit" variant="primary" className="w-full" loading={register.isPending} disabled={!password || password !== confirm}>{a.register}</Button>
    </form>}<BackToLogin />
  </AuthLayout>
}
export function InvitePage() {
  const a = useAccountText(), t = useT(), qc = useQueryClient(), navigate = useNavigate(), link = useLinkToken()
  const [info,setInfo] = React.useState<InvitationInfo | null>(null), [error,setError] = React.useState<unknown>(null)
  const [attempt,setAttempt] = React.useState(0)
  const [name,setName] = React.useState(''), [password,setPassword] = React.useState(''), [confirm,setConfirm] = React.useState('')
  // An existing account with two-factor answers 401 two_factor_required to the password alone: ask for a code and send it again.
  const sx = useSecurityText()
  const [needsCode,setNeedsCode] = React.useState(false), [recovery,setRecovery] = React.useState(false), [second,setSecond] = React.useState('')
  const secondReady = !needsCode || (recovery ? isRecoveryCode(second) : isCode(second))
  React.useEffect(() => {
    let active = true
    api.inspectInvitation(link).then((v) => {if(active) {setInfo(v);setError(null)}}).catch((e) => {if(active) setError(e)})
    return () => {active = false}
  }, [link, attempt])
  const accept = useMutation({gcTime:0,mutationFn: async () => {
    const v = await api.acceptInvitation({...link,name,password,...(needsCode ? (recovery ? {recovery_code:second} : {code:second}) : {})});setPassword('');setConfirm('');setSecond('');qc.clear();await qc.fetchQuery(q.me());await navigate({to:'/o/$org',params:{org:v.org_id}})
  }})
  React.useEffect(() => {if (accept.error instanceof ApiError && accept.error.code === 'two_factor_required') setNeedsCode(true)}, [accept.error])
  const codeProblem = needsCode && accept.error instanceof ApiError && accept.error.code === 'bad_code' ? sx.codeExpiredOrWrong : undefined
  const invalid = (e:unknown) => e instanceof ApiError && e.status === 404
  return <AuthLayout><h1 className="text-3xl font-medium text-title">{info?.org_name ?? a.inviteTitle}</h1>
    {error ? <Callout tone="danger" className="mt-6">{invalid(error) ? a.invalidLink : errorText(t,error)}{!invalid(error) && <Button onClick={() => {setError(null);setAttempt(attempt+1)}}>{t.common.retry}</Button>}</Callout> : !info ? <Skeleton className="mt-6 h-40 w-full" /> : <>
      <p className="mt-2 font-desc text-description">{info.existing_user ? a.existingHint : a.newHint}</p>
      <form className="mt-6 space-y-4" onSubmit={(e) => {e.preventDefault();if(info.existing_user || password===confirm) accept.mutate()}}>
        <Field label={t.auth.email} htmlFor="accept-email"><Input id="accept-email" value={info.email} autoComplete="username" readOnly /></Field>
        <p className="text-sm text-description">{t.members.role}: {t.roles[info.role]}</p>
        {!info.existing_user && <Field label={a.name} htmlFor="accept-name"><Input id="accept-name" required autoComplete="name" maxLength={100} value={name} disabled={accept.isPending} onChange={(e) => setName(e.target.value)} /></Field>}
        {info.existing_user ? <Field label={t.auth.password} htmlFor="accept-password"><Input id="accept-password" type="password" autoComplete="current-password" required maxLength={1024} value={password} disabled={accept.isPending} onChange={(e) => setPassword(e.target.value)} /></Field> : <PasswordFields {...{password,confirm,setPassword,setConfirm}} disabled={accept.isPending} />}
        {info.existing_user && needsCode && <Field label={recovery ? sx.recoveryField : sx.codeLabel} htmlFor="accept-code" hint={codeProblem ? undefined : recovery ? sx.verifyRecoveryHint : sx.verifyCodeHint} error={codeProblem}>
          {recovery
            ? <Input id="accept-code" className="font-mono" autoComplete="off" autoCapitalize="none" spellCheck={false} autoFocus maxLength={14} placeholder={sx.recoveryPlaceholder} value={second} disabled={accept.isPending} onChange={(e) => setSecond(formatRecoveryCode(cleanRecoveryCode(e.target.value)))} />
            : <Input id="accept-code" className="font-mono tracking-[0.3em] placeholder:tracking-normal" inputMode="numeric" autoComplete="one-time-code" maxLength={7} autoFocus placeholder={sx.codePlaceholder} value={second} disabled={accept.isPending} onChange={(e) => setSecond(cleanCode(e.target.value))} />}
          <button type="button" disabled={accept.isPending} onClick={() => {setRecovery(!recovery);setSecond('')}} className="mt-1 self-start text-sm text-subtitle underline underline-offset-[3px] hover:text-title">{recovery ? sx.useApp : sx.useRecovery}</button>
        </Field>}
        {accept.error && !(accept.error instanceof ApiError && accept.error.code === 'two_factor_required') && !codeProblem && <Callout tone="danger">{invalid(accept.error) ? a.invalidLink : accept.error instanceof ApiError && accept.error.status === 401 ? t.errors.loginFailed : errorText(t,accept.error)}</Callout>}
        <Button type="submit" variant="primary" className="w-full" loading={accept.isPending} disabled={!password || !secondReady || (!info.existing_user && password !== confirm)}>{a.accept}</Button>
      </form>
    </>}<BackToLogin /></AuthLayout>
}
export function ResetPasswordPage() {
  const a = useAccountText(), t = useT(), qc = useQueryClient(), link = useLinkToken()
  const [password,setPassword] = React.useState(''), [confirm,setConfirm] = React.useState('')
  const reset = useMutation({gcTime:0,mutationFn: async () => {await api.resetPassword({token:link.token,password});setPassword('');setConfirm('');qc.clear()}})
  return <AuthLayout><h1 className="text-3xl font-medium text-title">{a.resetTitle}</h1>
    {!link.token ? <Callout tone="danger" className="mt-6">{a.invalidLink}</Callout> : reset.isSuccess ? <Callout className="mt-6">{a.resetDone}</Callout> : <form className="mt-6 space-y-4" onSubmit={(e) => {e.preventDefault();if(password===confirm) reset.mutate()}}>
      <PasswordFields {...{password,confirm,setPassword,setConfirm}} disabled={reset.isPending} />
      {reset.error && <Callout tone="danger">{reset.error instanceof ApiError && reset.error.status === 404 ? a.invalidLink : errorText(t,reset.error)}</Callout>}
      <Button type="submit" variant="primary" className="w-full" loading={reset.isPending} disabled={!password || password!==confirm}>{a.resetTitle}</Button>
    </form>}<BackToLogin /></AuthLayout>
}

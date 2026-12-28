import * as React from 'react'
import { Link, createFileRoute, redirect, useNavigate } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ChevronDown, Fingerprint, KeyRound, Lock, Mail, Sparkles, UserRound } from 'lucide-react'
import { api, ApiError, ssoStartUrl } from '@/lib/api'
import type { SignInResult } from '@/lib/types'
import { sameSitePath } from '@/lib/account-security'
import { conditionalMediationSupported, getPasskey, webauthnFailure, webauthnSupported } from '@/lib/webauthn'
import { useSecurityText } from '@/i18n/security'
import { formatDemoHours, useDemoText } from '@/i18n/demo'
import { buttonVariants } from '@/components/ui/button'
import { passkeyErrorText } from '@/components/step-up'
import { LoginTwoFactorStep } from '@/components/login-two-factor'
import { cn } from '@/lib/utils'
import { q } from '@/lib/queries'
import { loginNext } from '@/lib/protection'
import { useLang, useT, errorText } from '@/i18n'
import { AuthLayout } from '@/components/auth-layout'
import { AuthSkeleton } from '@/components/auth-skeleton'
import { Button } from '@/components/ui/button'
import { Input, Label } from '@/components/ui/input'
import { Callout, Skeleton } from '@/components/ui/feedback'
import { Segmented } from '@/components/common'

export const Route = createFileRoute('/login')({
  // sso_error: an SSO sign-in that came back without a session (read once, then removed).
  validateSearch: (s: Record<string, unknown>): { next?: string; sso_error?: string } => {
    const n = loginNext(s.next)
    return { ...(n ? { next: n.href } : {}), ...(typeof s.sso_error === 'string' && s.sso_error ? { sso_error: s.sso_error } : {}) }
  },
  beforeLoad: async ({ context, search }) => {
    const setup = await context.queryClient.fetchQuery(q.setup())
    if (setup.needs_setup) throw redirect({ to: '/setup' })
    const me = await context.queryClient.ensureQueryData(q.me())
    if (me) {
      // Already signed in. The preview gate (/gate/*) sent the browser here: it is a server
      // route, so hand it back with a real page load and keep the skeleton up meanwhile.
      const n = loginNext(search.next)
      if (n?.full) {
        window.location.assign(n.href)
        await new Promise(() => {})
      }
      throw redirect({ to: '/console' })
    }
  },
  pendingComponent: AuthSkeleton,
  component: LoginPage,
})

function LoginPage() {
  const t = useT()
  const lang = useLang()
  const sx = useSecurityText()
  const d = useDemoText()
  const registration = useQuery({queryKey:['registration'], queryFn:api.registration, staleTime:0})
  const methods = useQuery({ queryKey: ['auth-methods'], queryFn: api.signInMethods, staleTime: 0, retry: false })
  const demoModeOn = !!methods.data?.demo_mode
  const demoHours = formatDemoHours(lang, methods.data?.demo_ttl_seconds ?? 14400)
  const { next, sso_error } = Route.useSearch()
  const [showAdminLogin, setShowAdminLogin] = React.useState(!!sso_error)
  const qc = useQueryClient()
  const navigate = useNavigate()
  const [email, setEmail] = React.useState('')
  const [password, setPassword] = React.useState('')
  const [ssoError, setSsoError] = React.useState<string>()
  React.useEffect(() => {
    if (!sso_error) return
    setSsoError(sso_error)
    setShowAdminLogin(true)
    void navigate({ to: '/login', search: next ? { next } : {}, replace: true })
  }, [sso_error, next, navigate])
  const signedIn = async () => {
    // Nothing cached before this sign-in (a previous account's data) may show for this one.
    qc.clear()
    // ensureQueryData in route guards returns stale data, so load the new session now.
    await qc.fetchQuery({ ...q.me(), staleTime: 0 })
    const n = loginNext(next)
    if (n?.full) window.location.assign(n.href)
    else if (n) navigate({ href: n.href })
    else navigate({ to: '/console' })
  }
  // A first factor that was right but needs a code: the challenge of the second step.
  const [challenge, setChallenge] = React.useState<string | null>(null)
  const [expired, setExpired] = React.useState(false)
  const afterFirstFactor = (r: SignInResult) => {
    if ('two_factor_required' in r) { setChallenge(r.challenge); setExpired(false); return Promise.resolve() }
    return signedIn()
  }
  const login = useMutation({
    mutationFn: () => api.login({ email, password }),
    gcTime: 0,
    onSuccess: afterFirstFactor,
  })
  const demoSignIn = useMutation({
    mutationFn: () => api.demoLogin(),
    gcTime: 0,
    onSuccess: signedIn,
  })
  const emailCodeOn = !!methods.data?.email_code
  const [tabPick, setTabPick] = React.useState<'code' | 'password'>('code')
  const tab = emailCodeOn ? tabPick : 'password'
  const [step, setStep] = React.useState<'ask' | 'verify'>('ask')
  const [code, setCode] = React.useState('')
  const [sentTo, setSentTo] = React.useState('')
  const [cooldown, setCooldown] = React.useState(0)
  const [localError, setLocalError] = React.useState<string | null>(null)
  React.useEffect(() => {
    if (cooldown <= 0) return
    const id = window.setTimeout(() => setCooldown((c) => c - 1), 1000)
    return () => window.clearTimeout(id)
  }, [cooldown])
  const sendCode = useMutation({
    mutationFn: (to: string) => api.sendLoginCode(to),
    gcTime: 0,
    onSuccess: (_d, to) => { setSentTo(to); setStep('verify'); setCode(''); setCooldown(60) },
    onError: (e, to) => {
      // Rate limited means a code for this address is already on its way: wait it out on step 2.
      if (e instanceof ApiError && e.status === 429) {
        setSentTo(to); setStep('verify'); setCode(''); setCooldown(e.retryAfter && e.retryAfter > 0 ? e.retryAfter : 60)
      }
    },
  })
  const verify = useMutation({
    mutationFn: () => api.verifyLoginCode(sentTo, code),
    gcTime: 0,
    onSuccess: afterFirstFactor,
  })
  const resetErrors = () => { login.reset(); sendCode.reset(); verify.reset(); setLocalError(null) }
  const pickTab = (v: 'code' | 'password') => { resetErrors(); setTabPick(v) }
  const changeEmail = () => { resetErrors(); setStep('ask'); setCode(''); setCooldown(0) }
  const passkeysOn = !!methods.data?.passkeys
  const [supported, setSupported] = React.useState(false)
  React.useEffect(() => setSupported(webauthnSupported()), [])
  // Passkey suggestions in the email field's autofill. The button aborts this and starts its own
  // flow (each flow is single use); `round` restarts autofill after the button gives up.
  const conditional = React.useRef<AbortController | null>(null)
  const [round, setRound] = React.useState(0)
  const [autofillError, setAutofillError] = React.useState<unknown>(null)
  React.useEffect(() => {
    if (!passkeysOn || (demoModeOn && !showAdminLogin)) return
    const ctl = new AbortController()
    conditional.current = ctl
    void (async () => {
      if (!(await conditionalMediationSupported()) || ctl.signal.aborted) return
      const begin = await api.passkeyLoginBegin(true)
      if (ctl.signal.aborted) return
      const credential = await getPasskey(begin.options.publicKey, { conditional: true, signal: ctl.signal })
      await api.passkeyLoginFinish(begin.flow, credential)
      await signedIn()
    })().catch((e) => {
      // Aborts and dismissed prompts are normal; a server refusal is worth showing.
      if (!ctl.signal.aborted && e instanceof ApiError) setAutofillError(e)
    })
    return () => ctl.abort()
  }, [passkeysOn, demoModeOn, showAdminLogin, round])
  const passkey = useMutation({
    gcTime: 0,
    mutationFn: async () => {
      conditional.current?.abort()
      setAutofillError(null)
      const begin = await api.passkeyLoginBegin(false)
      const credential = await getPasskey(begin.options.publicKey)
      await api.passkeyLoginFinish(begin.flow, credential)
    },
    onSuccess: signedIn,
    onError: () => setRound((r) => r + 1),
  })
  const passkeyErr = passkey.error ?? autofillError
  const failure = webauthnFailure(passkeyErr)
  const passkeyMsg = !passkeyErr || failure === 'aborted' || failure === 'cancelled' ? null
    : failure ? passkeyErrorText(sx, t, passkeyErr)
    : passkeyErr instanceof ApiError && passkeyErr.status === 401 ? sx.passkeyLoginFailed
    : passkeyErr instanceof ApiError && passkeyErr.status === 404 ? sx.passkeyFlowExpired
    : passkeyErr instanceof ApiError && passkeyErr.code === 'unavailable' ? sx.passkeysUnavailable
    : errorText(t, passkeyErr)
  const sso = methods.data?.sso ?? []
  const ssoNext = sameSitePath(next) ?? '/console'
  const alternatives = (passkeysOn && supported) || sso.length > 0
  const pair = sso.length === 2
  const codeTab = tab === 'code'
  const codeStep = codeTab && step === 'verify'
  const errText = (e: unknown) => (e instanceof ApiError && e.status === 401 ? t.errors.loginFailed : errorText(t, e))
  const passwordMsg = login.error ? errText(login.error) : null
  const askMsg = sendCode.error && !(sendCode.error instanceof ApiError && sendCode.error.status === 429) ? errorText(t, sendCode.error) : null
  const verifyMsg = localError ?? (verify.error ? (verify.error instanceof ApiError && verify.error.status === 401 ? t.auth.badCode : errorText(t, verify.error)) : null) ?? askMsg
  const submitCode = () => {
    if (!/^\d{6}$/.test(code)) { setLocalError(t.auth.codeInvalid); return }
    setLocalError(null)
    verify.mutate()
  }
  if (challenge) {
    return (
      <LoginTwoFactorStep
        challenge={challenge}
        onDone={signedIn}
        onBack={() => { setChallenge(null); setPassword(''); login.reset(); verify.reset() }}
        onExpired={() => { setChallenge(null); setPassword(''); setExpired(true); setShowAdminLogin(true); login.reset(); verify.reset(); setStep('ask'); setCode('') }}
      />
    )
  }
  return (
    <AuthLayout>
      <h1 className="text-[26px]/[34px] font-medium tracking-[-0.01em] text-title">{t.auth.loginTitle}</h1>
      <p className="mt-1.5 font-desc text-md/6 text-description">{t.auth.loginSubtitle}</p>
      {methods.isPending ? <SignInSkeleton /> : (<>
      {demoModeOn && (
        <div className="mt-6 flex flex-col gap-3 rounded-lg border border-border bg-surface-medium p-4" data-testid="demo-login-card">
          <div className="inline-flex items-center gap-1.5 text-xs font-medium text-subtitle">
            <Sparkles aria-hidden className="size-3.5 text-title" />
            {d.loginBadge}
          </div>
          <p className="font-desc text-sm/5 text-description">{d.loginHint(demoHours)}</p>
          {demoSignIn.error && <Note tone="danger">{errorText(t, demoSignIn.error)}</Note>}
          <Button
            type="button"
            variant="primary"
            size="lg"
            className={cn(ctl, 'mt-1')}
            loading={demoSignIn.isPending}
            onClick={() => demoSignIn.mutate()}
          >
            {!demoSignIn.isPending && <Sparkles aria-hidden />}
            {demoSignIn.isPending ? d.loginJoining : d.loginCta}
          </Button>
          <button
            type="button"
            onClick={() => setShowAdminLogin((v) => !v)}
            className="mt-1 inline-flex items-center justify-center gap-1 font-desc text-xs text-description hover:text-title"
          >
            <span>{showAdminLogin ? d.adminSignInHide : d.adminSignInToggle}</span>
            <ChevronDown aria-hidden className={cn('size-3.5 transition-transform', showAdminLogin && 'rotate-180')} />
          </button>
        </div>
      )}
      {(!demoModeOn || showAdminLogin) && (<>
      {emailCodeOn && (
        <Segmented
          aria-label={t.auth.loginMethods}
          value={tab}
          onChange={pickTab}
          className="mt-6 w-full max-sm:h-[52px] [&>button]:flex-1 [&>button]:justify-center"
          options={[{ value: 'code', label: t.auth.tabCode }, { value: 'password', label: t.auth.tabPassword }]}
        />
      )}
      <div className={cn('flex flex-col gap-4', emailCodeOn ? 'mt-5' : 'mt-6')}>
        {expired && <Callout tone="danger">{sx.challengeExpired}</Callout>}
        {ssoError && <Callout tone="danger">{(sx.ssoErrors as Record<string, string>)[ssoError] ?? sx.ssoErrors.other}</Callout>}
        {codeTab && step === 'ask' && (
          <form
            className="flex flex-col gap-4"
            onSubmit={(e) => {
              e.preventDefault()
              sendCode.mutate(email.trim())
            }}
          >
            <EmailField id="email" passkeysOn={passkeysOn} value={email} onChange={setEmail} t={t} />
            {askMsg && <Note tone="danger">{askMsg}</Note>}
            <Button type="submit" variant="primary" size="lg" className={cn(ctl, 'mt-1')} loading={sendCode.isPending}>
              {!sendCode.isPending && <Mail aria-hidden />}
              {sendCode.isPending ? t.auth.sendingCode : t.auth.sendCode}
            </Button>
          </form>
        )}
        {codeStep && (
          <form
            className="flex flex-col gap-4"
            onSubmit={(e) => {
              e.preventDefault()
              submitCode()
            }}
          >
            <div className="rounded-md border border-info-border bg-info-bg px-3 py-2.5 font-desc text-base text-info-fg [overflow-wrap:anywhere]">
              {t.auth.codeSent[0]}<span className="font-mono text-sm">{sentTo}</span>{t.auth.codeSent[1]}{' '}
              <button type="button" onClick={changeEmail} className="font-bold underline underline-offset-[3px] max-sm:-my-3 max-sm:py-3">{t.auth.changeEmail}</button>
            </div>
            <div className="flex min-w-0 flex-col gap-1.5">
              <Label htmlFor="login-code">{t.auth.code}</Label>
              <div className="flex gap-2">
                <Input
                  id="login-code"
                  className={cn('flex-1 px-3.5 font-mono text-lg tracking-[0.3em] max-sm:h-11', 'placeholder:tracking-normal')}
                  inputMode="numeric"
                  autoComplete="one-time-code"
                  maxLength={6}
                  autoFocus
                  placeholder={t.auth.codePlaceholder}
                  aria-invalid={verifyMsg ? true : undefined}
                  value={code}
                  onChange={(e) => { setCode(e.target.value.replace(/\D/g, '').slice(0, 6)); verify.reset(); setLocalError(null) }}
                />
                <Button
                  type="button"
                  variant="secondary"
                  size="lg"
                  className="px-3.5 max-sm:h-11 disabled:bg-secondary disabled:text-helper"
                  disabled={cooldown > 0}
                  loading={sendCode.isPending}
                  onClick={() => sendCode.mutate(sentTo)}
                >
                  {cooldown > 0 ? t.auth.resendIn(cooldown) : t.auth.resend}
                </Button>
              </div>
            </div>
            {verifyMsg && <Note tone="danger">{verifyMsg}</Note>}
            <Button type="submit" variant="primary" size="lg" className={cn(ctl, 'mt-1')} loading={verify.isPending}>
              {verify.isPending ? t.auth.loggingIn : t.auth.login}
            </Button>
          </form>
        )}
        {!codeTab && (
          <form
            className="flex flex-col gap-4"
            onSubmit={(e) => {
              e.preventDefault()
              login.mutate()
            }}
          >
            <EmailField id="email" passkeysOn={passkeysOn} value={email} onChange={setEmail} t={t} />
            <div className="flex min-w-0 flex-col gap-1.5">
              <div className="flex items-baseline justify-between gap-3">
                <Label htmlFor="password">{t.auth.password}</Label>
                {emailCodeOn && (
                  <button type="button" onClick={() => pickTab('code')} className="text-sm text-subtitle hover:text-title max-sm:-my-3 max-sm:py-3">{t.auth.forgotPassword}</button>
                )}
              </div>
              <Input id="password" type="password" autoComplete="current-password" required className="max-sm:h-11" value={password} onChange={(e) => setPassword(e.target.value)} />
            </div>
            {passwordMsg && <Note tone="danger">{passwordMsg}</Note>}
            <Button type="submit" variant="primary" size="lg" className={cn(ctl, 'mt-1')} loading={login.isPending}>
              {login.isPending ? t.auth.loggingIn : t.auth.login}
            </Button>
          </form>
        )}
      </div>
      {alternatives && (
        <div className="mt-6 flex flex-col gap-2" data-testid="login-alternatives">
          <div className="flex items-center gap-3 font-desc text-xs text-description" aria-hidden><span className="h-px flex-1 bg-border-light" />{sx.or}<span className="h-px flex-1 bg-border-light" /></div>
          {passkeysOn && supported && (
            <Button type="button" variant="outline" size="lg" className={cn(ctl, 'text-title')} loading={passkey.isPending} disabled={login.isPending || verify.isPending} onClick={() => passkey.mutate()}>
              {!passkey.isPending && <Fingerprint aria-hidden />}{sx.passkeySignIn}
            </Button>
          )}
          {passkeyMsg && <Callout tone="danger">{passkeyMsg}</Callout>}
          {sso.length > 0 && (
            <div className={cn('grid gap-2', pair ? 'grid-cols-2' : 'grid-cols-1')}>
              {sso.map((p) => (
                <a key={p.id} href={ssoStartUrl(p.id, ssoNext)} className={cn(buttonVariants({ variant: 'outline', size: 'lg' }), 'min-w-0 gap-2 px-3 text-title max-sm:h-11 [&_svg]:size-4')}>
                  {p.id === 'google' ? <GoogleMark /> : <KeyRound aria-hidden />}
                  <span className="truncate">{pair ? p.name : sx.continueWith(p.name)}</span>
                </a>
              ))}
            </div>
          )}
        </div>
      )}
      </>)}
      {registration.data?.allow_registration && (
        <p className="mt-5 font-desc text-base text-description">
          {t.auth.registerPrompt}<Link to="/register" className="font-bold text-title underline underline-offset-[3px]">{t.auth.register}</Link>
        </p>
      )}
      <div className="mt-6 flex flex-col gap-2 border-t border-border-light pt-4">
        <FineLine icon={Lock}>{codeTab ? t.auth.loginFineCode : t.auth.loginFine[0]}</FineLine>
        {!registration.data?.allow_registration && <FineLine icon={UserRound}>{t.auth.loginFine[1]}</FineLine>}
      </div>
      </>)}
    </AuthLayout>
  )
}

/**
 * The form waits for /auth/methods: drawing the password form first and switching to the code
 * tab once it answers would flash on every visit. Two fields and a button, close to both forms.
 */
function SignInSkeleton() {
  return (
    <div className="mt-6 flex flex-col gap-4" aria-hidden>
      {[0, 1].map((i) => (
        <div key={i} className="flex flex-col gap-1.5">
          <Skeleton className="h-4 w-12" />
          <Skeleton className="h-10 w-full rounded-sm max-sm:h-11" />
        </div>
      ))}
      <Skeleton className="mt-1 h-10 w-full rounded-full max-sm:h-11" />
    </div>
  )
}

// Every control is 40px, 44px on a phone (touch targets); lg's 18px icons become the design's 16px.
const ctl = 'w-full max-sm:h-11 [&_svg]:size-4'

function EmailField({ id, passkeysOn, value, onChange, t }: { id: string; passkeysOn: boolean; value: string; onChange: (v: string) => void; t: ReturnType<typeof useT> }) {
  return (
    <div className="flex min-w-0 flex-col gap-1.5">
      <Label htmlFor={id}>{t.auth.email}</Label>
      <Input id={id} type="email" className="max-sm:h-11" placeholder="you@example.com" autoComplete={passkeysOn ? 'username webauthn' : 'username'} autoFocus required value={value} onChange={(e) => onChange(e.target.value)} />
    </div>
  )
}

// A plain boxed message (the design has no icon on these).
function Note({ tone, children }: { tone: 'danger'; children: React.ReactNode }) {
  return <div role={tone === 'danger' ? 'alert' : undefined} className="rounded-md border border-danger-border bg-danger-bg px-3 py-2.5 font-desc text-base text-danger-fg">{children}</div>
}

function FineLine({ icon: Icon, children }: { icon: React.ComponentType<{ className?: string }>; children: React.ReactNode }) {
  return (
    <p className="flex items-start gap-2 font-desc text-xs/5 text-description">
      <Icon className="mt-[3px] size-3.5 shrink-0" />
      <span>{children}</span>
    </p>
  )
}

// Monochrome Google G: the four arcs as tints of currentColor.
function GoogleMark() {
  return (
    <svg viewBox="0 0 24 24" aria-hidden>
      <path fill="currentColor" d="M21.6 12.23c0-.7-.06-1.37-.18-2.02H12v3.82h5.38a4.6 4.6 0 0 1-2 3.02v2.5h3.24c1.9-1.75 2.98-4.32 2.98-7.32Z" />
      <path fill="currentColor" opacity=".75" d="M12 22c2.7 0 4.96-.9 6.62-2.43l-3.24-2.5c-.9.6-2.04.95-3.38.95-2.6 0-4.8-1.75-5.59-4.11H3.07v2.58A10 10 0 0 0 12 22Z" />
      <path fill="currentColor" opacity=".55" d="M6.41 13.91a6 6 0 0 1 0-3.82V7.51H3.07a10 10 0 0 0 0 8.98l3.34-2.58Z" />
      <path fill="currentColor" opacity=".9" d="M12 5.98c1.47 0 2.79.5 3.83 1.5l2.87-2.87A9.6 9.6 0 0 0 12 2a10 10 0 0 0-8.93 5.51l3.34 2.58C7.2 7.73 9.4 5.98 12 5.98Z" />
    </svg>
  )
}

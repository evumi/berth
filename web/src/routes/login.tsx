import * as React from 'react'
import { useAccountText } from '@/i18n/accounts'
import { Link, createFileRoute, redirect, useNavigate } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Fingerprint, Lock, UserRound } from 'lucide-react'
import { api, ApiError, ssoStartUrl } from '@/lib/api'
import { sameSitePath } from '@/lib/account-security'
import { conditionalMediationSupported, getPasskey, webauthnFailure, webauthnSupported } from '@/lib/webauthn'
import { useSecurityText } from '@/i18n/security'
import { buttonVariants } from '@/components/ui/button'
import { passkeyErrorText } from '@/components/step-up'
import { cn } from '@/lib/utils'
import { q } from '@/lib/queries'
import { loginNext } from '@/lib/protection'
import { useT, errorText } from '@/i18n'
import { AuthLayout, AuthSkeleton } from '@/components/shell'
import { Button } from '@/components/ui/button'
import { Field, Input } from '@/components/ui/input'
import { Callout } from '@/components/ui/feedback'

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
      throw redirect({ to: '/' })
    }
  },
  pendingComponent: AuthSkeleton,
  component: LoginPage,
})

function LoginPage() {
  const t = useT()
  const a = useAccountText()
  const sx = useSecurityText()
  const registration = useQuery({queryKey:['registration'], queryFn:api.registration, staleTime:0})
  const methods = useQuery({ queryKey: ['auth-methods'], queryFn: api.signInMethods, staleTime: 0, retry: false })
  const qc = useQueryClient()
  const navigate = useNavigate()
  const { next, sso_error } = Route.useSearch()
  const [email, setEmail] = React.useState('')
  const [password, setPassword] = React.useState('')
  const [ssoError, setSsoError] = React.useState<string>()
  React.useEffect(() => {
    if (!sso_error) return
    setSsoError(sso_error)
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
    else navigate({ to: '/' })
  }
  const login = useMutation({
    mutationFn: () => api.login({ email, password }),
    gcTime: 0,
    onSuccess: signedIn,
  })
  const passkeysOn = !!methods.data?.passkeys
  const [supported, setSupported] = React.useState(false)
  React.useEffect(() => setSupported(webauthnSupported()), [])
  // Passkey suggestions in the email field's autofill. The button aborts this and starts its own
  // flow (each flow is single use); `round` restarts autofill after the button gives up.
  const conditional = React.useRef<AbortController | null>(null)
  const [round, setRound] = React.useState(0)
  const [autofillError, setAutofillError] = React.useState<unknown>(null)
  React.useEffect(() => {
    if (!passkeysOn) return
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
  }, [passkeysOn, round])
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
  const ssoNext = sameSitePath(next)
  const alternatives = (passkeysOn && supported) || sso.length > 0
  const err = login.error
  const msg = err instanceof ApiError && err.status === 401 ? t.errors.loginFailed : err ? errorText(t, err) : null
  return (
    <AuthLayout>
      <h1 className="text-3xl font-medium text-title">{t.auth.loginTitle}</h1>
      <p className="mt-1 font-desc text-lg text-description">{t.auth.loginSubtitle}</p>
      <form
        className="mt-7 flex flex-col gap-4"
        onSubmit={(e) => {
          e.preventDefault()
          login.mutate()
        }}
      >
        <Field label={t.auth.email} htmlFor="email">
          <Input id="email" type="email" autoComplete={passkeysOn ? 'username webauthn' : 'username'} autoFocus required value={email} onChange={(e) => setEmail(e.target.value)} />
        </Field>
        <Field label={t.auth.password} htmlFor="password">
          <Input
            id="password"
            type="password"
            autoComplete="current-password"
            required
            value={password}
            onChange={(e) => setPassword(e.target.value)}
          />
        </Field>
        {ssoError && <Callout tone="danger">{(sx.ssoErrors as Record<string, string>)[ssoError] ?? sx.ssoErrors.other}</Callout>}
        {msg && <Callout tone="danger">{msg}</Callout>}
        <Button type="submit" variant="primary" size="xl" className="mt-2 w-full" loading={login.isPending}>
          {login.isPending ? t.auth.loggingIn : t.auth.login}
        </Button>
      </form>
      {alternatives && (
        <div className="mt-4 flex flex-col gap-2.5" data-testid="login-alternatives">
          <div className="flex items-center gap-3 font-desc text-xs text-description" aria-hidden><span className="h-px flex-1 bg-border-light" />{sx.or}<span className="h-px flex-1 bg-border-light" /></div>
          {passkeysOn && supported && (
            <Button type="button" variant="outline" size="xl" className="w-full" loading={passkey.isPending} disabled={login.isPending} onClick={() => passkey.mutate()}>
              <Fingerprint aria-hidden />{sx.passkeySignIn}
            </Button>
          )}
          {passkeyMsg && <Callout tone="danger">{passkeyMsg}</Callout>}
          {sso.map((p) => (
            <a key={p.id} href={ssoStartUrl(p.id, ssoNext)} className={cn(buttonVariants({ variant: 'outline', size: 'xl' }), 'w-full')}>
              {sx.continueWith(p.name)}
            </a>
          ))}
        </div>
      )}
      {registration.data?.allow_registration && <Link to="/register" className="mt-5 inline-block text-sm font-medium text-primary hover:underline">{a.register}</Link>}
      <div className="mt-7 flex flex-col gap-2 border-t border-border-light pt-4">
        {t.auth.loginFine.map((line, i) => {
          const Icon = i === 0 ? Lock : UserRound
          return (
            <p key={i} className="flex items-start gap-2 font-desc text-xs text-description">
              <Icon className="mt-px size-3.5 shrink-0" />
              <span>{line}</span>
            </p>
          )
        })}
      </div>
    </AuthLayout>
  )
}

import * as React from 'react'
import { useAccountText } from '@/i18n/accounts'
import { Link, createFileRoute, redirect, useNavigate } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Lock, UserRound } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { q } from '@/lib/queries'
import { loginNext } from '@/lib/protection'
import { useT, errorText } from '@/i18n'
import { AuthLayout, AuthSkeleton } from '@/components/shell'
import { Button } from '@/components/ui/button'
import { Field, Input } from '@/components/ui/input'
import { Callout } from '@/components/ui/feedback'

export const Route = createFileRoute('/login')({
  validateSearch: (s: Record<string, unknown>): { next?: string } => {
    const n = loginNext(s.next)
    return n ? { next: n.href } : {}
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
  const registration = useQuery({queryKey:['registration'], queryFn:api.registration, staleTime:0})
  const qc = useQueryClient()
  const navigate = useNavigate()
  const { next } = Route.useSearch()
  const [email, setEmail] = React.useState('')
  const [password, setPassword] = React.useState('')
  const login = useMutation({
    mutationFn: () => api.login({ email, password }),
    gcTime: 0,
    onSuccess: async () => {
      // Nothing cached before this sign-in (a previous account's data) may show for this one.
      qc.clear()
      // ensureQueryData in route guards returns stale data, so load the new session now.
      await qc.fetchQuery({ ...q.me(), staleTime: 0 })
      const n = loginNext(next)
      if (n?.full) window.location.assign(n.href)
      else if (n) navigate({ href: n.href })
      else navigate({ to: '/' })
    },
  })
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
          <Input id="email" type="email" autoComplete="username" autoFocus required value={email} onChange={(e) => setEmail(e.target.value)} />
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
        {msg && <Callout tone="danger">{msg}</Callout>}
        <Button type="submit" variant="primary" size="xl" className="mt-2 w-full" loading={login.isPending}>
          {login.isPending ? t.auth.loggingIn : t.auth.login}
        </Button>
      </form>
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

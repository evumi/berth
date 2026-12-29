import { createFileRoute, redirect, useNavigate } from '@tanstack/react-router'
import { useForm } from '@tanstack/react-form'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { ArrowRight } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { fieldError, RE } from '@/lib/form'
import { useT, errorText } from '@/i18n'
import { AuthLayout, Steps } from '@/components/auth-layout'
import { AuthSkeleton } from '@/components/auth-skeleton'
import { Button } from '@/components/ui/button'
import { Field, Input } from '@/components/ui/input'
import { Callout } from '@/components/ui/feedback'

export const Route = createFileRoute('/setup')({
  beforeLoad: async ({ context }) => {
    const s = await context.queryClient.fetchQuery(q.setup())
    if (!s.needs_setup) throw redirect({ to: '/login' })
  },
  pendingComponent: AuthSkeleton,
  component: SetupPage,
})

function SetupPage() {
  const t = useT()
  const qc = useQueryClient()
  const navigate = useNavigate()
  const setup = useMutation({
    mutationFn: api.setup,
    // The variables hold the new admin's password.
    gcTime: 0,
    onSuccess: async () => {
      qc.clear()
      qc.setQueryData(qk.setup, { needs_setup: false })
      // ensureQueryData in route guards returns stale data, so load the new session now.
      await qc.fetchQuery({ ...q.me(), staleTime: 0 })
      navigate({ to: '/console' })
    },
  })
  const form = useForm({
    defaultValues: { name: '', email: '', password: '', org_name: '', org_slug: '' },
    onSubmit: ({ value }) => setup.mutate(value),
  })

  return (
    <AuthLayout>
      <h1 className="text-3xl font-medium text-title">{t.auth.setupTitle}</h1>
      <p className="mt-1 text-pretty font-desc text-lg text-description">{t.auth.setupSubtitle}</p>
      <form
        className="mt-7 flex flex-col gap-4"
        onSubmit={(e) => {
          e.preventDefault()
          void form.handleSubmit()
        }}
        noValidate
      >
        <form.Field name="name" validators={{ onChange: ({ value }) => (!value.trim() ? t.auth.nameRequired : undefined) }}>
          {(f) => (
            <Field label={t.auth.name} htmlFor="name" error={fieldError(f)}>
              <Input
                id="name"
                autoFocus
                autoComplete="name"
                value={f.state.value}
                onBlur={f.handleBlur}
                onChange={(e) => f.handleChange(e.target.value)}
                aria-invalid={!!fieldError(f)}
              />
            </Field>
          )}
        </form.Field>
        <form.Field name="email" validators={{ onChange: ({ value }) => (!RE.email.test(value) ? t.auth.emailInvalid : undefined) }}>
          {(f) => (
            <Field label={t.auth.email} htmlFor="email" error={fieldError(f)}>
              <Input
                id="email"
                type="email"
                autoComplete="email"
                value={f.state.value}
                onBlur={f.handleBlur}
                onChange={(e) => f.handleChange(e.target.value)}
                aria-invalid={!!fieldError(f)}
              />
            </Field>
          )}
        </form.Field>
        <form.Field
          name="password"
          validators={{ onChange: ({ value }) => (value.length < 8 ? t.auth.passwordHint : undefined) }}
        >
          {(f) => (
            <Field label={t.auth.password} htmlFor="password" hint={t.auth.passwordHint} error={fieldError(f)}>
              <Input
                id="password"
                type="password"
                autoComplete="new-password"
                value={f.state.value}
                onBlur={f.handleBlur}
                onChange={(e) => f.handleChange(e.target.value)}
                aria-invalid={!!fieldError(f)}
              />
            </Field>
          )}
        </form.Field>
        <form.Field name="org_name" validators={{ onChange: ({ value }) => (!value.trim() ? t.auth.orgRequired : undefined) }}>
          {(f) => (
            <Field label={t.auth.orgName} htmlFor="org" hint={t.auth.orgNameHint} error={fieldError(f)}>
              <Input
                id="org"
                autoComplete="organization"
                value={f.state.value}
                onBlur={f.handleBlur}
                onChange={(e) => f.handleChange(e.target.value)}
                aria-invalid={!!fieldError(f)}
              />
            </Field>
          )}
        </form.Field>
        <form.Field name="org_slug">
          {(f) => (
            <Field label={t.nav.newOrgSlug} htmlFor="org-slug" hint={t.nav.newOrgSlugHint}>
              <Input id="org-slug" minLength={5} maxLength={8} pattern="[a-z0-9]{5,8}" autoCapitalize="none" spellCheck={false} value={f.state.value} onBlur={f.handleBlur} onChange={(e) => f.handleChange(e.target.value.toLowerCase())} />
            </Field>
          )}
        </form.Field>
        {setup.error && <Callout tone="danger">{errorText(t, setup.error)}</Callout>}
        <Button type="submit" variant="primary" size="xl" className="mt-2 w-full" loading={setup.isPending}>
          {setup.isPending ? t.auth.settingUp : t.auth.setupSubmit}
          {!setup.isPending && <ArrowRight />}
        </Button>
      </form>
      <Steps title={t.auth.setupNext} steps={t.auth.setupSteps} />
    </AuthLayout>
  )
}

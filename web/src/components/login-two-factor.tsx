import * as React from 'react'
import { useMutation } from '@tanstack/react-query'
import { Lock } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { cleanCode, cleanRecoveryCode, formatRecoveryCode, isCode, isRecoveryCode } from '@/lib/two-factor'
import { errorText, useT } from '@/i18n'
import { useSecurityText } from '@/i18n/security'
import { cn } from '@/lib/utils'
import { AuthLayout } from './auth-layout'
import { Button } from './ui/button'
import { Input, Label } from './ui/input'

/**
 * The second step of a sign-in whose account has two-factor on: the password (or emailed code)
 * was right and answered with a challenge instead of a session. A code from the authenticator
 * app, or one recovery code. `onExpired` is called when the server no longer knows the challenge
 * (five wrong codes, five minutes, or a password change meanwhile): the first step starts over.
 */
export function LoginTwoFactorStep({ challenge, onDone, onBack, onExpired }: { challenge: string; onDone: () => Promise<void>; onBack: () => void; onExpired: () => void }) {
  const s = useSecurityText(), t = useT()
  const [recovery, setRecovery] = React.useState(false)
  const [value, setValue] = React.useState('')
  const ready = recovery ? isRecoveryCode(value) : isCode(value)
  const verify = useMutation({
    gcTime: 0,
    mutationFn: () => api.loginTwoFactor({ challenge, ...(recovery ? { recovery_code: value } : { code: value }) }),
    onSuccess: onDone,
    onError: (e) => { if (e instanceof ApiError && e.status === 404) onExpired() },
  })
  const e = verify.error
  const message = !e ? null
    : e instanceof ApiError && e.code === 'bad_code' ? (recovery ? s.recoveryWrong : s.codeExpiredOrWrong)
    : e instanceof ApiError && e.status === 429 ? s.tooManyCodes
    : e instanceof ApiError && e.status === 404 ? s.challengeExpired
    : errorText(t, e)
  const switchMode = () => { setRecovery((r) => !r); setValue(''); verify.reset() }
  return (
    <AuthLayout>
      <h1 className="text-[26px]/[34px] font-medium tracking-[-0.01em] text-title">{s.verifyTitle}</h1>
      <p className="mt-1.5 font-desc text-md/6 text-description">{recovery ? s.verifyRecoveryHint : s.verifyCodeHint}</p>
      <form
        className="mt-6 flex flex-col gap-4"
        onSubmit={(ev) => { ev.preventDefault(); if (ready && !verify.isPending) verify.mutate() }}
      >
        <div className="flex min-w-0 flex-col gap-1.5">
          <Label htmlFor="two-factor-code">{recovery ? s.recoveryField : s.codeLabel}</Label>
          {recovery ? (
            <Input
              id="two-factor-code"
              className="px-3.5 font-mono text-lg max-sm:h-11"
              autoComplete="off"
              autoCapitalize="none"
              spellCheck={false}
              autoFocus
              maxLength={14}
              placeholder={s.recoveryPlaceholder}
              aria-invalid={message ? true : undefined}
              value={value}
              disabled={verify.isPending}
              onChange={(ev) => { setValue(formatRecoveryCode(cleanRecoveryCode(ev.target.value))); verify.reset() }}
            />
          ) : (
            <Input
              id="two-factor-code"
              className="px-3.5 font-mono text-lg tracking-[0.3em] placeholder:tracking-normal max-sm:h-11"
              inputMode="numeric"
              autoComplete="one-time-code"
              maxLength={7}
              autoFocus
              placeholder={s.codePlaceholder}
              aria-invalid={message ? true : undefined}
              value={value}
              disabled={verify.isPending}
              onChange={(ev) => { setValue(cleanCode(ev.target.value)); verify.reset() }}
            />
          )}
        </div>
        {message && <div role="alert" className="rounded-md border border-danger-border bg-danger-bg px-3 py-2.5 font-desc text-base text-danger-fg">{message}</div>}
        <Button type="submit" variant="primary" size="lg" className={cn('mt-1 w-full max-sm:h-11 [&_svg]:size-4')} loading={verify.isPending} disabled={!ready}>
          {verify.isPending ? s.verifying : s.verify}
        </Button>
        <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2 text-sm">
          <button type="button" onClick={switchMode} disabled={verify.isPending} className="text-subtitle underline underline-offset-[3px] hover:text-title max-sm:-my-3 max-sm:py-3">
            {recovery ? s.useApp : s.useRecovery}
          </button>
          <button type="button" onClick={onBack} disabled={verify.isPending} className="text-subtitle hover:text-title max-sm:-my-3 max-sm:py-3">{t.auth.backToLogin}</button>
        </div>
      </form>
      <div className="mt-6 flex flex-col gap-2 border-t border-border-light pt-4">
        <p className="flex items-start gap-2 font-desc text-xs/5 text-description">
          <Lock className="mt-[3px] size-3.5 shrink-0" />
          <span>{s.verifyFine}</span>
        </p>
      </div>
    </AuthLayout>
  )
}

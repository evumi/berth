import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Fingerprint } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { sharedPrompt, withStepUp } from '@/lib/step-up'
import { getPasskey, webauthnFailure, webauthnSupported } from '@/lib/webauthn'
import { errorText, useT } from '@/i18n'
import { useSecurityText } from '@/i18n/security'
import { Button } from './ui/button'
import { Dialog, DialogContent } from './ui/dialog'
import { Field, Input } from './ui/input'
import { Callout } from './ui/feedback'

export const SECURITY_KEY = ['account-security'] as const

type Guard = <T>(action: () => Promise<T>) => Promise<T>
const StepUpContext = React.createContext<Guard | null>(null)

/** Wraps a sensitive request: on reauth_required, asks the user to confirm and retries once. */
export function useStepUp(): Guard {
  const guard = React.useContext(StepUpContext)
  if (!guard) throw new Error('useStepUp outside StepUpProvider')
  return guard
}

export function StepUpProvider({ children }: { children: React.ReactNode }) {
  const [pending, setPending] = React.useState<((ok: boolean) => void) | null>(null)
  const prompt = React.useMemo(() => sharedPrompt(() => new Promise<boolean>((resolve) => setPending(() => resolve))), [])
  const guard = React.useCallback<Guard>((action) => withStepUp(action, prompt), [prompt])
  const done = (ok: boolean) => {
    pending?.(ok)
    setPending(null)
  }
  return (
    <StepUpContext.Provider value={guard}>
      {children}
      {pending && <StepUpDialog onDone={done} />}
    </StepUpContext.Provider>
  )
}

function StepUpDialog({ onDone }: { onDone: (ok: boolean) => void }) {
  const s = useSecurityText(), t = useT(), qc = useQueryClient()
  const security = useQuery({ queryKey: SECURITY_KEY, queryFn: api.accountSecurity })
  const [password, setPassword] = React.useState('')
  const finish = () => {
    setPassword('')
    void qc.invalidateQueries({ queryKey: SECURITY_KEY })
    onDone(true)
  }
  const withPassword = useMutation({ gcTime: 0, mutationFn: () => api.reauth(password), onSuccess: finish })
  const withPasskey = useMutation({
    gcTime: 0,
    mutationFn: async () => {
      const begin = await api.reauthPasskeyBegin()
      const credential = await getPasskey(begin.options.publicKey)
      return api.reauthPasskeyFinish(begin.flow, credential)
    },
    onSuccess: finish,
  })
  const busy = withPassword.isPending || withPasskey.isPending
  const sec = security.data
  const hasPassword = sec?.password_set ?? true
  const canPasskey = !!sec && sec.passkeys.available && sec.passkeys.items.length > 0 && webauthnSupported()
  const minutes = Math.round((sec?.step_up_window_seconds ?? 600) / 60)
  const pwError = withPassword.error instanceof ApiError && withPassword.error.field === 'password' ? s.wrongPassword : undefined
  const err = withPassword.error && !pwError ? errorText(t, withPassword.error) : withPasskey.error ? passkeyErrorText(s, t, withPasskey.error) : undefined
  return (
    <Dialog open onOpenChange={(open) => { if (!open && !busy) onDone(false) }}>
      <DialogContent
        title={s.stepUpTitle}
        description={s.stepUpHint(minutes)}
        dismissible={!busy}
        footer={<>
          <Button type="button" disabled={busy} onClick={() => onDone(false)}>{t.common.cancel}</Button>
          {hasPassword && <Button type="submit" form="step-up-form" variant="primary" loading={withPassword.isPending} disabled={!password || busy}>{s.confirm}</Button>}
        </>}
      >
        <form id="step-up-form" className="flex flex-col gap-4" onSubmit={(e) => { e.preventDefault(); if (password && !busy) withPassword.mutate() }}>
          {hasPassword ? (
            <Field label={s.password} htmlFor="step-up-password" error={pwError}>
              <Input id="step-up-password" type="password" autoComplete="current-password" autoFocus required maxLength={1024} value={password} disabled={busy} aria-invalid={!!pwError || undefined} onChange={(e) => setPassword(e.target.value)} />
            </Field>
          ) : (
            <p className="font-desc text-sm text-description">{canPasskey ? s.stepUpNoPassword : s.stepUpSignInAgain}</p>
          )}
          {canPasskey && <>
            {hasPassword && <div className="flex items-center gap-3 font-desc text-xs text-description" aria-hidden><span className="h-px flex-1 bg-border-light" />{s.or}<span className="h-px flex-1 bg-border-light" /></div>}
            <Button type="button" variant="outline" className="w-full" loading={withPasskey.isPending} disabled={busy} onClick={() => withPasskey.mutate()}>
              <Fingerprint aria-hidden />{s.usePasskey}
            </Button>
          </>}
          {err && <Callout tone="danger">{err}</Callout>}
        </form>
      </DialogContent>
    </Dialog>
  )
}

/** Browser-side ceremony errors in words; server errors through errorText. */
export function passkeyErrorText(s: ReturnType<typeof useSecurityText>, t: ReturnType<typeof useT>, e: unknown): string {
  switch (webauthnFailure(e)) {
    case 'aborted':
    case 'cancelled': return s.passkeyCancelled
    case 'exists': return s.passkeyExists
    case 'insecure': return s.passkeyInsecure
    case 'unsupported': return s.passkeyUnsupportedError
    default: return errorText(t, e)
  }
}

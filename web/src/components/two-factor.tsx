import * as React from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { Download, ShieldCheck } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { isStepUpCancelled } from '@/lib/step-up'
import { cleanCode, cleanRecoveryCode, formatRecoveryCode, groupSecret, isCode, isRecoveryCode, recoveryCodesFile } from '@/lib/two-factor'
import type { AccountSecurity, TotpEnrollment } from '@/lib/types'
import { errorText, fmtDate, useLang, useT } from '@/i18n'
import { useSecurityText } from '@/i18n/security'
import { CopyButton } from './common'
import { SEC_BODY, SEC_HEAD } from './project-settings'
import { SECURITY_KEY, useStepUp } from './step-up'
import { Button } from './ui/button'
import { Card, CardBody, CardHeader } from './ui/card'
import { Dialog, DialogContent } from './ui/dialog'
import { Callout, toast } from './ui/feedback'
import { Field, Input } from './ui/input'
import { QrCode } from './qr-code'

const shown = (e: unknown) => (e && !isStepUpCancelled(e) ? e : null)

export type Proof = { code?: string; recovery_code?: string }

/** The card on Account → Security: off shows what it does and a button; on shows the recovery codes left. */
export function TwoFactorSection({ sec }: { sec: AccountSecurity }) {
  const s = useSecurityText(), lang = useLang()
  const tf = sec.two_factor
  const [dialog, setDialog] = React.useState<'enable' | 'disable' | 'regenerate'>()
  const left = tf.recovery_codes_remaining
  return (
    <Card data-testid="security-two-factor">
      <CardHeader
        className={SEC_HEAD}
        title={s.twoFactorTitle}
        description={tf.enabled && tf.enabled_at ? s.twoFactorOnSince(fmtDate(lang, tf.enabled_at)) : s.twoFactorHint}
        actions={tf.enabled
          ? <Button size="sm" variant="outline" onClick={() => setDialog('disable')}>{s.turnOff}</Button>
          : <Button size="sm" variant="outline" onClick={() => setDialog('enable')}><ShieldCheck aria-hidden />{s.turnOn}</Button>}
      />
      <CardBody className={`${SEC_BODY} flex flex-col gap-3`}>
        {tf.enabled && (
          <div className="flex min-w-0 items-center gap-3" data-testid="recovery-row">
            <div className="min-w-0 flex-1">
              <div className="text-base font-medium text-title">{s.recoveryRow}</div>
              <p className="mt-0.5 font-desc text-xs text-description">{s.recoveryLeft(left)}</p>
            </div>
            <Button size="sm" variant="outline" className="shrink-0" onClick={() => setDialog('regenerate')}>{s.regenerate}</Button>
          </div>
        )}
        {tf.enabled && left <= 2 && <Callout tone="warn">{left === 0 ? s.recoveryNone : s.recoveryLow(left)}</Callout>}
        {tf.enabled ? <Callout tone="warn">{s.twoFactorScope}</Callout> : <p className="font-desc text-xs text-description">{s.twoFactorScope}</p>}
      </CardBody>
      {dialog === 'enable' && <EnableDialog sec={sec} onClose={() => setDialog(undefined)} />}
      {dialog === 'disable' && <DisableDialog onClose={() => setDialog(undefined)} />}
      {dialog === 'regenerate' && <RegenerateDialog sec={sec} onClose={() => setDialog(undefined)} />}
    </Card>
  )
}

// ---------- turning it on ----------

function EnableDialog({ sec, onClose }: { sec: AccountSecurity; onClose: () => void }) {
  const s = useSecurityText(), t = useT(), qc = useQueryClient(), guard = useStepUp()
  const [enrollment, setEnrollment] = React.useState<TotpEnrollment>()
  const [code, setCode] = React.useState('')
  const [codes, setCodes] = React.useState<string[]>()
  // The secret is created when the dialog opens, behind the step-up prompt if one is due.
  const start = useMutation({ gcTime: 0, mutationFn: () => guard(() => api.totpStart()), onSuccess: setEnrollment })
  const started = React.useRef(false)
  React.useEffect(() => {
    if (started.current) return
    started.current = true
    start.mutate(undefined, { onError: (e) => { if (isStepUpCancelled(e)) onClose() } })
  }, [start, onClose])
  const enable = useMutation({
    gcTime: 0,
    mutationFn: () => guard(() => api.totpEnable(code)),
    onSuccess: (r) => { setCodes(r.recovery_codes); setCode(''); void qc.invalidateQueries({ queryKey: SECURITY_KEY }) },
  })
  const e = shown(enable.error)
  const wrong = e instanceof ApiError && e.field === 'code'
  const limited = e instanceof ApiError && e.status === 429
  if (codes) return <RecoveryCodesDialog codes={codes} email={sec.email} title={s.recoveryTitle} onDone={() => { toast(s.twoFactorOn); onClose() }} />
  const startErr = shown(start.error)
  return (
    <Dialog open onOpenChange={(open) => { if (!open && !enable.isPending) onClose() }}>
      <DialogContent
        title={s.enrollTitle}
        description={s.enrollScan}
        dismissible={!enable.isPending}
        footer={<>
          <Button type="button" disabled={enable.isPending} onClick={onClose}>{t.common.cancel}</Button>
          <Button type="submit" form="totp-enable-form" variant="primary" loading={enable.isPending} disabled={!enrollment || !isCode(code)}>{s.verifyTurnOn}</Button>
        </>}
      >
        <form id="totp-enable-form" className="flex flex-col gap-4" onSubmit={(ev) => { ev.preventDefault(); if (enrollment && isCode(code) && !enable.isPending) enable.mutate() }}>
          {startErr ? <Callout tone="danger">{errorText(t, startErr)}</Callout> : !enrollment ? <div className="h-[176px]" aria-hidden /> : <Enrollment enrollment={enrollment} />}
          <Field label={s.codeLabel} htmlFor="totp-enable-code" hint={wrong || limited ? undefined : s.codeEnter} error={wrong ? s.codeWrong : limited ? s.tooManyCodes : undefined}>
            <CodeInput id="totp-enable-code" value={code} disabled={enable.isPending || !enrollment} invalid={wrong} onChange={(v) => { setCode(v); enable.reset() }} />
          </Field>
          {e && !wrong && !limited && <Callout tone="danger">{errorText(t, e)}</Callout>}
        </form>
      </DialogContent>
    </Dialog>
  )
}

function Enrollment({ enrollment }: { enrollment: TotpEnrollment }) {
  const s = useSecurityText()
  return (
    <div className="flex flex-col items-center gap-3">
      <QrCode value={enrollment.uri} label={s.qrLabel} className="rounded-md border border-border-light" />
      <div className="flex w-full min-w-0 flex-col items-center gap-1.5 rounded-md bg-fill-weak px-3 py-2.5">
        <span className="font-desc text-xs text-description">{s.cantScan}</span>
        <div className="flex max-w-full min-w-0 items-center gap-1">
          <code className="min-w-0 break-all text-center font-mono text-sm text-title" data-testid="totp-secret" aria-label={s.setupKey}>{groupSecret(enrollment.secret)}</code>
          <CopyButton value={enrollment.secret} ariaLabel={s.copyKey} />
        </div>
      </div>
    </div>
  )
}

/** Six digits, large and spaced like the sign-in code field; the browser may fill it from SMS or an app. */
function CodeInput({ id, value, onChange, disabled, invalid, autoFocus = true }: { id: string; value: string; onChange: (v: string) => void; disabled?: boolean; invalid?: boolean; autoFocus?: boolean }) {
  const s = useSecurityText()
  return (
    <Input
      id={id}
      className="font-mono text-lg tracking-[0.3em] placeholder:tracking-normal sm:max-w-[12rem]"
      inputMode="numeric"
      autoComplete="one-time-code"
      maxLength={7}
      autoFocus={autoFocus}
      placeholder={s.codePlaceholder}
      value={value}
      disabled={disabled}
      aria-invalid={invalid || undefined}
      onChange={(ev) => onChange(cleanCode(ev.target.value))}
    />
  )
}

// ---------- recovery codes ----------

/** Shown once after turning two-factor on or regenerating. It cannot be closed by accident. */
function RecoveryCodesDialog({ codes, email, title, onDone }: { codes: string[]; email: string; title: string; onDone: () => void }) {
  const s = useSecurityText()
  const [saved, setSaved] = React.useState(false)
  const text = codes.join('\n')
  const download = () => {
    const file = recoveryCodesFile(codes, window.location.host, email, new Date())
    const url = URL.createObjectURL(new Blob([file], { type: 'text/plain' }))
    const a = document.createElement('a')
    a.href = url
    a.download = 'berth-recovery-codes.txt'
    a.click()
    URL.revokeObjectURL(url)
  }
  return (
    <Dialog open onOpenChange={() => {}}>
      <DialogContent
        title={title}
        description={s.recoveryHint}
        dismissible={false}
        footer={<Button type="button" variant="primary" disabled={!saved} onClick={onDone}>{s.done}</Button>}
      >
        <div className="flex flex-col gap-4">
          <ul aria-label={s.recoveryCodesLabel} data-testid="recovery-codes" className="grid grid-cols-1 gap-x-6 gap-y-1.5 rounded-md border border-border-light bg-fill-weak px-4 py-3 font-mono text-base text-title min-[420px]:grid-cols-2">
            {codes.map((c) => <li key={c}>{formatRecoveryCode(c)}</li>)}
          </ul>
          <div className="flex flex-wrap gap-2">
            <CopyButton value={text} label={s.copyCodes} />
            <Button size="sm" variant="outline" onClick={download}><Download aria-hidden />{s.downloadCodes}</Button>
          </div>
          <label className="flex items-start gap-2.5 text-base text-title">
            <input type="checkbox" className="mt-[3px]" checked={saved} onChange={(ev) => setSaved(ev.target.checked)} />
            {s.savedCodes}
          </label>
        </div>
      </DialogContent>
    </Dialog>
  )
}

// ---------- proving a code: turning off, regenerating ----------

/** Either an app code or a recovery code, the way the second step of sign-in asks. */
export function ProofFields({ idPrefix, proof, setProof, error, disabled, autoFocus = true }: { idPrefix: string; proof: Proof; setProof: (p: Proof) => void; error?: React.ReactNode; disabled?: boolean; autoFocus?: boolean }) {
  const s = useSecurityText()
  const recovery = proof.recovery_code !== undefined
  return (
    <div className="flex flex-col gap-2">
      <Field label={recovery ? s.recoveryField : s.codeLabel} htmlFor={`${idPrefix}-proof`} hint={error ? undefined : recovery ? s.verifyRecoveryHint : s.codeEnter} error={error}>
        {recovery ? (
          <Input
            id={`${idPrefix}-proof`}
            className="font-mono sm:max-w-[14rem]"
            autoComplete="off"
            autoCapitalize="none"
            spellCheck={false}
            autoFocus={autoFocus}
            maxLength={14}
            placeholder={s.recoveryPlaceholder}
            value={proof.recovery_code}
            disabled={disabled}
            aria-invalid={!!error || undefined}
            onChange={(ev) => setProof({ recovery_code: formatRecoveryCode(cleanRecoveryCode(ev.target.value)) })}
          />
        ) : (
          <CodeInput id={`${idPrefix}-proof`} value={proof.code ?? ''} disabled={disabled} invalid={!!error} autoFocus={autoFocus} onChange={(v) => setProof({ code: v })} />
        )}
      </Field>
      <button type="button" disabled={disabled} onClick={() => setProof(recovery ? { code: '' } : { recovery_code: '' })} className="self-start text-sm text-subtitle underline underline-offset-[3px] hover:text-title">
        {recovery ? s.useApp : s.useRecovery}
      </button>
    </div>
  )
}

export const proofReady = (p: Proof) => (p.code !== undefined ? isCode(p.code) : isRecoveryCode(p.recovery_code ?? ''))
export const proofBody = (p: Proof): Proof => (p.code !== undefined ? { code: p.code } : { recovery_code: p.recovery_code })

export function useProofError(error: unknown) {
  const s = useSecurityText()
  const e = shown(error)
  const bad = e instanceof ApiError && (e.code === 'bad_code' || e.field === 'code')
  const limited = e instanceof ApiError && e.status === 429
  return { e, text: limited ? s.tooManyCodes : bad ? s.codeExpiredOrWrong : undefined }
}

function DisableDialog({ onClose }: { onClose: () => void }) {
  const s = useSecurityText(), t = useT(), qc = useQueryClient(), guard = useStepUp()
  const [proof, setProof] = React.useState<Proof>({ code: '' })
  const disable = useMutation({
    gcTime: 0,
    mutationFn: () => guard(() => api.totpDisable(proofBody(proof))),
    onSuccess: () => { toast(s.twoFactorOff); void qc.invalidateQueries({ queryKey: SECURITY_KEY }); onClose() },
  })
  const { e, text } = useProofError(disable.error)
  return (
    <Dialog open onOpenChange={(open) => { if (!open && !disable.isPending) onClose() }}>
      <DialogContent
        title={s.disableTitle}
        description={s.disableBody}
        className="sm:max-w-md"
        dismissible={!disable.isPending}
        footer={<>
          <Button type="button" disabled={disable.isPending} onClick={onClose}>{t.common.cancel}</Button>
          <Button type="submit" form="totp-disable-form" variant="danger" loading={disable.isPending} disabled={!proofReady(proof)}>{s.turnOff}</Button>
        </>}
      >
        <form id="totp-disable-form" className="flex flex-col gap-4" onSubmit={(ev) => { ev.preventDefault(); if (proofReady(proof) && !disable.isPending) disable.mutate() }}>
          <ProofFields idPrefix="totp-disable" proof={proof} setProof={(p) => { setProof(p); disable.reset() }} error={text} disabled={disable.isPending} />
          {e && !text && <Callout tone="danger">{errorText(t, e)}</Callout>}
        </form>
      </DialogContent>
    </Dialog>
  )
}

function RegenerateDialog({ sec, onClose }: { sec: AccountSecurity; onClose: () => void }) {
  const s = useSecurityText(), t = useT(), qc = useQueryClient(), guard = useStepUp()
  const [proof, setProof] = React.useState<Proof>({ code: '' })
  const [codes, setCodes] = React.useState<string[]>()
  const regenerate = useMutation({
    gcTime: 0,
    mutationFn: () => guard(() => api.regenerateRecoveryCodes(proofBody(proof))),
    onSuccess: (r) => { setCodes(r.recovery_codes); void qc.invalidateQueries({ queryKey: SECURITY_KEY }) },
  })
  const { e, text } = useProofError(regenerate.error)
  if (codes) return <RecoveryCodesDialog codes={codes} email={sec.email} title={s.recoveryTitle} onDone={() => { toast(s.regenerated); onClose() }} />
  return (
    <Dialog open onOpenChange={(open) => { if (!open && !regenerate.isPending) onClose() }}>
      <DialogContent
        title={s.regenerateTitle}
        description={s.regenerateBody}
        className="sm:max-w-md"
        dismissible={!regenerate.isPending}
        footer={<>
          <Button type="button" disabled={regenerate.isPending} onClick={onClose}>{t.common.cancel}</Button>
          <Button type="submit" form="totp-regenerate-form" variant="primary" loading={regenerate.isPending} disabled={!proofReady(proof)}>{s.regenerate}</Button>
        </>}
      >
        <form id="totp-regenerate-form" className="flex flex-col gap-4" onSubmit={(ev) => { ev.preventDefault(); if (proofReady(proof) && !regenerate.isPending) regenerate.mutate() }}>
          <ProofFields idPrefix="totp-regenerate" proof={proof} setProof={(p) => { setProof(p); regenerate.reset() }} error={text} disabled={regenerate.isPending} />
          {e && !text && <Callout tone="danger">{errorText(t, e)}</Callout>}
        </form>
      </DialogContent>
    </Dialog>
  )
}

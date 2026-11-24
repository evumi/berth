import * as React from 'react'
import { SettingsSkeleton } from './settings-skeleton'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { api } from '@/lib/api'
import type { AccountLink, MailSettings, PlatformUser, User } from '@/lib/types'
import { errorText, fmtDateTime, useLang, useT } from '@/i18n'
import { useAccountText } from '@/i18n/accounts'
import { CopyButton, ErrorState } from './common'
import { useMe } from './shell'
import { Button } from './ui/button'
import { Card, CardBody, CardFooter, CardHeader } from './ui/card'
import { Dialog, DialogContent } from './ui/dialog'
import { Field, Input } from './ui/input'
import { Callout, toast } from './ui/feedback'
import { Badge } from './ui/badge'
import { ConfirmDialog } from './confirm'
import { StepUpProvider, useStepUp } from './step-up'
import { isStepUpCancelled } from '@/lib/step-up'
import { Switch } from './ui/menu'

export function AccountLinkResult({ result }: { result: AccountLink }) {
  const a = useAccountText()
  const lang = useLang()
  const url = new URL(result.url, window.location.origin).href
  return <div className="space-y-4">
    <Callout tone={result.delivery === 'failed' ? 'danger' : undefined}>{result.delivery === 'sent' ? a.sent : result.delivery === 'failed' ? a.failed : a.linkHint}</Callout>
    <Field label={a.linkReady}><Input aria-label={a.linkReady} value={url} readOnly onFocus={(e) => e.target.select()} /></Field>
    <div className="flex flex-wrap items-center justify-between gap-3"><span className="font-desc text-xs text-description">{a.expires} {fmtDateTime(lang, result.expires_at)}</span><CopyButton value={url} label={a.copyLink} /></div>
  </div>
}
export function AccountSettingsSection() {
  const a = useAccountText(), t = useT(), qc = useQueryClient()
  const state = useQuery({ queryKey: ['platform-accounts'], queryFn: api.accountPolicy })
  const save = useMutation({ mutationFn: (allow_registration: boolean) => api.saveAccountPolicy({ allow_registration }), onSuccess: (data) => { qc.setQueryData(['platform-accounts'], data); void qc.invalidateQueries({ queryKey: ['registration'] }); toast(a.saved) } })
  if (state.isPending) return <SettingsSkeleton variant="switch" />
  if (state.isError) return <ErrorState error={state.error} onRetry={() => state.refetch()} />
  return <Card><CardHeader description={a.accessHint} /><CardBody>
    <label className="flex items-start justify-between gap-6"><span><span className="block text-base font-medium text-title">{a.registration}</span><span className="mt-1 block max-w-2xl font-desc text-sm text-description">{a.registrationHint}</span></span><Switch aria-label={a.registration} checked={state.data.allow_registration} disabled={save.isPending} onCheckedChange={(v) => save.mutate(v)} /></label>
    {save.error && <Callout tone="danger" className="mt-4">{errorText(t, save.error)}</Callout>}
  </CardBody></Card>
}
export function MailSettingsSection() {
  const state = useQuery({ queryKey: ['platform-mail'], queryFn: api.mailSettings })
  if (state.isPending) return <SettingsSkeleton />
  if (state.isError) return <ErrorState error={state.error} onRetry={() => state.refetch()} />
  return <MailForm settings={state.data} />
}
function MailForm({ settings }: { settings: MailSettings }) {
  const a = useAccountText(), t = useT(), qc = useQueryClient(), me = useMe()
  const [enabled, setEnabled] = React.useState(settings.enabled)
  const [from, setFrom] = React.useState(settings.from)
  const [replyTo, setReplyTo] = React.useState(settings.reply_to)
  const [key, setKey] = React.useState('')
  const [clearKey, setClearKey] = React.useState(false)
  const dirty = enabled !== settings.enabled || from !== settings.from || replyTo !== settings.reply_to || !!key || clearKey
  const save = useMutation({ gcTime: 0, mutationFn: () => api.saveMailSettings({ enabled, provider: 'resend', from, reply_to: replyTo, ...(clearKey ? {api_key: ''} : key ? {api_key: key} : {}) }), onSuccess: (data) => { setKey(''); setClearKey(false); setFrom(data.from); setReplyTo(data.reply_to); qc.setQueryData(['platform-mail'], data); toast(a.saved); test.reset() } })
  const test = useMutation({ mutationFn: api.testMail, onSuccess: () => toast(a.sent) })
  return <form className="space-y-6" onSubmit={(e) => { e.preventDefault(); save.mutate() }}>
    <Card><CardHeader description={a.mailHint} /><CardBody className="space-y-5">
      <label className="flex items-center justify-between gap-4 text-base font-medium text-title">{a.mailEnabled}<Switch aria-label={a.mailEnabled} checked={enabled} disabled={save.isPending} onCheckedChange={setEnabled} /></label>
      <div className="grid gap-5 sm:grid-cols-2">
        <Field label={a.provider} htmlFor="mail-provider"><Input id="mail-provider" value="Resend" readOnly /></Field>
        <Field label={a.from} htmlFor="mail-from"><Input id="mail-from" value={from} placeholder="Berth <team@example.com>" required={enabled} maxLength={320} disabled={save.isPending} onChange={(e) => setFrom(e.target.value)} /></Field>
        <Field label={a.replyTo} htmlFor="mail-reply"><Input id="mail-reply" value={replyTo} type="email" maxLength={254} disabled={save.isPending} onChange={(e) => setReplyTo(e.target.value)} /></Field>
        <Field label={a.apiKey} htmlFor="resend-key" hint={a.keyHint}><Input id="resend-key" type="password" autoComplete="new-password" value={key} placeholder={settings.key_set ? a.keySaved : 're_…'} maxLength={512} disabled={clearKey || save.isPending} onChange={(e) => setKey(e.target.value)} /></Field>
      </div>
      {settings.key_set && <label className="flex items-center gap-3 font-desc text-sm text-description"><input type="checkbox" checked={clearKey} disabled={save.isPending} onChange={(e) => {setClearKey(e.target.checked); if(e.target.checked) {setKey(''); setEnabled(false)}}} />{a.clearKey}</label>}
      {save.error && <Callout tone="danger">{errorText(t, save.error)}</Callout>}
    </CardBody><CardFooter className="justify-end"><Button type="submit" variant="primary" loading={save.isPending} disabled={!dirty}>{t.common.save}</Button></CardFooter></Card>
    <Card><CardHeader title={a.testMail} description={a.testHint} /><CardBody className="space-y-4"><p className="break-all font-mono text-sm text-description">{me.user.email}</p>{test.error && <Callout tone="danger">{errorText(t, test.error)}</Callout>}<Button type="button" disabled={!settings.enabled || dirty || save.isPending} loading={test.isPending} onClick={() => test.mutate()}>{a.testMail}</Button></CardBody></Card>
  </form>
}
// Resetting a user's two-factor is a sensitive admin action: it asks for a recent authentication.
export function PlatformUsersSection() {
  return <StepUpProvider><PlatformUsers /></StepUpProvider>
}
function PlatformUsers() {
  const a = useAccountText(), t = useT()
  const [search, setSearch] = React.useState(''), [offset, setOffset] = React.useState(0)
  const [selected, setSelected] = React.useState<User | null>(null)
  const [resetting, setResetting] = React.useState<PlatformUser | null>(null)
  const deferredSearch = React.useDeferredValue(search)
  const state = useQuery({ queryKey: ['platform-users', deferredSearch, offset], queryFn: () => api.platformUsers(deferredSearch, offset) })
  const mail = useQuery({ queryKey: ['platform-mail'], queryFn: api.mailSettings })
  return <div className="space-y-5">
    <p className="max-w-2xl font-desc text-sm text-description">{a.userHint}</p>
    <Field label={a.search} htmlFor="user-search"><Input id="user-search" type="search" value={search} maxLength={254} className="sm:max-w-md" onChange={(e) => { setSearch(e.target.value); setOffset(0) }} /></Field>
    {state.isPending ? <SettingsSkeleton variant="list" /> : state.isError ? <ErrorState error={state.error} onRetry={() => state.refetch()} /> : <Card>
      {!state.data.items.length ? <p className="p-8 text-center text-description">{a.noUsers}</p> : <ul className="divide-y divide-border-light">{state.data.items.map((u) => <li key={u.id} className="flex flex-wrap items-center justify-between gap-4 px-5 py-4"><div className="min-w-0"><p className="break-words font-medium text-title">{u.name}</p><p className="break-all font-mono text-xs text-description">{u.email}</p></div><div className="flex shrink-0 flex-wrap items-center gap-2">{u.two_factor && <Badge tone="outline">{a.twoFactor}</Badge>}{u.two_factor && <Button size="sm" onClick={() => setResetting(u)}>{a.resetTwoFactor}</Button>}<Button size="sm" onClick={() => setSelected(u)}>{a.reset}</Button></div></li>)}</ul>}
      <CardFooter className="justify-end gap-2"><Button size="sm" disabled={!offset} onClick={() => setOffset(offset - 25)}>{a.previous}</Button><Button size="sm" disabled={!state.data.has_more} onClick={() => setOffset(offset + 25)}>{a.next}</Button></CardFooter>
    </Card>}
    {mail.error && <Callout tone="danger">{errorText(t, mail.error)}</Callout>}
    {selected && <ResetUserDialog user={selected} emailEnabled={!!mail.data?.enabled} onClose={() => setSelected(null)} />}
    {resetting && <ResetTwoFactorDialog user={resetting} onClose={() => setResetting(null)} />}
  </div>
}
function ResetTwoFactorDialog({ user, onClose }: { user: PlatformUser; onClose: () => void }) {
  const a = useAccountText(), t = useT(), qc = useQueryClient(), guard = useStepUp()
  const reset = useMutation({
    gcTime: 0,
    mutationFn: () => guard(() => api.resetUserTwoFactor(user.id)),
    onSuccess: () => { void qc.invalidateQueries({ queryKey: ['platform-users'] }); toast(a.resetTwoFactorDone(user.name)); onClose() },
  })
  const err = reset.error && !isStepUpCancelled(reset.error) ? reset.error : null
  return <ConfirmDialog open onOpenChange={(open) => { if (!open) onClose() }} title={`${a.resetTwoFactor} · ${user.email}`} body={a.resetTwoFactorHint} confirmLabel={a.resetTwoFactor} danger loading={reset.isPending} onConfirm={() => reset.mutate()}>
    {err && <Callout tone="danger">{errorText(t, err)}</Callout>}
  </ConfirmDialog>
}
function ResetUserDialog({ user, emailEnabled, onClose }: { user: User; emailEnabled: boolean; onClose: () => void }) {
  const a = useAccountText(), t = useT()
  const [sendEmail, setSendEmail] = React.useState(emailEnabled)
  const [result, setResult] = React.useState<AccountLink | null>(null)
  const reset = useMutation({ gcTime: 0, mutationFn: async () => { const result = await api.createPasswordReset(user.id, sendEmail); setResult(result) } })
  return <Dialog open onOpenChange={(open) => { if(!open && !reset.isPending) onClose() }}><DialogContent title={a.reset} description={user.email} dismissible={!reset.isPending} footer={<><Button disabled={reset.isPending} onClick={onClose}>{result ? a.close : t.common.cancel}</Button>{!result && <Button variant="primary" loading={reset.isPending} onClick={() => reset.mutate()}>{a.createReset}</Button>}</>}>
    {result ? <AccountLinkResult result={result} /> : <div className="space-y-4"><p className="font-desc text-sm text-description">{a.resetHint}</p>{emailEnabled ? <label className="flex items-center gap-3"><input type="checkbox" checked={sendEmail} onChange={(e) => setSendEmail(e.target.checked)} />{a.sendEmail}</label> : <Callout>{a.emailUnavailable}</Callout>}{reset.error && <Callout tone="danger">{errorText(t, reset.error)}</Callout>}</div>}
  </DialogContent></Dialog>
}

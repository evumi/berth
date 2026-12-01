import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { api } from '@/lib/api'
import { q } from '@/lib/queries'
import { normalizeRole, type AccessScope, type AccountLink, type Invitation, type ProjectGrant, type ProjectRole, type StandardRole } from '@/lib/types'
import { errorText, fmtDateTime, useLang, useT } from '@/i18n'
import { useAccountText } from '@/i18n/accounts'
import { SettingsSkeleton } from './settings-skeleton'
import { AccountLinkResult } from './account-settings'
import { ErrorState } from './common'
import { SEC_BODY, SEC_HEAD } from './project-settings'
import { Button } from './ui/button'
import { Badge } from './ui/badge'
import { Card, CardBody, CardHeader } from './ui/card'
import { Dialog, DialogContent } from './ui/dialog'
import { Checkbox, Field, Input, NativeSelect } from './ui/input'
import { Callout } from './ui/feedback'
import { ConfirmDialog } from './confirm'

const INVITE_ROLES: StandardRole[] = ['viewer', 'qa', 'eng', 'owner']
const PROJECT_ROLES: ProjectRole[] = ['admin', 'eng', 'qa', 'viewer']

export function Invitations({ org }: { org: string }) {
  const a = useAccountText(), t = useT(), lang = useLang(), qc = useQueryClient()
  const key = ['invitations', org]
  const state = useQuery({ queryKey: key, queryFn: () => api.invitations(org) })
  const [adding, setAdding] = React.useState(false)
  const [action, setAction] = React.useState<{ invite: Invitation; kind: 'renew' | 'send' | 'revoke' } | null>(null)
  const [result, setResult] = React.useState<AccountLink | null>(null)
  const change = useMutation({
    gcTime: 0,
    mutationFn: async () => {
      if (!action) return
      if (action.kind === 'revoke') await api.revokeInvitation(org, action.invite.id)
      else setResult(await api.renewInvitation(org, action.invite.id, action.kind === 'send'))
    },
    onSuccess: () => {
      setAction(null)
      void qc.invalidateQueries({ queryKey: key })
    },
  })
  if (state.isPending) return <SettingsSkeleton variant="list" />
  if (state.isError) return <ErrorState error={state.error} onRetry={() => state.refetch()} />
  return <>
    <Card>
      <CardHeader className={SEC_HEAD} title={a.invitations} description={a.invitationHint} actions={<Button size="sm" variant="primary" onClick={() => setAdding(true)}>{a.invite}</Button>} />
      <CardBody className={`${SEC_BODY} flex flex-col gap-4`}>
        {!state.data.email_enabled && <Callout>{a.emailUnavailable}</Callout>}
        {!state.data.items.length ? <div className="rounded-lg bg-fill-weak px-4 py-8 text-center"><p className="font-medium text-title">{a.emptyInvites}</p><p className="mt-1 font-desc text-sm text-description">{a.emptyHint}</p></div> : <ul className="divide-y divide-border-light border-t border-border-light">{state.data.items.map((i) => <li key={i.id} className="flex flex-wrap items-center justify-between gap-4 py-4 last:pb-0">
          <div className="min-w-0 space-y-1"><p className="break-all text-sm font-medium text-title">{i.email}</p><div className="flex flex-wrap items-center gap-2"><Badge tone="outline">{t.roles[normalizeRole(i.role)]}</Badge>{i.access_scope === 'selected_projects' && <Badge tone="neutral">{t.members.selectedProjects}{i.project_grants?.length ? ` (${i.project_grants.length})` : ''}</Badge>}<Badge tone={i.status === 'expired' ? 'neutral' : 'accent'}>{i.status === 'expired' ? a.expired : a.pending}</Badge><span className="font-desc text-xs text-description">{a.expires} {fmtDateTime(lang, i.expires_at)}</span></div></div>
          <div className="flex flex-wrap gap-2"><Button size="sm" onClick={() => { change.reset(); setAction({ invite: i, kind: 'renew' }) }}>{a.renew}</Button>{state.data.email_enabled && <Button size="sm" onClick={() => { change.reset(); setAction({ invite: i, kind: 'send' }) }}>{a.resend}</Button>}<Button size="sm" variant="danger-ghost" onClick={() => { change.reset(); setAction({ invite: i, kind: 'revoke' }) }}>{a.revoke}</Button></div>
        </li>)}</ul>}
      </CardBody>
    </Card>
    {adding && <InviteDialog org={org} emailEnabled={state.data.email_enabled} onClose={() => setAdding(false)} />}
    <ConfirmDialog open={!!action} onOpenChange={(v) => { if (!v) setAction(null) }} title={action?.kind === 'revoke' ? a.revoke : action?.kind === 'send' ? a.resend : a.renew} body={<div className="space-y-3"><p className="break-all">{action?.invite.email}</p><p>{action?.kind === 'revoke' ? a.revokeHint : a.renewHint}</p>{change.error && <Callout tone="danger">{errorText(t, change.error)}</Callout>}</div>} danger={action?.kind === 'revoke'} loading={change.isPending} onConfirm={() => change.mutate()} />
    <Dialog open={!!result} onOpenChange={(v) => { if (!v) setResult(null) }}><DialogContent title={a.linkReady} footer={<Button onClick={() => setResult(null)}>{a.close}</Button>}>{result && <AccountLinkResult result={result} />}</DialogContent></Dialog>
  </>
}

function InviteDialog({ org, emailEnabled, onClose }: { org: string; emailEnabled: boolean; onClose: () => void }) {
  const a = useAccountText(), t = useT(), qc = useQueryClient()
  const projects = useQuery(q.projects(org))
  const [email, setEmail] = React.useState('')
  const [role, setRole] = React.useState<StandardRole>('eng')
  const [scope, setScope] = React.useState<AccessScope>('all_projects')
  const [grants, setGrants] = React.useState<Record<string, ProjectRole>>({})
  const [sendEmail, setSendEmail] = React.useState(emailEnabled)
  const [result, setResult] = React.useState<AccountLink | null>(null)

  const effectiveScope: AccessScope = role === 'owner' ? 'all_projects' : scope
  const defaultGrantRole: ProjectRole = role === 'qa' ? 'qa' : role === 'viewer' ? 'viewer' : 'eng'

  const create = useMutation({
    gcTime: 0,
    mutationFn: async () => {
      const project_grants: ProjectGrant[] | undefined =
        effectiveScope === 'selected_projects'
          ? Object.entries(grants).map(([project_id, r]) => ({ project_id, role: r }))
          : undefined
      setResult(await api.createInvitation(org, { email, role, access_scope: effectiveScope, project_grants, send_email: sendEmail }))
    },
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: ['invitations', org] })
    },
  })

  return (
    <Dialog open onOpenChange={(v) => { if (!v && !create.isPending) onClose() }}>
      <DialogContent
        title={a.invite}
        description={a.inviteHint}
        dismissible={!create.isPending}
        footer={
          <>
            <Button onClick={onClose} disabled={create.isPending}>
              {result ? a.close : t.common.cancel}
            </Button>
            {!result && (
              <Button type="submit" form="create-invitation" variant="primary" loading={create.isPending}>
                {a.invite}
              </Button>
            )}
          </>
        }
      >
        {result ? (
          <AccountLinkResult result={result} />
        ) : (
          <form
            id="create-invitation"
            className="space-y-4"
            onSubmit={(e) => {
              e.preventDefault()
              create.mutate()
            }}
          >
            <Field label={t.auth.email} htmlFor="invite-email">
              <Input id="invite-email" type="email" required autoFocus maxLength={254} value={email} disabled={create.isPending} onChange={(e) => setEmail(e.target.value)} />
            </Field>
            <Field label={t.members.role} htmlFor="invite-role" hint={t.roleHints[role]}>
              <NativeSelect
                id="invite-role"
                value={role}
                disabled={create.isPending}
                onChange={(e) => {
                  const next = e.target.value as StandardRole
                  setRole(next)
                  if (next === 'owner') setScope('all_projects')
                }}
              >
                {INVITE_ROLES.map((r) => (
                  <option key={r} value={r}>
                    {t.roles[r]}
                  </option>
                ))}
              </NativeSelect>
            </Field>
            {role !== 'owner' && (
              <Field label={t.members.accessScope} htmlFor="invite-scope" hint={t.members.scopeHint}>
                <NativeSelect id="invite-scope" value={scope} disabled={create.isPending} onChange={(e) => setScope(e.target.value as AccessScope)}>
                  <option value="all_projects">{t.members.allProjects}</option>
                  <option value="selected_projects">{t.members.selectedProjects}</option>
                </NativeSelect>
              </Field>
            )}
            {effectiveScope === 'selected_projects' && (
              <div className="space-y-2">
                <div className="text-sm font-medium text-title">{t.members.projectGrants}</div>
                <div className="max-h-48 divide-y divide-border-light overflow-auto rounded-lg bg-fill-weak px-3">
                  {(projects.data?.items ?? []).length === 0 ? (
                    <p className="py-3 text-xs text-description">{t.members.noGrants}</p>
                  ) : (
                    (projects.data?.items ?? []).map((p) => {
                      const pr = grants[p.id]
                      const checked = !!pr
                      return (
                        <div key={p.id} className="flex min-h-10 items-center justify-between gap-2 py-2">
                          <label className="flex min-w-0 flex-1 cursor-pointer items-center gap-2.5 text-sm text-title">
                            <Checkbox
                              checked={checked}
                              onChange={(e) =>
                                setGrants((cur) => {
                                  const next = { ...cur }
                                  if (e.target.checked) next[p.id] = defaultGrantRole
                                  else delete next[p.id]
                                  return next
                                })
                              }
                            />
                            <span className="truncate">{p.name}</span>
                          </label>
                          {checked && (
                            <NativeSelect
                              inputSize="sm"
                              value={pr}
                              onChange={(e) => setGrants((cur) => ({ ...cur, [p.id]: e.target.value as ProjectRole }))}
                              className="w-32"
                            >
                              {PROJECT_ROLES.map((r) => (
                                <option key={r} value={r}>
                                  {t.roles[r]}
                                </option>
                              ))}
                            </NativeSelect>
                          )}
                        </div>
                      )
                    })
                  )}
                </div>
              </div>
            )}
            {emailEnabled ? (
              <label className="flex cursor-pointer items-center gap-2.5 text-sm text-body">
                <Checkbox checked={sendEmail} disabled={create.isPending} onChange={(e) => setSendEmail(e.target.checked)} />
                {a.sendEmail}
              </label>
            ) : (
              <Callout>{a.emailUnavailable}</Callout>
            )}
            {create.error && <Callout tone="danger">{errorText(t, create.error)}</Callout>}
          </form>
        )}
      </DialogContent>
    </Dialog>
  )
}

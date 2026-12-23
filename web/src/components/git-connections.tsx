import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { GitBranch, GitFork, KeyRound, Pencil, Plus, Trash2 } from 'lucide-react'
import { ApiError, api } from '@/lib/api'
import { checkTrustedHost, hostOf, tokenExpiry } from '@/lib/git-connections'
import { q, qk } from '@/lib/queries'
import type { GitConnection, GitProvider } from '@/lib/types'
import { fmtDate, useLang, useT } from '@/i18n'
import { useGitText } from '@/i18n/git'
import { Dot, ErrorState } from './common'
import { ConfirmDialog } from './confirm'
import { SettingsSkeleton } from './settings-skeleton'
import { toastError } from './toast-error'
import { useMe } from './shell'
import { Button } from './ui/button'
import { Card, CardBody, CardHeader } from './ui/card'
import { Dialog, DialogContent } from './ui/dialog'
import { Callout, toast } from './ui/feedback'
import { Field, Input } from './ui/input'
import { SEC_BODY, SEC_HEAD } from './project-settings'

export const PROVIDER_ICON = { gitlab: GitBranch, gitea: GitFork } as const

type Editing = { kind: 'add' } | { kind: 'rotate' | 'rename'; connection: GitConnection }

/** Org Git settings: the connections of one token-based provider (GitLab or Gitea). */
export function GitConnectionsSection({ org, provider, owner }: { org: string; provider: GitProvider; owner: boolean }) {
  const t = useT()
  const g = useGitText()
  const p = g.providers[provider]
  const Icon = PROVIDER_ICON[provider]
  const conns = useQuery(q.gitConnections(org))
  const qc = useQueryClient()
  const [editing, setEditing] = React.useState<Editing | null>(null)
  const [removing, setRemoving] = React.useState<GitConnection | null>(null)
  const remove = useMutation({
    mutationFn: (c: GitConnection) => api.deleteGitConnection(org, c.id),
    onSuccess: () => {
      setRemoving(null)
      toast(g.removed)
      void qc.invalidateQueries({ queryKey: qk.gitConnections(org) })
      void qc.invalidateQueries({ queryKey: ['org', org, 'project'] })
    },
    onError: (e) => {
      setRemoving(null)
      toastError(t, e)
    },
  })
  const items = (conns.data ?? []).filter((c) => c.provider === provider)
  return (
    <Card data-testid={`git-${provider}-card`}>
      <CardHeader
        className={SEC_HEAD}
        icon={<Icon />}
        title={p.title}
        description={p.hint}
        actions={owner ? (
          <Button size="sm" variant="secondary" onClick={() => setEditing({ kind: 'add' })} data-testid={`git-${provider}-add`}>
            <Plus />
            {g.add}
          </Button>
        ) : null}
      />
      <CardBody className={SEC_BODY}>
      {conns.isPending ? (
        <SettingsSkeleton variant="list" embedded />
      ) : conns.isError ? (
        <ErrorState error={conns.error} onRetry={() => void conns.refetch()} />
      ) : items.length === 0 ? (
        <p className="rounded-lg bg-fill-weak px-4 py-5 text-center font-desc text-sm text-description">{p.empty}</p>
      ) : (
        <ul className="divide-y divide-border-light border-t border-border-light">
          {items.map((c) => (
            <ConnectionRow key={c.id} c={c} owner={owner} onRotate={() => setEditing({ kind: 'rotate', connection: c })} onRename={() => setEditing({ kind: 'rename', connection: c })} onRemove={() => setRemoving(c)} />
          ))}
        </ul>
      )}
      {!owner && !conns.isPending && <p className="mt-3 font-desc text-sm text-description">{g.ownerOnly}</p>}
      </CardBody>
      {editing && <ConnectionDialog key={editing.kind === 'add' ? 'add' : `${editing.kind}-${editing.connection.id}`} org={org} provider={provider} editing={editing} onDone={() => setEditing(null)} />}
      {removing && (
        <ConfirmDialog
          open
          danger
          title={g.removeTitle(removing.name)}
          body={g.removeBody}
          confirmLabel={g.remove}
          loading={remove.isPending}
          onOpenChange={(open) => !open && setRemoving(null)}
          onConfirm={() => remove.mutate(removing)}
        />
      )}
    </Card>
  )
}

function ConnectionRow({ c, owner, onRotate, onRename, onRemove }: { c: GitConnection; owner: boolean; onRotate: () => void; onRename: () => void; onRemove: () => void }) {
  const g = useGitText()
  const lang = useLang()
  const exp = tokenExpiry(c.token_expires_at)
  const date = c.token_expires_at ? fmtDate(lang, c.token_expires_at) : ''
  // One line says what needs attention: a refused token first, then an expiring or expired one.
  const note =
    c.status === 'error'
      ? { tone: 'danger' as const, text: g.problemDefault }
      : exp.state === 'expired'
        ? { tone: 'danger' as const, text: g.expired(date) }
        : exp.state === 'soon'
          ? { tone: 'warn' as const, text: g.expiresSoon(exp.days, date) }
          : null
  // The name defaults to the host: say it once.
  const host = hostOf(c.base_url)
  const meta = [host === c.name ? '' : host, g.account(c.account), `••••${c.token_last4}`, g.services(c.services), exp.state === 'ok' ? g.expires(date) : '']
  return (
    <li className="flex min-w-0 items-center gap-4 py-4" data-testid="git-connection">
      <div className="min-w-0 flex-1">
        <h3 className="truncate text-base font-medium text-title">{c.name}</h3>
        <p className="mt-1 flex min-w-0 flex-wrap items-baseline gap-x-1.5 text-xs text-description">
          {meta.filter(Boolean).map((m, i) => (
            <React.Fragment key={i}>
              {i > 0 && <span aria-hidden>·</span>}
              <span className={m === host || m.startsWith('••••') ? 'min-w-0 truncate font-mono' : undefined}>{m}</span>
            </React.Fragment>
          ))}
        </p>
        {note && (
          <p className="mt-1 flex min-w-0 items-start gap-1.5 text-sm">
            <Dot tone={note.tone} className="mt-2" />
            <span className={note.tone === 'danger' ? 'min-w-0 text-danger-fg' : 'min-w-0 text-warning-fg'}>{note.text}</span>
          </p>
        )}
      </div>
      {owner && (
        <div className="flex shrink-0 gap-0.5">
          <Button size="icon-sm" variant="ghost" aria-label={`${g.rotate} ${c.name}`} title={g.rotate} onClick={onRotate}>
            <KeyRound />
          </Button>
          <Button size="icon-sm" variant="ghost" aria-label={`${g.rename} ${c.name}`} title={g.rename} onClick={onRename}>
            <Pencil />
          </Button>
          <Button size="icon-sm" variant="danger-ghost" aria-label={`${g.remove} ${c.name}`} title={g.remove} onClick={onRemove}>
            <Trash2 />
          </Button>
        </div>
      )}
    </li>
  )
}

type FieldErrors = { base_url?: string; token?: string; name?: string; form?: string }

function ConnectionDialog({ org, provider, editing, onDone }: { org: string; provider: GitProvider; editing: Editing; onDone: () => void }) {
  const t = useT()
  const g = useGitText()
  const p = g.providers[provider]
  const me = useMe()
  const qc = useQueryClient()
  const ids = React.useId()
  const connection = editing.kind === 'add' ? undefined : editing.connection
  const [baseUrl, setBaseUrl] = React.useState('')
  const [token, setToken] = React.useState('')
  const [name, setName] = React.useState(editing.kind === 'rename' ? editing.connection.name : '')
  const [errors, setErrors] = React.useState<FieldErrors>({})
  const save = useMutation({
    mutationFn: () =>
      editing.kind === 'add'
        ? api.createGitConnection(org, { provider, base_url: baseUrl.trim(), token, ...(name.trim() ? { name: name.trim() } : {}) })
        : api.updateGitConnection(org, editing.connection.id, editing.kind === 'rotate' ? { token } : { name: name.trim() }),
    onSuccess: () => {
      toast(editing.kind === 'add' ? g.added : editing.kind === 'rotate' ? g.tokenRotated : g.renamed)
      void qc.invalidateQueries({ queryKey: qk.gitConnections(org) })
      onDone()
    },
    onError: (e) => {
      if (e instanceof ApiError && e.field && (e.field === 'base_url' || e.field === 'token' || e.field === 'name')) setErrors({ [e.field]: e.message })
      else if (e instanceof ApiError && e.code === 'conflict') setErrors({ name: e.message })
      else toastError(t, e)
    },
  })
  const title = editing.kind === 'add' ? g.addTitle(p.name) : editing.kind === 'rotate' ? g.rotateTitle(editing.connection.name) : g.renameTitle(editing.connection.name)
  const valid = editing.kind === 'add' ? !!baseUrl.trim() && !!token : editing.kind === 'rotate' ? !!token : !!name.trim()
  return (
    <Dialog open onOpenChange={(open) => !open && !save.isPending && onDone()}>
      <DialogContent
        title={title}
        className="sm:max-w-md"
        dismissible={!save.isPending}
        footer={
          <>
            <Button type="button" onClick={onDone} disabled={save.isPending}>
              {t.common.cancel}
            </Button>
            <Button type="submit" form={`${ids}-form`} variant="primary" loading={save.isPending} disabled={!valid}>
              {editing.kind === 'add' ? g.add : t.common.save}
            </Button>
          </>
        }
      >
        <form
          id={`${ids}-form`}
          className="flex min-w-0 flex-col gap-4"
          noValidate
          onSubmit={(e) => {
            e.preventDefault()
            setErrors({})
            save.mutate()
          }}
        >
          {editing.kind === 'add' && (
            <Field
              label={g.baseUrl}
              htmlFor={`${ids}-url`}
              hint={g.baseUrlHint}
              error={errors.base_url && (
                <>
                  {errors.base_url}
                  {me.platform_admin && (
                    <> <Link to="/o/$org/settings/platform" params={{ org }} search={{ section: 'git' }} className="underline underline-offset-2">{g.trustHostLink}</Link></>
                  )}
                </>
              )}
            >
              <Input id={`${ids}-url`} inputMode="url" autoFocus autoComplete="off" spellCheck={false} placeholder={p.urlPlaceholder} value={baseUrl} onChange={(e) => setBaseUrl(e.target.value)} aria-invalid={!!errors.base_url || undefined} className="font-mono" />
            </Field>
          )}
          {editing.kind !== 'rename' && (
            <Field label={g.token} htmlFor={`${ids}-token`} hint={editing.kind === 'add' ? p.token : g.rotateHint} error={errors.token}>
              <Input id={`${ids}-token`} type="password" autoComplete="new-password" autoFocus={editing.kind === 'rotate'} value={token} onChange={(e) => setToken(e.target.value)} aria-invalid={!!errors.token || undefined} className="font-mono" />
            </Field>
          )}
          {editing.kind !== 'rotate' && (
            <Field label={g.name} optional={editing.kind === 'add' ? g.nameOptional : undefined} htmlFor={`${ids}-name`} error={errors.name}>
              <Input id={`${ids}-name`} maxLength={64} autoComplete="off" autoFocus={editing.kind === 'rename'} placeholder={editing.kind === 'add' ? g.namePlaceholder : undefined} value={name} onChange={(e) => setName(e.target.value)} aria-invalid={!!errors.name || undefined} />
            </Field>
          )}
          {connection && editing.kind === 'rotate' && connection.status === 'error' && <Callout tone="warn">{g.problemDefault}</Callout>}
        </form>
      </DialogContent>
    </Dialog>
  )
}

/** Platform settings → Git hosts: self-hosted instances connections may reach on private networks. */
export function TrustedGitHostsSection() {
  const t = useT()
  const g = useGitText()
  const qc = useQueryClient()
  const hosts = useQuery(q.gitTrustedHosts())
  const [draft, setDraft] = React.useState('')
  const [error, setError] = React.useState<string>()
  const save = useMutation({
    mutationFn: (next: string[]) => api.putGitTrustedHosts(next),
    onSuccess: (next) => {
      qc.setQueryData(qk.gitTrustedHosts, next)
      setDraft('')
      toast(g.trustedHostsSaved)
    },
    onError: (e) => {
      if (e instanceof ApiError && e.field === 'hosts') setError(e.message)
      else toastError(t, e)
    },
  })
  if (hosts.isPending) return <SettingsSkeleton />
  if (hosts.isError) return <ErrorState error={hosts.error} onRetry={() => void hosts.refetch()} />
  const list = hosts.data
  const add = (e: React.FormEvent) => {
    e.preventDefault()
    const check = checkTrustedHost(draft, list)
    if (!check.ok) return setError(g.trustedHostErrors[check.reason])
    setError(undefined)
    save.mutate([...list, check.host])
  }
  return (
    <Card data-testid="git-trusted-hosts">
      <CardHeader className={SEC_HEAD} description={g.trustedHostsHint} />
      <CardBody className={`${SEC_BODY} flex flex-col gap-4`}>
        <form onSubmit={add} className="flex items-start gap-2" noValidate>
          <Field className="min-w-0 flex-1 sm:max-w-sm" error={error}>
            <Input aria-label={g.trustedHostPlaceholder} value={draft} onChange={(e) => { setDraft(e.target.value); setError(undefined) }} placeholder={g.trustedHostPlaceholder} autoComplete="off" spellCheck={false} aria-invalid={!!error || undefined} className="font-mono" />
          </Field>
          <Button type="submit" variant="secondary" loading={save.isPending} disabled={!draft.trim()}>
            <Plus />
            {g.trustedHostAdd}
          </Button>
        </form>
        {list.length === 0 ? (
          <p className="rounded-lg bg-fill-weak px-4 py-5 text-center font-desc text-sm text-description">{g.trustedHostsEmpty}</p>
        ) : (
          <ul className="flex min-w-0 flex-col divide-y divide-border-light">
            {list.map((h) => (
              <li key={h} className="flex min-w-0 items-center gap-4 py-2 first:pt-0 last:pb-0" data-testid="git-trusted-host">
                <code className="min-w-0 flex-1 truncate font-mono text-sm text-title">{h}</code>
                <Button size="icon-sm" variant="danger-ghost" aria-label={g.trustedHostRemove(h)} title={g.trustedHostRemove(h)} disabled={save.isPending} onClick={() => save.mutate(list.filter((x) => x !== h))}>
                  <Trash2 />
                </Button>
              </li>
            ))}
          </ul>
        )}
      </CardBody>
    </Card>
  )
}

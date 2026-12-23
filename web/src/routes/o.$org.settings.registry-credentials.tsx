import * as React from 'react'
import { createFileRoute } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { api } from '@/lib/api'
import { qk } from '@/lib/queries'
import type { RegistryCredential, RegistryCredentialInput } from '@/lib/types'
import { KeyRound, Pencil, Plus, Trash2 } from 'lucide-react'
import { useT } from '@/i18n'
import { singleLabelServer } from '@/lib/db-options'
import { isGhcr } from '@/lib/registry-check'
import { GhcrHowTo } from '@/components/registry-hint'
import { toastError } from '@/components/toast-error'
import { can, useOrgRole } from '@/components/shell'
import { ErrorState, PageActions } from '@/components/common'
import { SettingsSkeleton } from '@/components/settings-skeleton'
import { ConfirmDialog } from '@/components/confirm'
import { Button } from '@/components/ui/button'
import { Field, Input } from '@/components/ui/input'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Callout, EmptyState, toast } from '@/components/ui/feedback'

export const Route = createFileRoute('/o/$org/settings/registry-credentials')({ component: Credentials })

function Credentials() {
  const { org } = Route.useParams()
  const t = useT(); const b = t.remoteBuild
  const owner = can(useOrgRole(org), 'owner')
  const qc = useQueryClient()
  const list = useQuery({ queryKey: qk.registryCredentials(org), queryFn: () => api.registryCredentials(org), enabled: owner })
  const [editing, setEditing] = React.useState<RegistryCredential | 'new' | null>(null)
  const [removing, setRemoving] = React.useState<RegistryCredential | null>(null)
  const remove = useMutation({ mutationFn: (id: string) => api.deleteRegistryCredential(org, id), onSuccess: () => { setRemoving(null); void qc.invalidateQueries({ queryKey: qk.registryCredentials(org) }); toast(b.deleted) }, onError: (e) => toastError(t, e) })
  if (!owner) return <Callout>{b.owner}</Callout>
  if (list.isPending) return <SettingsSkeleton variant="list" titled={false} />
  const items = list.data?.items ?? []
  const add = <Button variant="primary" onClick={() => setEditing('new')}><Plus />{b.add}</Button>
  return <section className="flex min-w-0 flex-col gap-4">
    {/* The settings layout's page header carries the title and the description. */}
    {items.length > 0 && <PageActions>{add}</PageActions>}
    {list.isError ? <ErrorState error={list.error} onRetry={() => void list.refetch()} />
      : items.length === 0 ? <EmptyState icon={KeyRound} title={b.emptyTitle} body={b.emptyBody} action={add} />
      : <ul className="flex min-w-0 flex-col divide-y divide-border-light">
        {items.map(c => {
          // A host without a dot cannot be matched to an image, so the credential can only be deleted.
          const unusable = singleLabelServer(c.server)
          return <li key={c.id} className="flex min-w-0 items-center gap-4 py-4 first:pt-0 last:pb-0" data-testid="registry-credential">
            <div className="min-w-0 flex-1">
              <h3 className="truncate text-base font-medium text-title">{c.name}</h3>
              <p className="mt-1 flex min-w-0 items-baseline gap-1.5 text-xs text-description">
                <code className="min-w-0 truncate font-mono" title={c.server}>{c.server}</code>
                <span className="shrink-0">· {c.username} · ••••{c.password_last4}</span>
              </p>
              {unusable && <p className="mt-1 max-w-3xl text-pretty text-xs text-warning-fg">{t.dbOptions.singleLabelCredential(c.server)}</p>}
            </div>
            <div className="flex shrink-0 gap-0.5">
              {!unusable && <Button size="icon-sm" variant="ghost" aria-label={`${b.edit} ${c.name}`} title={b.edit} onClick={() => setEditing(c)}><Pencil /></Button>}
              <Button size="icon-sm" variant="danger-ghost" aria-label={`${b.remove} ${c.name}`} title={b.remove} onClick={() => setRemoving(c)}><Trash2 /></Button>
            </div>
          </li>
        })}
      </ul>}
    {editing && <CredentialDialog key={typeof editing === 'string' ? editing : editing.id} org={org} credential={editing === 'new' ? undefined : editing} onDone={() => setEditing(null)} />}
    {removing && <ConfirmDialog open danger title={b.remove} confirmLabel={t.common.delete} body={<>{b.removeHint}<span className="mt-2 block font-medium text-title">{removing.name}</span></>} loading={remove.isPending} onOpenChange={open => !open && setRemoving(null)} onConfirm={() => remove.mutate(removing.id)} />}
  </section>
}

function CredentialDialog({ org, credential, onDone }: { org: string; credential?: RegistryCredential; onDone: () => void }) {
  const t = useT(); const b = t.remoteBuild; const qc = useQueryClient()
  const [value, setValue] = React.useState<RegistryCredentialInput>({ name: credential?.name || '', server: credential?.server || '', username: credential?.username || '', password: '' })
  const save = useMutation({ mutationFn: () => {
    const { password, ...metadata } = value
    const body = { ...metadata, ...(password ? { password } : {}) }
    return credential ? api.updateRegistryCredential(org, credential.id, body) : api.createRegistryCredential(org, body)
  }, onSuccess: () => { void qc.invalidateQueries({ queryKey: qk.registryCredentials(org) }); toast(b.saved); onDone() }, onError: (e) => toastError(t, e) })
  return <Dialog open onOpenChange={open => !open && onDone()}>
    <DialogContent title={credential ? b.edit : b.add} footer={<><Button onClick={onDone}>{t.common.cancel}</Button><Button form="registry-credential" type="submit" variant="primary" loading={save.isPending}>{t.common.save}</Button></>}>
      <form id="registry-credential" className="flex flex-col gap-5" onSubmit={e => { e.preventDefault(); save.mutate() }}>
        {(['name', 'server', 'username', 'password'] as const).map(key => <Field key={key} label={b[key]} htmlFor={`registry-${key}`} hint={key === 'password' && credential ? b.passwordHint : key === 'server' ? (isGhcr(value.server) ? <GhcrHowTo /> : b.serverHint) : undefined}>
          <Input id={`registry-${key}`} required={key !== 'password' || !credential} maxLength={key === 'name' ? 64 : key === 'username' ? 256 : key === 'password' ? 16384 : 259} type={key === 'password' ? 'password' : 'text'} autoComplete={key === 'password' ? 'new-password' : 'off'} className={key === 'server' ? 'font-mono' : undefined} value={value[key] || ''} onChange={e => setValue(v => ({ ...v, [key]: e.target.value }))} />
        </Field>)}
      </form>
    </DialogContent>
  </Dialog>
}

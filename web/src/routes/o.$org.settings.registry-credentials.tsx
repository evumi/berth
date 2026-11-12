import * as React from 'react'
import { createFileRoute } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { api } from '@/lib/api'
import { qk } from '@/lib/queries'
import type { RegistryCredential, RegistryCredentialInput } from '@/lib/types'
import { useT } from '@/i18n'
import { singleLabelServer } from '@/lib/db-options'
import { can, toastError, useOrgRole } from '@/components/shell'
import { ErrorState } from '@/components/common'
import { SettingsSkeleton } from '@/components/settings-skeleton'
import { ConfirmDialog } from '@/components/confirm'
import { Button } from '@/components/ui/button'
import { Field, Input } from '@/components/ui/input'
import { Callout, toast } from '@/components/ui/feedback'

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
  if (list.isPending) return <SettingsSkeleton variant="list" />
  return <section className="flex flex-col gap-5 rounded-lg bg-surface-medium p-5 shadow-xs sm:p-6">
    <div className="flex items-center justify-between gap-3"><h2 className="text-2xl font-medium text-title">{b.registries}</h2><Button variant="primary" onClick={() => setEditing('new')}>{b.add}</Button></div>
    {list.isError && <ErrorState error={list.error} onRetry={() => void list.refetch()} />}
    {list.data?.items.map(c => <div key={c.id} className="flex flex-wrap items-center justify-between gap-3 border-b border-border-light py-3">
      <div><div className="font-medium text-title">{c.name}</div><p className="font-mono text-sm text-description">{c.server} · {c.username} · ••••{c.password_last4}</p></div>
      <div className="flex gap-2">{!singleLabelServer(c.server) && <Button onClick={() => setEditing(c)}>{b.edit}</Button>}<Button variant="danger" onClick={() => setRemoving(c)}>{b.remove}</Button></div>
      {singleLabelServer(c.server) && <Callout tone="warn" className="w-full">{t.dbOptions.singleLabelCredential(c.server)}</Callout>}
    </div>)}
    {editing && <CredentialForm key={typeof editing === 'string' ? editing : editing.id} org={org} credential={editing === 'new' ? undefined : editing} onDone={() => setEditing(null)} />}
    {removing && <ConfirmDialog open title={b.remove} body={<>{b.removeHint}<p className="mt-2 font-medium">{removing.name}</p></>} loading={remove.isPending} onOpenChange={open => !open && setRemoving(null)} onConfirm={() => remove.mutate(removing.id)} />}
  </section>
}

function CredentialForm({ org, credential, onDone }: { org: string; credential?: RegistryCredential; onDone: () => void }) {
  const t = useT(); const b = t.remoteBuild; const qc = useQueryClient()
  const [value, setValue] = React.useState<RegistryCredentialInput>({ name: credential?.name || '', server: credential?.server || '', username: credential?.username || '', password: '' })
  const save = useMutation({ mutationFn: () => {
    const { password, ...metadata } = value
    const body = { ...metadata, ...(password ? { password } : {}) }
    return credential ? api.updateRegistryCredential(org, credential.id, body) : api.createRegistryCredential(org, body)
  }, onSuccess: () => { setValue(v => ({ ...v, password: '' })); void qc.invalidateQueries({ queryKey: qk.registryCredentials(org) }); toast(b.saved); onDone() }, onError: (e) => toastError(t, e) })
  return <form className="grid gap-4 border-t border-border-light pt-5 sm:grid-cols-2" onSubmit={e => { e.preventDefault(); save.mutate() }}>
    {(['name', 'server', 'username', 'password'] as const).map(key => <Field key={key} label={b[key]} hint={key === 'password' && credential ? b.passwordHint : undefined}><Input aria-label={b[key]} required={key !== 'password' || !credential} maxLength={key === 'name' ? 64 : key === 'username' ? 256 : key === 'password' ? 16384 : 259} type={key === 'password' ? 'password' : 'text'} autoComplete={key === 'password' ? 'new-password' : 'off'} value={value[key]} onChange={e => setValue(v => ({ ...v, [key]: e.target.value }))} /></Field>)}
    <div className="flex justify-end gap-2 sm:col-span-2"><Button type="button" onClick={onDone}>{t.common.cancel}</Button><Button variant="primary" type="submit" loading={save.isPending}>{t.common.save}</Button></div>
  </form>
}

import * as React from 'react'
import { createFileRoute } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { KeyRound, Plus, Trash2 } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { MachineToken, MachineTokenCreated, MachineTokenRole } from '@/lib/types'
import { errorText, fmtDateTime, relTime, useLang, useT } from '@/i18n'
import { MACHINE_TOKEN_SCOPES, useCIText } from '@/i18n/ci'
import { can, toastError, useOrgRole } from '@/components/shell'
import { CopyButton, ErrorState, Mono } from '@/components/common'
import { ConfirmDialog } from '@/components/confirm'
import { SettingsSkeleton } from '@/components/settings-skeleton'
import { Badge, Chip } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Field, Input } from '@/components/ui/input'
import { Callout, EmptyState, toast } from '@/components/ui/feedback'

export const Route = createFileRoute('/o/$org/settings/machine-tokens')({
  pendingComponent: SettingsSkeleton,
  component: MachineTokensPage,
})

function MachineTokensPage() {
  const { org } = Route.useParams()
  const role = useOrgRole(org)
  const ci = useCIText().tokens
  const t = useT()
  const lang = useLang()
  const qc = useQueryClient()
  const isOwner = can(role, 'owner')

  const tokens = useQuery({
    queryKey: qk.machineTokens(org),
    queryFn: () => api.machineTokens(org),
    enabled: isOwner,
  })
  const projects = useQuery({ ...q.projects(org), enabled: isOwner })

  const [creating, setCreating] = React.useState(false)
  // One-time secret stays strictly in temporary component state, never query cache or storage.
  const [created, setCreated] = React.useState<MachineTokenCreated | null>(null)
  const [revoking, setRevoking] = React.useState<MachineToken | null>(null)

  const revoke = useMutation({
    mutationFn: (tokenId: string) => api.revokeMachineToken(org, tokenId),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: qk.machineTokens(org) })
      toast(ci.revoked)
      setRevoking(null)
    },
    onError: (e) => toastError(t, e),
  })

  if (!isOwner) {
    return <Callout>{ci.ownerOnly}</Callout>
  }
  if (tokens.isPending) return <SettingsSkeleton variant="list" />
  if (tokens.isError) return <ErrorState error={tokens.error} onRetry={() => tokens.refetch()} />

  const list = tokens.data.items
  const now = Date.now()

  return (
    <div className="space-y-5">
      <div className="flex flex-wrap items-center justify-between gap-4">
        <p className="max-w-2xl font-desc text-sm text-description">{ci.description}</p>
        <Button variant="primary" onClick={() => setCreating(true)}>
          <Plus />
          {ci.create}
        </Button>
      </div>

      {list.length === 0 ? (
        <EmptyState
          icon={KeyRound}
          title={ci.empty}
          body={ci.emptyHint}
          action={
            <Button variant="primary" onClick={() => setCreating(true)}>
              <Plus />
              {ci.create}
            </Button>
          }
        />
      ) : (
        <Card>
          <ul className="divide-y divide-border-light">
            {list.map((tok) => {
              const isRevoked = !!tok.revoked_at
              const isExpired = !isRevoked && Date.parse(tok.expires_at) <= now
              return (
                <li key={tok.id} className="flex flex-wrap items-start justify-between gap-4 px-5 py-4">
                  <div className="min-w-0 flex-1 space-y-2">
                    <div className="flex flex-wrap items-center gap-2">
                      <span className="font-medium text-title">{tok.name}</span>
                      <Badge tone={isRevoked ? 'neutral' : isExpired ? 'warn' : 'ok'}>
                        {isRevoked ? ci.statusRevoked : isExpired ? ci.statusExpired : ci.statusActive}
                      </Badge>
                      <Badge tone="outline">{tok.role}</Badge>
                      <Chip>{tok.project_id ? tok.project_name || tok.project_id : ci.orgWide}</Chip>
                      <Mono className="text-xs text-description">bmt_…{tok.token_last4}</Mono>
                    </div>
                    <div className="flex flex-wrap gap-1.5">
                      {tok.scopes.map((sc) => (
                        <Chip key={sc} mono>
                          {sc}
                        </Chip>
                      ))}
                      {tok.allow_cidrs.map((cidr) => (
                        <Chip key={cidr} mono dashed>
                          {cidr}
                        </Chip>
                      ))}
                    </div>
                    <div className="flex flex-wrap gap-x-4 gap-y-1 font-desc text-xs text-description">
                      <span>
                        {ci.expires}: {fmtDateTime(lang, tok.expires_at)}
                      </span>
                      <span>
                        {ci.lastUsed}: {tok.last_used_at ? relTime(lang, tok.last_used_at) : ci.neverUsed}
                      </span>
                      {tok.created_by_email && (
                        <span>
                          {ci.createdBy}: {tok.created_by_email}
                        </span>
                      )}
                    </div>
                  </div>
                  {!isRevoked && (
                    <Button size="sm" variant="ghost" onClick={() => setRevoking(tok)}>
                      <Trash2 />
                      {ci.revoke}
                    </Button>
                  )}
                </li>
              )
            })}
          </ul>
        </Card>
      )}

      {creating && (
        <CreateMachineTokenDialog
          org={org}
          projects={projects.data?.items ?? []}
          onClose={() => setCreating(false)}
          onCreated={(res) => {
            setCreating(false)
            setCreated(res)
            void qc.invalidateQueries({ queryKey: qk.machineTokens(org) })
          }}
        />
      )}

      {created && (
        <Dialog open onOpenChange={(open) => { if (!open) setCreated(null) }}>
          <DialogContent
            title={ci.createdTitle}
            description={created.token.name}
            footer={
              <Button variant="primary" onClick={() => setCreated(null)}>
                {ci.done}
              </Button>
            }
          >
            <div className="space-y-4">
              <Callout tone="warn">
                {ci.createdHint}
              </Callout>
              <Field label={ci.secretLabel}>
                <div className="flex gap-2">
                  <Input className="font-mono text-xs" readOnly value={created.secret} onFocus={(e) => e.target.select()} />
                  <CopyButton value={created.secret} label={ci.copySecret} />
                </div>
              </Field>
              <Field label={ci.cliExample}>
                <div className="flex gap-2">
                  <Input
                    className="font-mono text-xs"
                    readOnly
                    value={`BERTH_TOKEN=${created.secret} berth projects --org ${org}`}
                    onFocus={(e) => e.target.select()}
                  />
                  <CopyButton value={`BERTH_TOKEN=${created.secret} berth projects --org ${org}`} label={ci.copySnippet} />
                </div>
              </Field>
            </div>
          </DialogContent>
        </Dialog>
      )}

      {revoking && (
        <ConfirmDialog
          open
          onOpenChange={(open) => { if (!open) setRevoking(null) }}
          title={ci.revokeTitle}
          body={ci.revokeBody(revoking.name)}
          confirmLabel={ci.revoke}
          danger
          loading={revoke.isPending}
          onConfirm={() => revoke.mutate(revoking.id)}
        />
      )}
    </div>
  )
}

function CreateMachineTokenDialog({
  org,
  projects,
  onClose,
  onCreated,
}: {
  org: string
  projects: { id: string; name: string }[]
  onClose: () => void
  onCreated: (res: MachineTokenCreated) => void
}) {
  const ci = useCIText().tokens
  const t = useT()
  const [name, setName] = React.useState('')
  const [role, setRole] = React.useState<MachineTokenRole>('member')
  const [projectId, setProjectId] = React.useState('')
  const [scopes, setScopes] = React.useState<string[]>(['services:read', 'deploy'])
  const [expiresDays, setExpiresDays] = React.useState('90')
  const [cidrs, setCidrs] = React.useState('')
  const [localErr, setLocalErr] = React.useState('')

  const create = useMutation({
    gcTime: 0,
    mutationFn: () => {
      const parsedCidrs = cidrs
        .split(/[\s,]+/)
        .map((s) => s.trim())
        .filter(Boolean)
      return api.createMachineToken(org, {
        name: name.trim(),
        project_id: projectId || undefined,
        role,
        scopes,
        allow_cidrs: parsedCidrs.length > 0 ? parsedCidrs : undefined,
        expires_in_days: Math.max(1, Math.min(365, Number(expiresDays) || 90)),
      })
    },
    onSuccess: (res) => onCreated(res),
  })

  const toggleScope = (sc: string) => {
    setLocalErr('')
    setScopes((prev) => (prev.includes(sc) ? prev.filter((x) => x !== sc) : [...prev, sc]))
  }

  const submit = (e: React.FormEvent) => {
    e.preventDefault()
    if (scopes.length === 0) {
      setLocalErr(ci.needScope)
      return
    }
    create.mutate()
  }

  return (
    <Dialog open onOpenChange={(open) => { if (!open && !create.isPending) onClose() }}>
      <DialogContent
        title={ci.create}
        dismissible={!create.isPending}
        className="sm:max-w-lg"
        footer={
          <>
            <Button disabled={create.isPending} onClick={onClose}>
              {t.common.cancel}
            </Button>
            <Button type="submit" form="create-machine-token-form" variant="primary" loading={create.isPending} disabled={!name.trim()}>
              {ci.create}
            </Button>
          </>
        }
      >
        <form id="create-machine-token-form" className="space-y-4" onSubmit={submit}>
          <Field label={ci.name} htmlFor="mt-name">
            <Input id="mt-name" required maxLength={64} placeholder={ci.namePlaceholder} value={name} onChange={(e) => setName(e.target.value)} />
          </Field>
          <div className="grid gap-4 sm:grid-cols-2">
            <Field label={ci.role} htmlFor="mt-role">
              <select
                id="mt-role"
                className="h-9 w-full rounded-md border border-border-light bg-surface-medium px-3 text-sm"
                value={role}
                onChange={(e) => setRole(e.target.value as MachineTokenRole)}
              >
                <option value="member">{ci.roleMember}</option>
                <option value="viewer">{ci.roleViewer}</option>
              </select>
            </Field>
            <Field label={ci.expiresInDays} htmlFor="mt-days" hint={ci.expiresHint}>
              <Input id="mt-days" type="number" min={1} max={365} required value={expiresDays} onChange={(e) => setExpiresDays(e.target.value)} />
            </Field>
          </div>
          <Field label={ci.project} htmlFor="mt-proj">
            <select
              id="mt-proj"
              className="h-9 w-full rounded-md border border-border-light bg-surface-medium px-3 text-sm"
              value={projectId}
              onChange={(e) => setProjectId(e.target.value)}
            >
              <option value="">{ci.allProjects}</option>
              {projects.map((p) => (
                <option key={p.id} value={p.id}>
                  {p.name}
                </option>
              ))}
            </select>
          </Field>
          <Field label={ci.scopes} hint={ci.scopesHint}>
            <div className="grid grid-cols-2 gap-2 rounded-lg border border-border-light bg-fill-weak p-3">
              {MACHINE_TOKEN_SCOPES.map((sc) => (
                <label key={sc} className="flex items-center gap-2 font-mono text-xs text-body">
                  <input type="checkbox" checked={scopes.includes(sc)} onChange={() => toggleScope(sc)} />
                  <span>{sc}</span>
                </label>
              ))}
            </div>
          </Field>
          <Field label={ci.allowCidrs} htmlFor="mt-cidrs" hint={ci.allowCidrsHint}>
            <Input
              id="mt-cidrs"
              className="font-mono text-xs"
              placeholder={ci.allowCidrsPlaceholder}
              value={cidrs}
              onChange={(e) => setCidrs(e.target.value)}
            />
          </Field>
          {localErr && <Callout tone="danger">{localErr}</Callout>}
          {create.error && <Callout tone="danger">{errorText(t, create.error)}</Callout>}
        </form>
      </DialogContent>
    </Dialog>
  )
}

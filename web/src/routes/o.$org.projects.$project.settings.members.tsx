import * as React from 'react'
import { createFileRoute } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Plus, Trash2, Users } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { normalizeRole, type ProjectMember, type ProjectRole } from '@/lib/types'
import { useT } from '@/i18n'
import { toastError } from '@/components/toast-error'
import { canAdminProject, useEffectiveProjectRole, useOrgRole } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { ErrorState } from '@/components/common'
import { ConfirmDialog } from '@/components/confirm'
import { SettingsSkeleton } from '@/components/settings-skeleton'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardHeader } from '@/components/ui/card'
import { Callout, EmptyState, toast } from '@/components/ui/feedback'
import { Field, Input, NativeSelect } from '@/components/ui/input'

export const Route = createFileRoute('/o/$org/projects/$project/settings/members')({
  ...pageDefaults,
  component: ProjectMembersSettings,
})

const PROJECT_ROLES: ProjectRole[] = ['admin', 'eng', 'qa', 'viewer']

function ProjectMembersSettings() {
  const t = useT()
  const { org, project } = Route.useParams()
  const qc = useQueryClient()
  const orgRole = useOrgRole(org)
  const effectiveRole = useEffectiveProjectRole(org, project)
  const canManage = canAdminProject(orgRole, effectiveRole)
  const isOwner = normalizeRole(orgRole) === 'owner'
  const membersQ = useQuery({ ...q.projectMembers(org, project), enabled: canManage })
  const orgMembersQ = useQuery({ ...q.members(org), enabled: isOwner })
  const [email, setEmail] = React.useState('')
  const [selectedUser, setSelectedUser] = React.useState('')
  const [newRole, setNewRole] = React.useState<ProjectRole>('eng')
  const [removing, setRemoving] = React.useState<ProjectMember | null>(null)
  const key = qk.projectMembers(org, project)

  const upsert = useMutation({
    mutationFn: (body: { user_id?: string; email?: string; role: ProjectRole }) => api.setProjectMember(org, project, body),
    onSuccess: () => {
      toast(t.members.projectMemberSaved)
      setEmail('')
      setSelectedUser('')
      void qc.invalidateQueries({ queryKey: key })
      void qc.invalidateQueries({ queryKey: qk.members(org) })
      void qc.invalidateQueries({ queryKey: qk.me })
    },
    onError: (e) => toastError(t, e),
  })
  const updateRole = useMutation({
    mutationFn: ({ user, role }: { user: string; role: ProjectRole }) => api.updateProjectMember(org, project, user, role),
    onSuccess: () => {
      toast(t.members.projectMemberSaved)
      void qc.invalidateQueries({ queryKey: key })
      void qc.invalidateQueries({ queryKey: qk.members(org) })
      void qc.invalidateQueries({ queryKey: qk.me })
    },
    onError: (e) => toastError(t, e),
  })
  const remove = useMutation({
    mutationFn: (m: ProjectMember) => api.removeProjectMember(org, project, m.user.id),
    onSuccess: () => {
      toast(t.members.projectMemberRemoved)
      void qc.invalidateQueries({ queryKey: key })
      void qc.invalidateQueries({ queryKey: qk.members(org) })
      void qc.invalidateQueries({ queryKey: qk.me })
    },
    onError: (e) => toastError(t, e),
    onSettled: () => setRemoving(null),
  })

  if (!canManage) {
    return <Callout>{t.members.projectAdminOnly}</Callout>
  }
  if (membersQ.isPending) return <SettingsSkeleton variant="list" />
  if (membersQ.isError) return <ErrorState error={membersQ.error} onRetry={() => void membersQ.refetch()} />

  const items = membersQ.data.items
  const orgCandidates = (orgMembersQ.data?.items ?? []).filter((m) => normalizeRole(m.role) !== 'owner')

  const submitAdd = (e: React.FormEvent) => {
    e.preventDefault()
    if (selectedUser) {
      upsert.mutate({ user_id: selectedUser, role: newRole })
    } else if (email.trim()) {
      upsert.mutate({ email: email.trim(), role: newRole })
    }
  }

  return (
    <>
      <Card>
        <CardHeader title={t.members.addProjectMember} />
        <CardBody>
          <form className="flex flex-col gap-4 sm:flex-row sm:items-end" onSubmit={submitAdd}>
            {isOwner && orgCandidates.length > 0 ? (
              <Field label={t.members.memberEmailOrUser} htmlFor="pm-user" className="min-w-0 flex-1">
                <NativeSelect id="pm-user" value={selectedUser} onChange={(e) => setSelectedUser(e.target.value)}>
                  <option value="">—</option>
                  {orgCandidates.map((m) => (
                    <option key={m.user.id} value={m.user.id}>
                      {m.user.name} ({m.user.email}) · {t.roles[normalizeRole(m.role)]}
                    </option>
                  ))}
                </NativeSelect>
              </Field>
            ) : (
              <Field label={t.members.email} htmlFor="pm-email" className="min-w-0 flex-1">
                <Input id="pm-email" type="email" value={email} onChange={(e) => setEmail(e.target.value)} placeholder="member@example.com" />
              </Field>
            )}
            <Field label={t.members.projectRoleLabel} htmlFor="pm-role" className="sm:w-44">
              <NativeSelect id="pm-role" value={newRole} onChange={(e) => setNewRole(e.target.value as ProjectRole)}>
                {PROJECT_ROLES.map((r) => (
                  <option key={r} value={r}>
                    {t.roles[r]}
                  </option>
                ))}
              </NativeSelect>
            </Field>
            <Button type="submit" variant="primary" size="lg" loading={upsert.isPending} disabled={!selectedUser && !email.trim()}>
              <Plus />
              {t.common.save}
            </Button>
          </form>
        </CardBody>
      </Card>

      <Card>
        {items.length === 0 ? (
          <EmptyState icon={Users} title={t.members.projectMembersEmpty} />
        ) : (
          <ul className="divide-y divide-border-light border-t border-border-light" data-testid="project-members-list">
            {items.map((m) => (
              <li key={m.user.id} className="flex flex-wrap items-center justify-between gap-4 py-3.5">
                <div className="min-w-0 flex-1">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="font-medium text-title">{m.user.name}</span>
                    <Badge tone="neutral">
                      {t.members.orgRoleLabel}: {t.roles[normalizeRole(m.org_role)]}
                    </Badge>
                    {m.access_scope === 'selected_projects' && <Badge tone="outline">{t.members.selectedProjects}</Badge>}
                  </div>
                  <div className="mt-0.5 truncate font-mono text-xs text-description">{m.user.email}</div>
                </div>
                <div className="flex shrink-0 items-center gap-2">
                  <NativeSelect
                    inputSize="sm"
                    aria-label={t.members.projectRoleLabel}
                    value={m.role}
                    disabled={updateRole.isPending}
                    onChange={(e) => updateRole.mutate({ user: m.user.id, role: e.target.value as ProjectRole })}
                    className="w-36"
                  >
                    {PROJECT_ROLES.map((r) => (
                      <option key={r} value={r}>
                        {t.roles[r]}
                      </option>
                    ))}
                  </NativeSelect>
                  <Button size="icon-sm" variant="danger-ghost" aria-label={t.common.remove} onClick={() => setRemoving(m)}>
                    <Trash2 />
                  </Button>
                </div>
              </li>
            ))}
          </ul>
        )}
      </Card>

      <div className="grid gap-2 sm:grid-cols-4 sm:gap-3">
        {PROJECT_ROLES.map((r) => (
          <div key={r} className="py-3">
            <div className="text-sm font-medium text-title">{t.roles[r]}</div>
            <div className="mt-0.5 font-desc text-xs text-description">{t.roleHints[r]}</div>
          </div>
        ))}
      </div>

      <ConfirmDialog
        open={!!removing}
        onOpenChange={(o) => !o && setRemoving(null)}
        title={t.common.remove}
        body={removing ? t.members.removeConfirm(removing.user.name) : ''}
        danger
        confirmLabel={t.common.remove}
        loading={remove.isPending}
        onConfirm={() => removing && remove.mutate(removing)}
      />
    </>
  )
}

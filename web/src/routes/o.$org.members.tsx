import * as React from 'react'
import { Invitations } from '@/components/invitations'
import { createFileRoute } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient, useSuspenseQuery } from '@tanstack/react-query'
import { SlidersHorizontal, Trash2 } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { normalizeRole, type AccessScope, type List, type Member, type ProjectGrant, type ProjectRole, type Role, type StandardRole } from '@/lib/types'
import { useT } from '@/i18n'
import { toastError } from '@/components/toast-error'
import { can, useMe, useOrgRole } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { PageHeader } from '@/components/common'
import { ConfirmDialog } from '@/components/confirm'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { DataTable, columnHelper } from '@/components/ui/data-table'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Checkbox, NativeSelect } from '@/components/ui/input'
import { Callout, toast } from '@/components/ui/feedback'

export const Route = createFileRoute('/o/$org/members')({
  loader: ({ context, params }) => context.queryClient.ensureQueryData(q.members(params.org)),
  ...pageDefaults,
  component: MembersPage,
})

const ROLES: StandardRole[] = ['owner', 'eng', 'qa', 'viewer']
const PROJECT_ROLES: ProjectRole[] = ['admin', 'eng', 'qa', 'viewer']
const col = columnHelper<Member>()

function MembersPage() {
  const t = useT()
  const { org } = Route.useParams()
  const me = useMe()
  const role = useOrgRole(org)
  const isOwner = can(role, 'owner')
  const qc = useQueryClient()
  const { data } = useSuspenseQuery(q.members(org))
  const projectsQ = useQuery({ ...q.projects(org), enabled: isOwner })
  const [removing, setRemoving] = React.useState<Member | null>(null)
  const [editingGrants, setEditingGrants] = React.useState<Member | null>(null)
  const key = qk.members(org)

  // Optimistic role/scope change; reverts and explains if the server says no (e.g. last owner).
  const patchMember = useMutation({
    mutationFn: ({ user, role, access_scope, project_grants }: { user: string; role?: Role; access_scope?: AccessScope; project_grants?: ProjectGrant[] }) =>
      api.updateMember(org, user, { role, access_scope, project_grants }),
    onMutate: async ({ user, role, access_scope, project_grants }) => {
      await qc.cancelQueries({ queryKey: key })
      const prev = qc.getQueryData<List<Member>>(key)
      qc.setQueryData<List<Member>>(key, (old) =>
        old
          ? {
              ...old,
              items: old.items.map((m) =>
                m.user.id === user
                  ? {
                      ...m,
                      ...(role ? { role } : {}),
                      ...(access_scope ? { access_scope } : {}),
                      ...(project_grants ? { project_grants } : {}),
                    }
                  : m,
              ),
            }
          : old,
      )
      return { prev }
    },
    onError: (e, _v, ctx) => {
      if (ctx?.prev) qc.setQueryData(key, ctx.prev)
      toastError(t, e)
    },
    onSettled: () => {
      void qc.invalidateQueries({ queryKey: key })
      void qc.invalidateQueries({ queryKey: qk.me })
    },
  })
  const remove = useMutation({
    mutationFn: (m: Member) => api.removeMember(org, m.user.id),
    onSuccess: () => void qc.invalidateQueries({ queryKey: key }),
    onError: (e) => toastError(t, e),
    onSettled: () => setRemoving(null),
  })

  const owners = data.items.filter((m) => normalizeRole(m.role) === 'owner').length
  const projectNames = React.useMemo(() => {
    const map = new Map<string, string>()
    for (const p of projectsQ.data?.items ?? []) map.set(p.id, p.name)
    return map
  }, [projectsQ.data])

  const columns = React.useMemo(
    () => [
      col.display({
        id: 'name',
        header: t.members.columns.name,
        cell: (c) => {
          const m = c.row.original
          return (
            <div className="flex min-w-0 items-center gap-3">
              <span
                className="hidden size-9 shrink-0 sm:grid place-items-center rounded-full bg-surface font-sans text-sm font-medium text-title shadow-[var(--shadow-default),0_0_0_1px_var(--border-light)]"
                aria-hidden
              >
                {m.user.name.slice(0, 1).toUpperCase()}
              </span>
              <div className="min-w-0">
                <div className="flex items-center gap-2">
                  <span className="truncate font-sans font-medium text-title">{m.user.name}</span>
                  {m.user.id === me.user.id && <Badge tone="neutral">{t.members.you}</Badge>}
                </div>
                <div className="truncate font-mono text-xs text-description">{m.user.email}</div>
              </div>
            </div>
          )
        },
      }),
      col.accessor('role', {
        header: t.members.columns.role,
        cell: (c) => {
          const m = c.row.original
          const norm = normalizeRole(m.role)
          const lastOwner = norm === 'owner' && owners <= 1
          if (!isOwner) return <Badge tone={norm === 'owner' ? 'accent' : 'outline'}>{t.roles[norm]}</Badge>
          return (
            <NativeSelect
              value={norm}
              aria-label={t.members.role}
              title={lastOwner ? t.members.lastOwner : t.roleHints[norm]}
              disabled={lastOwner}
              onChange={(e) => {
                const nextRole = e.target.value as StandardRole
                patchMember.mutate({
                  user: m.user.id,
                  role: nextRole,
                  ...(nextRole === 'owner' ? { access_scope: 'all_projects' } : {}),
                })
              }}
              inputSize="sm"
              className="w-32 sm:w-36"
            >
              {ROLES.map((r) => (
                <option key={r} value={r}>
                  {t.roles[r]}
                </option>
              ))}
            </NativeSelect>
          )
        },
      }),
      col.display({
        id: 'scope',
        header: t.members.columns.scope,
        cell: (c) => {
          const m = c.row.original
          const norm = normalizeRole(m.role)
          const scope: AccessScope = norm === 'owner' ? 'all_projects' : (m.access_scope ?? 'all_projects')
          const grants = m.project_grants ?? []
          if (!isOwner || norm === 'owner') {
            return (
              <Badge tone={scope === 'selected_projects' ? 'outline' : 'neutral'}>
                {scope === 'selected_projects' ? t.members.selectedProjects : t.members.allProjects}
              </Badge>
            )
          }
          return (
            <div className="flex flex-wrap items-center gap-1.5">
              <NativeSelect
                value={scope}
                aria-label={t.members.accessScope}
                inputSize="sm"
                className="w-36"
                onChange={(e) => {
                  const nextScope = e.target.value as AccessScope
                  if (nextScope === 'selected_projects') {
                    setEditingGrants({ ...m, access_scope: 'selected_projects' })
                  } else {
                    patchMember.mutate({ user: m.user.id, access_scope: 'all_projects' })
                  }
                }}
              >
                <option value="all_projects">{t.members.allProjects}</option>
                <option value="selected_projects">{t.members.selectedProjects}</option>
              </NativeSelect>
              {scope === 'selected_projects' && (
                <Button size="sm" variant="ghost" onClick={() => setEditingGrants(m)}>
                  <SlidersHorizontal />
                  {grants.length > 0
                    ? grants
                        .slice(0, 2)
                        .map((g) => `${projectNames.get(g.project_id) ?? g.project_id}:${t.roles[g.role]}`)
                        .join(', ') + (grants.length > 2 ? ` +${grants.length - 2}` : '')
                    : t.members.projectGrants}
                </Button>
              )}
            </div>
          )
        },
      }),
      col.display({
        id: 'actions',
        header: '',
        cell: (c) => {
          const m = c.row.original
          if (!isOwner || (normalizeRole(m.role) === 'owner' && owners <= 1)) return null
          return (
            <Button size="icon-sm" variant="danger-ghost" aria-label={`${t.common.remove} ${m.user.name}`} onClick={() => setRemoving(m)}>
              <Trash2 />
            </Button>
          )
        },
      }),
    ],
    [t, me.user.id, isOwner, owners, patchMember, projectNames],
  )

  return (
    <>
      <PageHeader title={t.members.title} description={t.members.subtitle} />
      {!isOwner && <Callout>{t.members.ownerOnly}</Callout>}
      <Card>
        <DataTable columns={columns} data={data.items} getRowId={(m) => m.user.id} meta={{ actions: { className: 'w-0' } }} />
      </Card>
      <div className="grid gap-3 rounded-lg bg-fill-weak px-4 py-3 sm:grid-cols-2 lg:grid-cols-4">
        {ROLES.map((r) => (
          <div key={r} className="min-w-0">
            <div className="text-sm font-medium text-title">{t.roles[r]}</div>
            <div className="mt-0.5 font-desc text-xs text-description">{t.roleHints[r]}</div>
          </div>
        ))}
      </div>
      {isOwner && <Invitations org={org} />}
      {editingGrants && (
        <ProjectGrantsDialog
          org={org}
          member={editingGrants}
          onClose={() => setEditingGrants(null)}
          onSave={async (grants) => {
            await patchMember.mutateAsync({
              user: editingGrants.user.id,
              access_scope: 'selected_projects',
              project_grants: grants,
            })
            toast(t.members.projectMemberSaved)
            setEditingGrants(null)
          }}
        />
      )}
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

function ProjectGrantsDialog({
  org,
  member,
  onClose,
  onSave,
}: {
  org: string
  member: Member
  onClose: () => void
  onSave: (grants: ProjectGrant[]) => Promise<void>
}) {
  const t = useT()
  const projects = useQuery(q.projects(org))
  const defaultRole: ProjectRole = normalizeRole(member.role) === 'qa' ? 'qa' : normalizeRole(member.role) === 'viewer' ? 'viewer' : 'eng'
  const [selected, setSelected] = React.useState<Record<string, ProjectRole>>(() => {
    const out: Record<string, ProjectRole> = {}
    for (const g of member.project_grants ?? []) out[g.project_id] = g.role
    return out
  })
  const [saving, setSaving] = React.useState(false)

  const submit = async () => {
    setSaving(true)
    try {
      const grants: ProjectGrant[] = Object.entries(selected).map(([project_id, role]) => ({ project_id, role }))
      await onSave(grants)
    } finally {
      setSaving(false)
    }
  }

  return (
    <Dialog open onOpenChange={(o) => !o && !saving && onClose()}>
      <DialogContent
        title={`${t.members.projectGrants} · ${member.user.name}`}
        description={t.members.scopeHint}
        footer={
          <>
            <Button onClick={onClose} disabled={saving}>
              {t.common.cancel}
            </Button>
            <Button variant="primary" loading={saving} onClick={() => void submit()}>
              {t.common.save}
            </Button>
          </>
        }
      >
        <div className="max-h-72 divide-y divide-border-light overflow-auto rounded-lg bg-fill-weak px-3">
          {(projects.data?.items ?? []).length === 0 ? (
            <p className="py-3 font-desc text-sm text-description">{t.members.noGrants}</p>
          ) : (
            (projects.data?.items ?? []).map((p) => {
              const role = selected[p.id]
              const checked = !!role
              return (
                <div key={p.id} className="flex min-h-11 items-center justify-between gap-3 py-2">
                  <label className="flex min-w-0 flex-1 cursor-pointer items-center gap-2.5 text-sm text-title">
                    <Checkbox
                      checked={checked}
                      onChange={(e) =>
                        setSelected((cur) => {
                          const next = { ...cur }
                          if (e.target.checked) next[p.id] = defaultRole
                          else delete next[p.id]
                          return next
                        })
                      }
                    />
                    <span className="truncate font-medium">{p.name}</span>
                  </label>
                  {checked && (
                    <NativeSelect
                      inputSize="sm"
                      value={role}
                      aria-label={t.members.projectRoleLabel}
                      onChange={(e) => setSelected((cur) => ({ ...cur, [p.id]: e.target.value as ProjectRole }))}
                      className="w-36"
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
      </DialogContent>
    </Dialog>
  )
}

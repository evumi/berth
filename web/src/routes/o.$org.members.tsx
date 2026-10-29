import * as React from 'react'
import { Invitations } from '@/components/invitations'
import { createFileRoute } from '@tanstack/react-router'
import { useMutation, useQueryClient, useSuspenseQuery } from '@tanstack/react-query'
import { Trash2 } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { List, Member, Role } from '@/lib/types'
import { useT } from '@/i18n'
import { can, toastError, useMe, useOrgRole } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { PageHeader } from '@/components/common'
import { ConfirmDialog } from '@/components/confirm'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { DataTable, columnHelper } from '@/components/ui/data-table'
import { NativeSelect } from '@/components/ui/input'
import { Callout } from '@/components/ui/feedback'

export const Route = createFileRoute('/o/$org/members')({
  loader: ({ context, params }) => context.queryClient.ensureQueryData(q.members(params.org)),
  ...pageDefaults,
  component: MembersPage,
})

const ROLES: Role[] = ['owner', 'member', 'viewer']
const col = columnHelper<Member>()

function MembersPage() {
  const t = useT()
  const { org } = Route.useParams()
  const me = useMe()
  const role = useOrgRole(org)
  const isOwner = can(role, 'owner')
  const qc = useQueryClient()
  const { data } = useSuspenseQuery(q.members(org))
  const [removing, setRemoving] = React.useState<Member | null>(null)
  const key = qk.members(org)

  // Optimistic role change; reverts and explains if the server says no (e.g. last owner).
  const setRole = useMutation({
    mutationFn: ({ user, role }: { user: string; role: Role }) => api.updateMember(org, user, role),
    onMutate: async ({ user, role }) => {
      await qc.cancelQueries({ queryKey: key })
      const prev = qc.getQueryData<List<Member>>(key)
      qc.setQueryData<List<Member>>(key, (old) =>
        old ? { ...old, items: old.items.map((m) => (m.user.id === user ? { ...m, role } : m)) } : old,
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

  const owners = data.items.filter((m) => m.role === 'owner').length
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
          const lastOwner = m.role === 'owner' && owners <= 1
          if (!isOwner) return <Badge tone={m.role === 'owner' ? 'accent' : 'outline'}>{t.roles[m.role]}</Badge>
          return (
            <NativeSelect
              value={m.role}
              aria-label={t.members.role}
              title={lastOwner ? t.members.lastOwner : t.roleHints[m.role]}
              disabled={lastOwner}
              onChange={(e) => setRole.mutate({ user: m.user.id, role: e.target.value as Role })}
              inputSize="sm"
              className="w-[6.5rem] sm:w-32"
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
        id: 'actions',
        header: '',
        cell: (c) => {
          const m = c.row.original
          if (!isOwner || (m.role === 'owner' && owners <= 1)) return null
          return (
            <Button size="icon-sm" variant="danger-ghost" aria-label={t.common.remove} onClick={() => setRemoving(m)}>
              <Trash2 />
            </Button>
          )
        },
      }),
    ],
    [t, me.user.id, isOwner, owners, setRole],
  )

  return (
    <>
      <PageHeader
        title={t.members.title}
        description={t.members.subtitle}

      />
      {!isOwner && <Callout>{t.members.ownerOnly}</Callout>}
      <Card>
        <DataTable columns={columns} data={data.items} getRowId={(m) => m.user.id} meta={{ actions: { className: 'w-0' } }} />
      </Card>
      <div className="grid gap-2 sm:grid-cols-3 sm:gap-3">
        {ROLES.map((r) => (
          <div key={r} className="py-3">
            <div className="text-sm font-medium text-title">{t.roles[r]}</div>
            <div className="mt-0.5 font-desc text-xs text-description">{t.roleHints[r]}</div>
          </div>
        ))}
      </div>
      {isOwner && <Invitations org={org} />}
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

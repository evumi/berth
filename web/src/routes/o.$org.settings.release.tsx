import { createFileRoute } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { emptyPolicy } from '@/lib/release'
import { useT } from '@/i18n'
import { useReleaseText } from '@/i18n/release'
import { toastError } from '@/components/toast-error'
import { can, useOrgRole } from '@/components/shell'
import { ErrorState } from '@/components/common'
import { FrozenStatus, ReleaseControls } from '@/components/release-policy'
import { RELEASE_SECTIONS, type ReleaseSection } from '@/lib/release'
import { SettingsSkeleton } from '@/components/settings-skeleton'
import { toast } from '@/components/ui/feedback'

export const Route = createFileRoute('/o/$org/settings/release')({
  validateSearch: (s: Record<string, unknown>): { section?: ReleaseSection } => (RELEASE_SECTIONS.includes(s.section as ReleaseSection) && s.section !== 'rules' ? { section: s.section as ReleaseSection } : {}),
  component: OrgReleaseSettings,
})

const FRESH = emptyPolicy()

function OrgReleaseSettings() {
  const t = useT()
  const r = useReleaseText()
  const { org } = Route.useParams()
  const section = Route.useSearch().section ?? 'rules'
  const navigate = Route.useNavigate()
  const owner = can(useOrgRole(org), 'owner')
  const qc = useQueryClient()
  const key = qk.orgReleasePolicy(org)
  const view = useQuery(q.orgReleasePolicy(org))
  const save = useMutation({
    mutationFn: (p: Parameters<typeof api.putOrgReleasePolicy>[1]) => api.putOrgReleasePolicy(org, p),
    onSuccess: (v) => {
      qc.setQueryData(key, v)
      void qc.invalidateQueries({ queryKey: ['org', org, 'project'] })
      toast(r.policy.saved)
    },
    onError: (e) => toastError(t, e),
  })
  const remove = useMutation({
    mutationFn: () => api.deleteOrgReleasePolicy(org),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: key })
      void qc.invalidateQueries({ queryKey: ['org', org, 'project'] })
      toast(r.policy.orgRemoved)
    },
    onError: (e) => toastError(t, e),
  })
  if (view.isPending) return <SettingsSkeleton tabs titled={false} />
  if (view.isError) return <ErrorState error={view.error} onRetry={() => void view.refetch()} />
  const v = view.data
  return (
    <>
      <FrozenStatus frozen={v.frozen} />
      <ReleaseControls
        key={v.policy?.updated_at ?? 'none'}
        org={org}
        section={section}
        onSection={(s) => void navigate({ search: s === 'rules' ? {} : { section: s }, replace: true })}
        value={v.policy}
        initial={FRESH}
        canEdit={owner}
        saving={save.isPending}
        removing={remove.isPending}
        onSave={(p) => save.mutate(p)}
        onRemove={() => remove.mutate()}
        removeLabel={r.policy.removeOrg}
        source={r.policy.orgSource}
      />
    </>
  )
}

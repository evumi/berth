import { createFileRoute } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { emptyPolicy } from '@/lib/release'
import { useT } from '@/i18n'
import { useReleaseText } from '@/i18n/release'
import { toastError } from '@/components/toast-error'
import { canAdminProject, useEffectiveProjectRole, useOrgRole } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { ErrorState } from '@/components/common'
import { FrozenStatus, ReleaseControls } from '@/components/release-policy'
import { RELEASE_SECTIONS, type ReleaseSection } from '@/lib/release'
import { SettingsSkeleton } from '@/components/settings-skeleton'
import { toast } from '@/components/ui/feedback'

export const Route = createFileRoute('/o/$org/projects/$project/settings/release')({
  ...pageDefaults,
  validateSearch: (s: Record<string, unknown>): { section?: ReleaseSection } => (RELEASE_SECTIONS.includes(s.section as ReleaseSection) && s.section !== 'rules' ? { section: s.section as ReleaseSection } : {}),
  component: ReleaseSettings,
})

const FRESH = emptyPolicy()

function ReleaseSettings() {
  const t = useT()
  const r = useReleaseText()
  const { org, project } = Route.useParams()
  const section = Route.useSearch().section ?? 'rules'
  const navigate = Route.useNavigate()
  const canEdit = canAdminProject(useOrgRole(org), useEffectiveProjectRole(org, project))
  const qc = useQueryClient()
  const key = qk.projectReleasePolicy(org, project)
  const view = useQuery(q.projectReleasePolicy(org, project))
  const save = useMutation({
    mutationFn: (p: Parameters<typeof api.putProjectReleasePolicy>[2]) => api.putProjectReleasePolicy(org, project, p),
    onSuccess: (v) => {
      qc.setQueryData(key, v)
      toast(r.policy.saved)
    },
    onError: (e) => toastError(t, e),
  })
  const remove = useMutation({
    mutationFn: () => api.deleteProjectReleasePolicy(org, project),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: key })
      toast(r.policy.removed)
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
        // Remount when the saved policy changes, so the draft starts from it.
        key={`${v.source}:${v.policy?.updated_at ?? ''}`}
        org={org}
        project={project}
        section={section}
        onSection={(s) => void navigate({ search: s === 'rules' ? {} : { section: s }, replace: true })}
        value={v.policy}
        initial={v.effective ?? FRESH}
        canEdit={canEdit}
        saving={save.isPending}
        removing={remove.isPending}
        onSave={(p) => save.mutate(p)}
        onRemove={() => remove.mutate()}
        removeLabel={r.policy.useOrg}
        source={r.policy.source[v.source]}
      />
    </>
  )
}

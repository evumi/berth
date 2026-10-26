import * as React from 'react'
import { createFileRoute, useNavigate } from '@tanstack/react-router'
import { useMutation, useQueryClient, useSuspenseQuery } from '@tanstack/react-query'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { cn } from '@/lib/utils'
import { useT } from '@/i18n'
import { can, toastError, useOrgRole } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { ProjectDeleteImpact } from '@/components/delete-impact'
import { SEC_BODY, SEC_FOOT, SEC_HEAD } from '@/components/project-settings'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardFooter, CardHeader } from '@/components/ui/card'
import { Input } from '@/components/ui/input'

export const Route = createFileRoute('/o/$org/projects/$project/settings/advanced')({
  ...pageDefaults,
  component: DangerZone,
})

function DangerZone() {
  const t = useT()
  const { org, project: projectId } = Route.useParams()
  const qc = useQueryClient()
  const navigate = useNavigate()
  const isOwner = can(useOrgRole(org), 'owner')
  const { data: project } = useSuspenseQuery(q.project(org, projectId))
  const [confirm, setConfirm] = React.useState('')
  const del = useMutation({
    mutationFn: () => api.deleteProject(org, projectId),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: qk.projects(org) })
      qc.removeQueries({ queryKey: qk.project(org, projectId) })
      navigate({ to: '/o/$org', params: { org } })
    },
    onError: (e) => toastError(t, e),
  })
  return (
    <Card className="border-danger-border">
      <CardHeader className={SEC_HEAD} title={t.project.deleteProject} description={t.project.deleteProjectHint} />
      <CardBody className={SEC_BODY}>
        <ProjectDeleteImpact org={org} project={projectId} />
        {isOwner && (
          <form
            className="mt-4 flex flex-col gap-2 sm:max-w-md"
            onSubmit={(e) => {
              e.preventDefault()
              if (confirm === project.name) del.mutate()
            }}
          >
            <label htmlFor="p-delete-confirm" className="font-desc text-sm text-subtitle">
              {t.common.typeToConfirm(project.name)}
            </label>
            <Input id="p-delete-confirm" autoComplete="off" spellCheck={false} value={confirm} onChange={(e) => setConfirm(e.target.value)} placeholder={project.name} />
          </form>
        )}
      </CardBody>
      <CardFooter className={cn(SEC_FOOT, 'border-danger-border')}>
        <span className="min-w-0 font-desc text-sm text-description">{isOwner ? t.deleteImpact.offline : t.projectSettings.deleteOwnerOnly}</span>
        {isOwner && (
          <Button variant="danger" size="sm" className="shrink-0" disabled={confirm !== project.name} loading={del.isPending} onClick={() => del.mutate()}>
            {t.project.deleteProject}
          </Button>
        )}
      </CardFooter>
    </Card>
  )
}

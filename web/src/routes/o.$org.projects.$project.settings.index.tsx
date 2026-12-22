import * as React from 'react'
import { createFileRoute } from '@tanstack/react-router'
import { useMutation, useQueryClient, useSuspenseQuery } from '@tanstack/react-query'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { useT } from '@/i18n'
import { useDemoText } from '@/i18n/demo'
import { toastError } from '@/components/toast-error'
import { canEditArchitecture, useEffectiveProjectRole, useMe } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { CopyButton } from '@/components/common'
import { ProjectExport } from '@/components/project-export'
import { SEC_BODY, SEC_FOOT, SEC_HEAD } from '@/components/project-settings'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardFooter, CardHeader } from '@/components/ui/card'
import { Field, Input } from '@/components/ui/input'
import { Callout, toast } from '@/components/ui/feedback'
import { Switch } from '@/components/ui/menu'

export const Route = createFileRoute('/o/$org/projects/$project/settings/')({
  ...pageDefaults,
  component: GeneralSettings,
})

function GeneralSettings() {
  const t = useT()
  const d = useDemoText()
  const { org, project: projectId } = Route.useParams()
  const qc = useQueryClient()
  const me = useMe()
  const canWrite = canEditArchitecture(useEffectiveProjectRole(org, projectId))
  const { data: project } = useSuspenseQuery(q.project(org, projectId))
  const [name, setName] = React.useState(project.name)
  // Follow the stored name while it is not being edited (another tab, a refetch).
  const [base, setBase] = React.useState(project.name)
  if (base !== project.name) {
    if (name === base) setName(project.name)
    setBase(project.name)
  }
  const dirty = name.trim() !== project.name
  const save = useMutation({
    mutationFn: () => api.updateProject(org, projectId, { name: name.trim() }),
    onSuccess: (p) => {
      qc.setQueryData(qk.project(org, projectId), p)
      void qc.invalidateQueries({ queryKey: qk.projects(org) })
      setName(p.name)
      toast(t.orgSettings.saveOk)
    },
    onError: (e) => toastError(t, e),
  })
  const toggleDemoProtect = useMutation({
    mutationFn: (demo_protected: boolean) => api.updateProject(org, projectId, { demo_protected }),
    onSuccess: (p) => {
      qc.setQueryData(qk.project(org, projectId), p)
      void qc.invalidateQueries({ queryKey: qk.projects(org) })
      void qc.invalidateQueries({ queryKey: qk.platformDemo })
      toast(d.protectSaved(!!p.demo_protected))
    },
    onError: (e) => toastError(t, e),
  })
  return (
    <>
      {!canWrite && <Callout>{t.common.readonlyHint}</Callout>}
      <form
        onSubmit={(e) => {
          e.preventDefault()
          if (dirty && name.trim()) save.mutate()
        }}
      >
        <Card>
          <CardHeader className={SEC_HEAD} title={t.projects.name} description={t.projectSettings.nameHint} />
          <CardBody className={SEC_BODY}>
            <Field error={!name.trim() ? t.errors.invalid : undefined}>
              <Input aria-label={t.projects.name} value={name} disabled={!canWrite} onChange={(e) => setName(e.target.value)} className="sm:max-w-md" />
            </Field>
          </CardBody>
          {canWrite && (
            <CardFooter className={SEC_FOOT}>
              <span className="min-w-0 font-desc text-sm text-description">{t.projectSettings.saveHint}</span>
              <div className="flex shrink-0 gap-2">
                <Button type="button" size="sm" variant="ghost" disabled={!dirty} onClick={() => setName(project.name)}>
                  {t.common.cancel}
                </Button>
                <Button type="submit" size="sm" variant="primary" disabled={!dirty || !name.trim()} loading={save.isPending}>
                  {t.common.save}
                </Button>
              </div>
            </CardFooter>
          )}
        </Card>
      </form>
      <Card>
        <CardHeader className={SEC_HEAD} title={t.projectSettings.idTitle} description={t.projectSettings.idHint} />
        <CardBody className={SEC_BODY}>
          <div className="flex min-w-0 items-center gap-2 sm:max-w-md">
            <Input readOnly value={project.id} aria-label={t.projectSettings.idTitle} className="font-mono text-sm" onFocus={(e) => e.currentTarget.select()} />
            <CopyButton value={project.id} className="shrink-0" />
          </div>
        </CardBody>
      </Card>
      {me.platform_admin && me.demo_mode && me.demo_org_id === org && (
        <Card>
          <CardHeader className={SEC_HEAD} title={d.protectTitle} description={d.protectHint} />
          <CardBody className={SEC_BODY}>
            <label className="flex items-center justify-between gap-4 sm:max-w-md">
              <span className="text-base text-title">{d.protectLabel}</span>
              <Switch
                checked={!!project.demo_protected}
                disabled={toggleDemoProtect.isPending}
                onCheckedChange={(checked) => toggleDemoProtect.mutate(checked)}
              />
            </label>
          </CardBody>
        </Card>
      )}
      {canWrite && <ProjectExport org={org} project={projectId} slug={project.slug} />}
    </>
  )
}

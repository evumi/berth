import * as React from 'react'
import { ProjectWAFSettings } from '@/components/waf-settings'
import { Link, createFileRoute } from '@tanstack/react-router'
import { useMutation, useQueryClient, useSuspenseQuery } from '@tanstack/react-query'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { useT } from '@/i18n'
import { toastError } from '@/components/toast-error'
import { can, useOrgRole } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { visibleEnvs } from '@/components/preview'
import { PreviewCopyKeys, ProtectionCards, SEC_FOOT, ShareLinksCard, SwitchRow, useProjectPatch } from '@/components/project-settings'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardFooter } from '@/components/ui/card'
import { Field, Input } from '@/components/ui/input'
import { Callout, toast } from '@/components/ui/feedback'
import { tabCls, tabListCls, useActiveTabScroll } from '@/components/ui/tabs'

const SECTIONS = ['previews', 'protection', 'waf', 'share'] as const
type Section = (typeof SECTIONS)[number]

export const Route = createFileRoute('/o/$org/projects/$project/settings/previews')({
  ...pageDefaults,
  // ?waf=detection opens the firewall on its detection tab, for pages that point there.
  validateSearch: (s: Record<string, unknown>): { section?: Section; waf?: 'detection' } => (SECTIONS.includes(s.section as Section) && s.section !== 'previews' ? { section: s.section as Section, ...(s.section === 'waf' && s.waf === 'detection' && { waf: 'detection' as const }) } : {}),
  component: PreviewSettings,
})

const sameKeys = (a: string[], b: string[]) => [...a].sort().join(',') === [...b].sort().join(',')

function PreviewSettings() {
  const t = useT()
  const { org, project: projectId } = Route.useParams()
  const search = Route.useSearch()
  const section = search.section ?? 'previews'
  const navRef = useActiveTabScroll(section)
  const qc = useQueryClient()
  const canWrite = can(useOrgRole(org), 'member')
  const { data: project } = useSuspenseQuery(q.project(org, projectId))
  const { data: envs } = useSuspenseQuery(q.environments(org, projectId))
  const shown = visibleEnvs(envs.items)
  const prod = shown.find((e) => e.kind === 'production')
  const savedIdle = String(project.preview_idle_hours || 24)
  const savedKeys = project.preview_copy_keys ?? []
  const [idle, setIdle] = React.useState(savedIdle)
  const [copyKeys, setCopyKeys] = React.useState<string[]>(savedKeys)
  const dirty = idle !== savedIdle || !sameKeys(copyKeys, savedKeys)
  const reset = () => {
    setIdle(savedIdle)
    setCopyKeys(savedKeys)
  }
  const toggle = useProjectPatch(org, projectId)
  const save = useMutation({
    mutationFn: () =>
      api.updateProject(org, projectId, {
        preview_idle_hours: Math.max(1, Math.floor(Number(idle) || 24)),
        ...(!sameKeys(copyKeys, savedKeys) && { preview_copy_keys: copyKeys }),
      }),
    onSuccess: (p) => {
      qc.setQueryData(qk.project(org, projectId), p)
      void qc.invalidateQueries({ queryKey: qk.projects(org) })
      setIdle(String(p.preview_idle_hours || 24))
      setCopyKeys(p.preview_copy_keys ?? [])
      toast(t.orgSettings.saveOk)
    },
    onError: (e) => toastError(t, e),
  })

  return (
    <>
      <nav ref={navRef} aria-label={t.projectSettings.previewTabs.label} className={tabListCls}>
        {SECTIONS.map((item) => (
          <Link key={item} to="/o/$org/projects/$project/settings/previews" params={{ org, project: projectId }} search={item === 'previews' ? {} : { section: item }} aria-current={section === item ? 'page' : undefined} className={tabCls(section === item)}>
            {t.projectSettings.previewTabs[item]}
          </Link>
        ))}
      </nav>
      {!canWrite && <Callout>{t.common.readonlyHint}</Callout>}
      {section === 'previews' && <form
        onSubmit={(e) => {
          e.preventDefault()
          if (dirty) save.mutate()
        }}
      >
        <Card>
          {/* The active tab already names Preview settings; start straight with the controls. */}
          <CardBody className="flex flex-col gap-5 py-0">
            <SwitchRow
              id="p-previews"
              label={t.project.previewsEnabled}
              hint={t.project.previewsEnabledHint}
              warn={project.previews_enabled ? t.project.previewsOffWarn : undefined}
              checked={project.previews_enabled}
              disabled={!canWrite}
              onChange={(v) => toggle.mutate({ previews_enabled: v })}
            />
            {project.previews_enabled && (
              <>
                <Field label={t.project.idleHours} htmlFor="p-idle" hint={t.project.idleHoursHint}>
                  <Input id="p-idle" type="number" min={1} className="w-28" value={idle} disabled={!canWrite} onChange={(e) => setIdle(e.target.value)} />
                </Field>
                <PreviewCopyKeys org={org} prodEnvId={prod?.id} value={copyKeys} onChange={setCopyKeys} disabled={!canWrite} />
              </>
            )}
          </CardBody>
          {canWrite && project.previews_enabled && (
            <CardFooter className={SEC_FOOT}>
              <span className="min-w-0 font-desc text-sm text-description">{t.projectSettings.previewsSaveHint}</span>
              <div className="flex shrink-0 gap-2">
                <Button type="button" size="sm" variant="ghost" disabled={!dirty} onClick={reset}>
                  {t.common.cancel}
                </Button>
                <Button type="submit" size="sm" variant="primary" disabled={!dirty} loading={save.isPending}>
                  {t.common.save}
                </Button>
              </div>
            </CardFooter>
          )}
        </Card>
      </form>}
      {section === 'protection' && <ProtectionCards org={org} project={project} canWrite={canWrite} />}
      {section === 'waf' && <ProjectWAFSettings org={org} project={projectId} initialTab={search.waf} />}
      {section === 'share' && <ShareLinksCard org={org} project={project} envs={shown} canWrite={canWrite} />}
    </>
  )
}

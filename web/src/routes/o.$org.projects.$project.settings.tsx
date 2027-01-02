import { Outlet, createFileRoute, useLocation } from '@tanstack/react-router'
import { q } from '@/lib/queries'
import { useT } from '@/i18n'
import { useReleaseText } from '@/i18n/release'
import { useBrowserCheckText } from '@/i18n/browser-check'
import { PageHeader } from '@/components/common'
import { pageDefaults } from '@/components/route-defaults'

export const Route = createFileRoute('/o/$org/projects/$project/settings')({
  loader: ({ context: { queryClient: qc }, params: { org, project } }) =>
    Promise.all([qc.ensureQueryData(q.project(org, project)), qc.ensureQueryData(q.environments(org, project))]),
  ...pageDefaults,
  component: ProjectSettingsLayout,
})

function ProjectSettingsLayout() {
  const t = useT()
  const rel = useReleaseText()
  const check = useBrowserCheckText()
  // Each page is titled after its own subject, with what it is for underneath. Pages whose
  // first section used to repeat that name and sentence no longer carry it.
  const path = useLocation({ select: (location) => location.pathname })
  const nav = t.projectSettings.nav
  const pages: Record<string, { title: string; description?: string }> = {
    members: { title: nav.members, description: t.members.projectMembersHint },
    https: { title: nav.https },
    previews: { title: nav.previews },
    'browser-check': { title: nav.browserCheck, description: check.description },
    config: { title: t.config.tokenTitle, description: t.config.tokenHint },
    capabilities: { title: nav.capabilities, description: t.caps.hint },
    'api-tokens': { title: nav.apiTokens, description: t.apiTokens.hint },
    extensions: { title: nav.extensions, description: t.extensions.moe.project.description },
    advanced: { title: nav.advanced },
    release: { title: nav.release, description: rel.policy.projectDescription },
  }
  const page = pages[path.replace(/\/$/, '').split('/settings/')[1] ?? ''] ?? { title: t.projectSettings.title }
  return <>
    <PageHeader title={page.title} description={page.description} />
    {/* 32px between the sections of a settings page (skills/design-system, spacing-layout). */}
    <div className="flex min-w-0 flex-col gap-8"><Outlet /></div>
  </>
}

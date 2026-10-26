import { Link, createFileRoute } from '@tanstack/react-router'
import { Braces } from 'lucide-react'
import { useT } from '@/i18n'
import { can, useOrgRole } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { ConfigTokenSettings } from '@/components/config-tokens'
import { SEC_BODY, SEC_FOOT } from '@/components/project-settings'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardFooter } from '@/components/ui/card'

export const Route = createFileRoute('/o/$org/projects/$project/settings/config')({
  ...pageDefaults,
  component: ConfigSettings,
})

function ConfigSettings() {
  const t = useT()
  const { org, project } = Route.useParams()
  const canWrite = can(useOrgRole(org), 'member')
  return (
    <Card>
      <CardBody className={`${SEC_BODY} pt-5 max-sm:pt-4`}>
        <ConfigTokenSettings org={org} project={project} canWrite={canWrite} />
      </CardBody>
      <CardFooter className={SEC_FOOT}>
        <span className="min-w-0 font-desc text-sm text-description">{t.projectSettings.configHint}</span>
        <Button size="sm" variant="outline" className="shrink-0" asChild>
          <Link to="/o/$org/projects/$project/config" params={{ org, project }}>
            <Braces />
            {t.projectSettings.configOpen}
          </Link>
        </Button>
      </CardFooter>
    </Card>
  )
}

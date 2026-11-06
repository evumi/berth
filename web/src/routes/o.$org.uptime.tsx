import * as React from 'react'
import { createFileRoute } from '@tanstack/react-router'
import { Plus } from 'lucide-react'
import { UptimeMonitorsPanel } from '@/components/uptime'
import { PageHeader } from '@/components/common'
import { can, useOrgRole } from '@/components/shell'
import { Button } from '@/components/ui/button'
import { useT } from '@/i18n'

export const Route = createFileRoute('/o/$org/uptime')({
  component: UptimePage,
})

function UptimePage() {
  const t = useT()
  const { org } = Route.useParams()
  const canWrite = can(useOrgRole(org), 'member')
  const [adding, setAdding] = React.useState(false)
  return (
    <>
      <PageHeader
        title={t.uptime.title}
        description={t.uptime.description}
        actions={
          canWrite && (
            <Button variant="primary" onClick={() => setAdding(true)}>
              <Plus />
              {t.uptime.add}
            </Button>
          )
        }
      />
      <UptimeMonitorsPanel org={org} adding={adding} onAddingChange={setAdding} />
    </>
  )
}

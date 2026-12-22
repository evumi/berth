import { createFileRoute } from '@tanstack/react-router'
import { ShieldAlert } from 'lucide-react'
import {
  CloudKillSwitchBanner,
  CloudKillSwitchCard,
  CloudProvidersCard,
  ElasticMachinesCard,
  MachinePoolsCard,
} from '@/components/cloud-compute-settings'
import { CloudSectionNav } from '@/components/cloud-settings-nav'
import { currentCloudSection, isCloudSection, type CloudSection } from '@/lib/cloud-sections'
import { useMe } from '@/components/shell'
import { Card } from '@/components/ui/card'
import { EmptyState } from '@/components/ui/feedback'
import { useT } from '@/i18n'

interface CloudSearch {
  section?: CloudSection
}

export const Route = createFileRoute('/o/$org/settings/cloud')({
  validateSearch: (s: Record<string, unknown>): CloudSearch => ({
    ...(isCloudSection(s.section) ? { section: s.section } : {}),
  }),
  component: CloudSettingsPage,
})

function CloudSettingsPage() {
  const t = useT()
  if (!useMe().platform_admin) {
    return (
      <Card>
        <EmptyState icon={ShieldAlert} title={t.panelDomain.adminOnlyTitle} body={t.panelDomain.adminOnlyBody} />
      </Card>
    )
  }
  return <CloudSections />
}

function CloudSections() {
  const { org } = Route.useParams()
  const search = Route.useSearch()
  const section = currentCloudSection(search)
  return (
    <>
      <CloudSectionNav org={org} current={section} />
      {section !== 'killSwitch' && <CloudKillSwitchBanner org={org} />}
      {section === 'providers' && <CloudProvidersCard />}
      {section === 'pools' && <MachinePoolsCard />}
      {section === 'machines' && <ElasticMachinesCard />}
      {section === 'killSwitch' && <CloudKillSwitchCard />}
    </>
  )
}

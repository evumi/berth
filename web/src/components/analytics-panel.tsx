import '@evumi/analytics-react/styles.css'
import { useMemo, useState } from 'react'
import { EvumiAnalytics, EvumiProvider, createHostClient, type ReportState } from '@evumi/analytics-react'
import { analyticsBase, analyticsFetch } from '@/lib/analytics'
import { safeHttpUrl } from '@/lib/utils'
import { useLang } from '@/i18n'
import { useTheme } from '@/lib/theme'
import { ErrorState } from '@/components/common'
import { AnalyticsSkeleton } from '@/components/loading-skeleton'
import { AnalyticsOnboarding, AnalyticsReconnect, SitePicker, needsOnboarding, useAnalyticsState } from '@/components/analytics-collection'

// The service page opens on today's traffic; the SDK defaults to the last 28 days.
const initialReport: ReportState = { range: { preset: 'today' } }

export default function AnalyticsPanel({ org, service }: { org: string; service: string }) {
  const lang = useLang()
  const theme = useTheme()
  const client = useMemo(
    () => createHostClient({ base: analyticsBase(org, service), fetch: analyticsFetch }),
    [org, service],
  )
  const state = useAnalyticsState(org, service)
  const [skipped, setSkipped] = useState(false)
  if (state.isPending) return <AnalyticsSkeleton />
  if (state.isError) return <ErrorState error={state.error} onRetry={() => void state.refetch()} />
  if (state.data.status === 'needs_site') return <SitePicker org={org} service={service} state={state.data} />
  if (state.data.status === 'reauth_required') {
    // Like the SDK does it: ask the panel where Evumi's consent page is, and go there.
    const connect = async (providerId: string, returnTo: string) => {
      const { authorizeUrl } = await client.connect({ providerId, returnTo })
      const safe = safeHttpUrl(authorizeUrl)
      if (!safe) throw new Error('Invalid authorize URL')
      window.location.assign(safe)
    }
    return <AnalyticsReconnect state={state.data} onConnect={connect} />
  }
  if (!skipped && needsOnboarding(state.data, org, service)) {
    return <AnalyticsOnboarding org={org} service={service} state={state.data} onDone={() => setSkipped(true)} />
  }
  return (
    <EvumiProvider client={client} locale={lang === 'zh' ? 'zh-CN' : 'en'} theme={theme}>
      <EvumiAnalytics initialState={initialReport} />
    </EvumiProvider>
  )
}

import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { api } from '@/lib/api'
import { qk } from '@/lib/queries'
import { useT, errorText } from '@/i18n'
import type { Domain } from '@/lib/types'
import { Button } from './ui/button'
import { Callout } from './ui/feedback'
import { CopyButton } from './common'

export function DomainDNS({ org, service, domain, canWrite }: { org: string; service: string; domain: Domain; canWrite: boolean }) {
  const t = useT()
  const qc = useQueryClient()
  const targets = useQuery({ queryKey: ['domain-dns-targets', org, service], queryFn: () => api.domainDNSTargets(org, service), staleTime: 30_000 })
  const check = useMutation({
    mutationFn: () => api.recheckDomainDNS(org, service, domain.id),
    onSuccess: (result) => {
      qc.setQueryData(['domain-dns-targets', org, service], { items: result.expected, next: '' })
      void qc.invalidateQueries({ queryKey: qk.domains(org, service, domain.environment_id) })
    },
  })
  const rows = targets.data?.items ?? []
  return <section className="mt-3 space-y-2 text-xs" aria-label={t.domains.dnsTargets}>
    <p className="font-medium text-subtitle">{t.domains.dnsTargets}</p>
    <p className="text-description">{t.domains.dnsTargetHint}</p>
    {targets.error && <Callout tone="danger">{errorText(t, targets.error)}</Callout>}
    {targets.isSuccess && !rows.length && <p>{t.domains.dnsNoTargets}</p>}
    {rows.map((target) => <div key={target.value} className="flex flex-wrap items-center gap-2">
      <span>{target.type}</span><code>{target.value}</code><span className="text-description">{target.node}</span><CopyButton value={target.value} />
    </div>)}
    {canWrite && <Button size="sm" variant="outline" loading={check.isPending} onClick={() => check.mutate()}>{t.domains.dnsRecheck}</Button>}
    {check.error && <Callout tone="danger">{errorText(t, check.error)}</Callout>}
    {check.data && <Callout tone={check.data.status === 'ok' ? 'ok' : 'warn'}>
      <p>{check.data.status === 'ok' ? (check.data.verification === 'cloudflare_proxy' ? t.domains.proxyVerified : t.domains.dnsVerified) : t.domains.dnsStatuses[check.data.status]}</p>
      <p className="mt-1 break-all">{t.domains.dnsResolved}: {check.data.resolved.join(', ') || '—'}</p>
    </Callout>}
  </section>
}

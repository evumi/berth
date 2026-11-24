import { Globe } from 'lucide-react'
import { fmtBytes } from '@/lib/utils'
import type { StorageEdgeHost } from '@/lib/storage'
import { fmtPct, hostHitPct } from '@/lib/storage-cluster'
import { useT } from '@/i18n'
import { SEC_BODY, SEC_HEAD } from './project-settings'
import { Card, CardBody, CardHeader } from './ui/card'
import { Tooltip } from './ui/menu'

/**
 * Public bucket domains as the ingress edge serves them: hit ratio, bytes held and objects, added up
 * over the ingress nodes that report. The numbers come from the nodes' heartbeats, so they start at
 * zero when a node restarts.
 */
export function StorageEdgeHosts({ hosts }: { hosts: StorageEdgeHost[] }) {
  const t = useT().storage.edge
  return <Card data-testid="storage-edge-hosts">
    <CardHeader className={SEC_HEAD} icon={<Globe />} title={t.title} description={t.hint} />
    <CardBody className={SEC_BODY}>
      <ul className="divide-y divide-border-light">
        {hosts.map((h) => {
          const pct = hostHitPct(h)
          return <li key={h.host} className="flex flex-wrap items-baseline justify-between gap-x-4 gap-y-1 py-3 first:pt-0 last:pb-0" data-testid={`edge-host-${h.host}`}>
            <div className="min-w-0">
              <code className="break-all font-mono text-sm text-title">{h.host}</code>
              <p className="font-desc text-sm text-description">{h.bucket}</p>
            </div>
            <div className="min-w-0 text-right max-sm:text-left">
              {pct === null
                ? <p className="text-base text-description">{h.nodes ? t.noRequests : t.notReported}</p>
                : <Tooltip content={t.counts(h.hits, h.misses)}><p tabIndex={0} className="text-base font-medium tabular-nums text-title">{t.hit(fmtPct(pct))}</p></Tooltip>}
              {h.nodes > 0 && <p className="font-desc text-sm tabular-nums text-description">{h.entries > 0 && <>{t.held(fmtBytes(h.bytes), h.entries)} · </>}{t.nodes(h.nodes)}</p>}
            </div>
          </li>
        })}
      </ul>
    </CardBody>
  </Card>
}

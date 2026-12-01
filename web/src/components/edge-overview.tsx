import { useQuery } from '@tanstack/react-query'
import { Link } from '@tanstack/react-router'
import { Radar } from 'lucide-react'
import { useT } from '@/i18n'
import { useEdgeCacheText } from '@/i18n/edge-cache'
import { useEdgeOverviewText } from '@/i18n/edge-overview'
import { formatBytes, hitRate } from '@/lib/edge-cache'
import { WAF_RULES_ONLY, wafStateTone } from '@/lib/waf'
import { ageParts, edgeOverviewAPI, formatRate, rowState, usagePercent, type EdgeOverview, type EdgeOverviewNode, type RowState, type TriState } from '@/lib/edge-overview'
import { ErrorState } from './common'
import { EdgeTraffic } from './edge-flow'
import { SEC_BODY, SEC_HEAD } from './project-settings'
import { SettingsSkeleton } from './settings-skeleton'
import { Badge } from './ui/badge'
import { Card, CardBody, CardHeader } from './ui/card'
import { EmptyState } from './ui/feedback'
import { Tooltip } from './ui/menu'

/** The Overview tab of the Edge page (docs/EDGE-OVERVIEW.md). */
export function EdgeOverviewPanel({ org }: { org: string }) {
  const q = useQuery({ queryKey: ['platform-edge-overview'], queryFn: edgeOverviewAPI.get, refetchInterval: 10000 })
  if (q.isPending) return <SettingsSkeleton variant="list" />
  if (q.isError) return <ErrorState error={q.error} onRetry={() => q.refetch()} />
  return <Overview view={q.data} org={org} />
}

const rowTone: Record<RowState, 'ok' | 'warn' | 'danger' | 'progress' | 'neutral'> = {
  serving: 'ok',
  edge_off: 'warn',
  activating: 'progress',
  failed: 'danger',
  offline: 'neutral',
}

function Overview({ view, org }: { view: EdgeOverview; org: string }) {
  const t = useEdgeOverviewText()
  return (
    <div className="flex min-w-0 flex-col gap-6" data-testid="edge-overview">
      <div className="grid grid-cols-2 gap-3 lg:grid-cols-4" data-testid="edge-totals">
        {(['ingress', 'connected', 'activating', 'failed'] as const).map((k) => (
          <div key={k} className="flex flex-col gap-1 rounded-lg bg-fill-weak p-4">
            <span className="font-desc text-xs text-description">{t.totals[k]}</span>
            <span className={'text-2xl font-medium tabular-nums ' + (k === 'failed' && view.totals.failed > 0 ? 'text-danger-fg' : 'text-title')} data-testid={`edge-total-${k}`}>
              {view.totals[k]}
            </span>
          </div>
        ))}
      </div>
      {view.nodes.length > 0 && <EdgeTraffic view={view} />}
      <CacheCapacity view={view} org={org} />
      {view.nodes.length === 0 ? (
        <EmptyState icon={Radar} title={t.noNodes} />
      ) : (
        <ul className="divide-y divide-border-light border-t border-border-light" data-testid="edge-nodes">
          {view.nodes.map((n) => <NodeRow key={n.node} n={n} view={view} />)}
        </ul>
      )}
    </div>
  )
}

function CacheCapacity({ view, org }: { view: EdgeOverview; org: string }) {
  const t = useEdgeOverviewText()
  const c = view.cache
  const mem = usagePercent(c.memory_bytes, c.memory_limit_bytes), disk = usagePercent(c.disk_bytes, c.disk_limit_bytes)
  return (
    <Card data-testid="edge-cache-capacity">
      <CardHeader
        className={SEC_HEAD}
        title={t.cache.title}
        description={c.settings.enabled ? t.cache.nodes(c.nodes) : t.cache.off}
        actions={
          <Link to="/o/$org/edge" params={{ org }} search={{ tab: 'cache' }} className="text-sm font-medium text-title underline decoration-border underline-offset-4 hover:decoration-current" data-testid="edge-cache-settings-link">
            {t.cache.settings}
          </Link>
        }
      />
      <CardBody className={`${SEC_BODY} grid grid-cols-1 gap-4 sm:grid-cols-3`}>
        <Stat label={t.cache.entries} value={String(c.entries)} />
        <Stat label={t.cache.memory} value={t.cache.of(formatBytes(c.memory_bytes), formatBytes(c.memory_limit_bytes))} pct={mem} />
        <Stat label={t.cache.disk} value={c.disk_limit_bytes > 0 ? t.cache.of(formatBytes(c.disk_bytes), formatBytes(c.disk_limit_bytes)) : c.nodes > 0 ? t.cache.noLimit : t.cache.of(formatBytes(0), formatBytes(0))} pct={disk} />
      </CardBody>
    </Card>
  )
}

function Stat({ label, value, pct }: { label: string; value: string; pct?: number | null }) {
  return (
    <div className="flex min-w-0 flex-col gap-1">
      <span className="font-desc text-xs text-description">{label}</span>
      <span className="truncate text-sm font-medium tabular-nums text-title">{value}</span>
      {pct !== undefined && pct !== null && (
        <div className="h-1.5 w-full overflow-hidden rounded-full bg-fill" role="progressbar" aria-valuemin={0} aria-valuemax={100} aria-valuenow={Math.min(pct, 100)}>
          <div className={'h-full rounded-full ' + (pct >= 90 ? 'bg-danger' : 'bg-primary')} style={{ width: `${Math.min(pct, 100)}%` }} />
        </div>
      )}
    </div>
  )
}

function Tri({ value, hint, testid }: { value: TriState; hint: string; testid: string }) {
  const t = useEdgeOverviewText()
  const label = value === 'unknown' ? t.unknown : value === 'on' ? t.on : t.off
  return (
    <Tooltip content={value === 'unknown' ? t.unknownHint : hint}>
      <Badge tone={value === 'on' ? 'ok' : value === 'off' ? 'neutral' : 'outline'} className="h-4 px-1 text-[10px]" tabIndex={0} data-testid={testid} data-state={value}>
        {label}
      </Badge>
    </Tooltip>
  )
}

function NodeRow({ n, view }: { n: EdgeOverviewNode; view: EdgeOverview }) {
  const t = useEdgeOverviewText(), T = useT(), cache = useEdgeCacheText()
  const state = rowState(n)
  const rate = n.cache ? hitRate(n.cache) : null
  return (
    <li className="flex min-w-0 flex-col gap-3 py-4 last:pb-0" data-testid={`edge-node-${n.node}`}>
      <div className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1">
        <span className="min-w-0 truncate text-base font-medium text-title">{n.name}</span>
        <Badge tone={rowTone[state]} data-testid={`edge-node-state-${n.node}`}>{t.state[state]}</Badge>
        <span className="font-mono text-xs text-description">{t.rows.agent} {n.version || '—'}</span>
        {n.ingress_error && <span className="text-xs text-danger-fg">{n.ingress_error}</span>}
      </div>
      <dl className="grid min-w-0 grid-cols-[max-content_minmax(0,1fr)] gap-x-3 gap-y-1 text-xs leading-5 sm:grid-cols-[max-content_minmax(0,1fr)_max-content_minmax(0,1fr)]">
        <dt className="whitespace-nowrap font-desc text-description">{t.rows.edge}</dt>
        <dd className="flex min-w-0 flex-wrap items-center gap-x-1.5 gap-y-1" data-testid={`edge-node-edge-${n.node}`}>
          {n.edge ? (
            <>
              <span className={n.edge.running ? 'text-title' : 'text-warning-fg'}>{n.edge.running ? t.on : t.off}</span>
              <span className="font-mono text-subtitle">{t.rows.edgePort(n.edge.port)}</span>
              {n.edge.error && <span className="min-w-0 break-words text-warning-fg">{n.edge.error}</span>}
            </>
          ) : (
            <span className="text-description">{t.unknown}</span>
          )}
        </dd>
        <dt className="whitespace-nowrap font-desc text-description">{t.rows.control}</dt>
        <dd className="flex min-w-0 flex-wrap items-center gap-x-1.5 gap-y-1" data-testid={`edge-node-control-${n.node}`}>
          {n.control ? (
            <>
              <Tooltip content={n.control.path === 'mesh' ? T.nodes.control.meshHint : T.nodes.control.publicHint}>
                <Badge tone={n.control.path === 'mesh' ? 'ok' : 'neutral'} className="h-4 px-1 text-[10px]" tabIndex={0}>{T.nodes.control[n.control.path]}</Badge>
              </Tooltip>
              <span className="min-w-0 break-all font-mono text-subtitle">{n.control.remote_addr}</span>
              {n.control.switch_error && (
                <Tooltip content={`${T.nodes.control.switchError} ${n.control.switch_error}`}>
                  <Badge tone="warn" className="h-4 px-1 text-[10px]" tabIndex={0} aria-label={`${T.nodes.control.switchError} ${n.control.switch_error}`}>!</Badge>
                </Tooltip>
              )}
            </>
          ) : (
            <span className="text-description">{t.unknown}</span>
          )}
        </dd>
        <dt className="whitespace-nowrap font-desc text-description">{t.rows.http3}</dt>
        <dd><Tri value={n.http3} hint={t.http3Hint} testid={`edge-node-http3-${n.node}`} /></dd>
        <dt className="whitespace-nowrap font-desc text-description">{t.rows.compression}</dt>
        <dd><Tri value={n.compression} hint={t.compressionHint} testid={`edge-node-compression-${n.node}`} /></dd>
        <dt className="whitespace-nowrap font-desc text-description">{t.rows.cache}</dt>
        <dd className="flex min-w-0 flex-wrap items-center gap-x-1.5 gap-y-1" data-testid={`edge-node-cache-${n.node}`}>
          {!n.cache ? (
            <span className="text-description">{t.unknown}</span>
          ) : !n.cache.enabled ? (
            <span className="text-description">{t.cacheOff}</span>
          ) : (
            <>
              <Tooltip content={cache.nodeHint(n.cache.hits + n.cache.stale + n.cache.revalidated, n.cache.misses)}>
                <span className="text-title" tabIndex={0}>{rate === null ? cache.noTraffic : `${cache.hitRate} ${rate}%`}</span>
              </Tooltip>
              <span className="font-mono text-subtitle">{formatBytes(n.cache.memory_bytes)} + {formatBytes(n.cache.disk_bytes)}</span>
            </>
          )}
        </dd>
        <dt className="whitespace-nowrap font-desc text-description">{t.rows.waf}</dt>
        <dd className="flex min-w-0 flex-wrap items-center gap-x-1.5 gap-y-1" data-testid={`edge-node-waf-${n.node}`}>
          {!n.waf ? (
            <span className="text-description">{t.unknown}</span>
          ) : (
            <>
              <Badge tone={view.waf?.enabled === false ? 'outline' : wafStateTone(n.waf.state)} className="h-4 px-1 text-[10px]">
                {view.waf?.enabled === false ? t.wafOff : n.waf.state === WAF_RULES_ONLY ? t.wafRulesOnly : n.waf.state}
              </Badge>
              {n.waf.profiles !== null && <span className="text-subtitle">{t.wafProfiles(n.waf.profiles, n.waf.dropped_profiles)}</span>}
              <span className={n.waf.blocked_24h === null ? 'text-description' : 'text-subtitle'}>
                {n.waf.blocked_24h === null ? t.wafBlocksUnknown : t.wafBlocks24h(n.waf.blocked_24h)}
              </span>
              {n.waf.error && <span className={'min-w-0 break-words ' + (n.waf.state === WAF_RULES_ONLY ? 'text-warning-fg' : 'text-danger-fg')}>{n.waf.error}</span>}
            </>
          )}
        </dd>
        <dt className="whitespace-nowrap font-desc text-description">{t.rows.geo}</dt>
        <dd className="flex min-w-0 flex-wrap items-center gap-x-1.5 gap-y-1" data-testid={`edge-node-geo-${n.node}`}>
          {!n.geo ? (
            <span className="text-description">{t.unknown}</span>
          ) : (
            <>
              <Badge tone={n.geo.state === 'ready' ? 'ok' : n.geo.state === 'failed' || n.geo.state === 'agent_too_old' ? 'danger' : 'outline'} className="h-4 px-1 text-[10px]">
                {t.geoState[n.geo.state] ?? n.geo.state}
              </Badge>
              {n.geo.state === 'ready' && (
                <span className={n.geo.age_seconds === null ? 'text-description' : 'text-subtitle'}>
                  {n.geo.age_seconds === null ? t.geoAgeUnknown : (() => { const a = ageParts(n.geo.age_seconds); return t.geoAge(a.n, a.unit) })()}
                </span>
              )}
              {n.geo.error && <span className="min-w-0 break-words text-danger-fg">{n.geo.error}</span>}
            </>
          )}
        </dd>
        <dt className="whitespace-nowrap font-desc text-description">{t.rows.rate}</dt>
        <dd data-testid={`edge-node-rate-${n.node}`}>
          {n.http ? (
            <span className="tabular-nums text-title">{t.rps(formatRate(n.http.requests_per_second))}</span>
          ) : (
            <Tooltip content={t.rateUnknown}><span className="text-description" tabIndex={0}>{t.unknown}</span></Tooltip>
          )}
        </dd>
      </dl>
    </li>
  )
}

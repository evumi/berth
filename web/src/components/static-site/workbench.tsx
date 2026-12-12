import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { useQuery, useSuspenseQuery } from '@tanstack/react-query'
import { ArrowUpRight, FileText, Globe, HardDrive, Link2, Search, ShieldCheck, Terminal, Upload } from 'lucide-react'
import { api, API_BASE } from '@/lib/api'
import { q, serviceStatusFor } from '@/lib/queries'
import { envProtected } from '@/lib/protection'
import { useDeploymentDetail } from '../deploy'
import type { ServiceEnvStatus } from '@/lib/types'
import { fmtBytes, safeHttpUrl } from '@/lib/utils'
import { fmtDateTime, useLang, useT } from '@/i18n'
import { CopyButton, ErrorState, Segmented } from '../common'
import { envLabel } from '../preview'
import { useServiceEnv } from '../service-ctx'
import { ShareLinksDialog } from '../share-links'
import { canWriteEnv, useEffectiveProjectRole } from '../shell'
import { Badge } from '../ui/badge'
import { Button } from '../ui/button'
import { Card, CardHeader, Panel } from '../ui/card'
import { Dialog, DialogContent } from '../ui/dialog'
import { EmptyState, Skeleton } from '../ui/feedback'
import { IconInput } from '../ui/input'
import { StaticUploadContext } from './upload'

export function StaticSummary({ status }: { status?: ServiceEnvStatus }) {
  const t = useT().staticSite
  return (
    <span className="truncate tabular-nums">
      {t.workbench.edge}
      {!status?.live_deployment_id
        ? ` · ${t.workbench.waiting}`
        : status.static_file_count != null
          ? ` · ${t.deployment.files(status.static_file_count)} · ${fmtBytes(status.static_bundle_size ?? 0)}`
          : ''}
    </span>
  )
}

export function StaticActions({ git }: { git: boolean }) {
  const w = useT().staticSite.workbench
  const open = React.useContext(StaticUploadContext)
  const [quick, setQuick] = React.useState(false)
  return (
    <>
      <Button variant="outline" onClick={() => setQuick(true)}>
        <Terminal />
        CLI / MCP
      </Button>
      <Dialog open={quick} onOpenChange={setQuick}>
        <DialogContent title={w.quick}>
          <QuickPublish />
        </DialogContent>
      </Dialog>
      {open && (
        <Button variant={git ? 'outline' : 'primary'} onClick={open} className="max-sm:w-full">
          <Upload />
          {w.upload}
        </Button>
      )}
    </>
  )
}

function usePublishedSite() {
  const { org, svc, env } = useServiceEnv()
  const summaries = useQuery(q.services(org, svc.project_id))
  const row = summaries.data?.items.find((s) => s.id === svc.id)
  const domains = useQuery(q.domains(org, svc.id, env.id))
  const host = domains.data?.items[0]?.hostname
  const status = row && serviceStatusFor(row, env.id)
  return {
    url: safeHttpUrl(status?.url || (host ? 'https://' + host : undefined)),
    liveId: status?.live_deployment_id ?? '',
  }
}

export function WaitingPreview() {
  const { svc } = useServiceEnv()
  const { url } = usePublishedSite()
  const w = useT().staticSite.workbench
  return (
    <Card>
      <CardHeader title={w.preview} icon={<Globe />} />
      <Panel className="mt-3 flex flex-col items-center gap-3 py-8 text-center">
        <p className="break-all font-mono text-sm text-subtitle">{svc.name}</p>
        <h3 className="text-lg font-medium text-title">{w.waiting}</h3>
        <p className="font-desc text-sm text-description">{w.refresh}</p>
        {url && (
          <a className="break-all font-mono text-sm text-title underline" target="_blank" rel="noreferrer" href={url}>
            {url}
          </a>
        )}
      </Panel>
    </Card>
  )
}

function QuickPublish() {
  const t = useT()
  const w = t.staticSite.workbench
  const { svc, env } = useServiceEnv()
  const org = svc.org_id
  const { url, liveId } = usePublishedSite()
  const [tab, setTab] = React.useState<'cli' | 'mcp' | 'prompt'>('cli')
  const target = { org, service: svc.id, env: env.id, base_deployment_id: liveId }
  const baseFlag = liveId ? ` --base-deployment-id ${liveId}` : ''
  const text =
    tab === 'cli'
      ? `berth publish ./dist --org ${org} --service ${svc.id} --env ${env.id}${baseFlag}`
      : tab === 'mcp'
        ? JSON.stringify(
            {
              name: 'berth_publish_static',
              arguments: { ...target, files: [{ path: 'index.html', content: '<!doctype html><title>Berth</title>' }] },
            },
            null,
            2,
          )
        : w.instructions([JSON.stringify(target), url].filter(Boolean).join(' '))
  return (
    <div className="grid min-w-0 grid-cols-1 gap-3">
      <Segmented
        size="sm"
        aria-label={w.quick}
        className="max-w-full justify-self-start"
        value={tab}
        onChange={setTab}
        options={[
          { value: 'cli', label: 'CLI' },
          { value: 'mcp', label: 'MCP' },
          { value: 'prompt', label: w.prompt },
        ]}
      />
      <Panel className="min-w-0">
        <pre className="whitespace-pre-wrap font-mono text-xs leading-5 text-title [overflow-wrap:anywhere]">{text}</pre>
        <div className="mt-2 flex justify-end">
          <CopyButton value={text} label={t.common.copy} />
        </div>
      </Panel>
      {url && (
        <div className="flex min-w-0 items-center gap-2">
          <a
            className="min-w-0 flex-1 truncate font-mono text-xs text-subtitle hover:underline"
            href={url}
            title={url}
            target="_blank"
            rel="noreferrer"
          >
            {url}
          </a>
          <CopyButton value={url} />
        </div>
      )}
    </div>
  )
}

export function StaticAccessCard() {
  const t = useT()
  const lang = useLang()
  const w = t.staticSite.workbench
  const { org, svc, env } = useServiceEnv()
  const { data: project } = useSuspenseQuery(q.project(org, svc.project_id))
  const role = useEffectiveProjectRole(org, svc.project_id)
  const protectedEnv = envProtected(project, env)
  const [open, setOpen] = React.useState(false)
  return (
    <Card className="flex flex-col gap-3">
      <CardHeader title={w.access} icon={<ShieldCheck />} className="pt-0" />
      <p className="font-desc text-sm text-subtitle">{!svc.public ? w.private : protectedEnv ? w.protected : w.public}</p>
      {svc.static?.expires_at && (
        <div className="flex flex-wrap gap-2 text-sm text-description">
          {w.ttl}
          <Badge tone="neutral">{fmtDateTime(lang, svc.static.expires_at)}</Badge>
        </div>
      )}
      <div className="flex flex-wrap gap-2">
        <Button variant="outline" asChild>
          <Link
            to="/o/$org/projects/$project/settings/previews"
            params={{ org, project: svc.project_id }}
            search={{ section: 'protection' }}
          >
            {w.protect}
          </Link>
        </Button>
        <Button variant="outline" onClick={() => setOpen(true)}>
          <Link2 />
          {t.protection.share}
        </Button>
      </div>
      <ShareLinksDialog
        key={env.id}
        org={org}
        envId={env.id}
        envLabel={envLabel(t, env)}
        isProtected={protectedEnv}
        canWrite={canWriteEnv(role, env.kind)}
        open={open}
        onOpenChange={setOpen}
      />
    </Card>
  )
}

export function StaticEdgeStatusCard() {
  const t = useT().staticSite
  const w = t.workbench
  const { org, svc, env } = useServiceEnv()
  const summaries = useQuery(q.services(org, svc.project_id))
  const summary = summaries.data?.items.find((s) => s.id === svc.id)
  const live = useDeploymentDetail(org, summary && serviceStatusFor(summary, env.id)?.live_deployment_id)
  const cfg = svc.static
  const quota = useQuery(q.quota(org))
  const used = quota.data?.usage.static_bytes ?? 0
  const max = (quota.data?.limits.max_static_mb || quota.data?.defaults.max_static_mb || 1024) * 1024 * 1024
  const backend = live.data?.deployment.static_storage_backend || cfg?.storage_backend
  const enabled = [
    cfg?.spa_fallback && t.spaFallback,
    cfg?.clean_urls && t.cleanUrls,
    cfg?.auto_viewer && w.viewer,
    cfg?.directory_listing && w.listing,
  ].filter(Boolean)
  return (
    <Card className="flex flex-col gap-3 font-desc text-sm text-subtitle">
      <CardHeader title={w.hosting} icon={<HardDrive />} className="pt-0" />
      <div>
        <Badge tone="neutral">{backend ? t.deployment.backendNames[backend] : t.storage.backends.inherit.name}</Badge>
      </div>
      {enabled.length > 0 && <p>{enabled.join(' · ')}</p>}
      <Link
        className="text-title hover:underline"
        to="/o/$org/services/$service/settings"
        params={{ org, service: svc.id }}
        search={{ tab: 'deploy', env: env.id }}
      >
        {w.rules} · {(cfg?.redirects?.length ?? 0) + (cfg?.headers?.length ?? 0)}
      </Link>
      {quota.isPending ? (
        <Skeleton className="h-8" />
      ) : quota.error ? (
        <ErrorState error={quota.error} onRetry={() => void quota.refetch()} />
      ) : (
        <div className="grid gap-2">
          <span>{w.quota}</span>
          <progress aria-label={w.quota} className="h-2 w-full accent-primary" value={used} max={max} />
          <span className="font-mono text-xs tabular-nums">
            {fmtBytes(used)} / {fmtBytes(max)}
          </span>
        </div>
      )}
    </Card>
  )
}

export function StaticFilesCard({ org, deployment, snapshot = false }: { org: string; deployment: string; snapshot?: boolean }) {
  const t = useT()
  const w = t.staticSite.workbench
  const [expanded, setExpanded] = React.useState(!snapshot)
  const [filter, setFilter] = React.useState('')
  const [limit, setLimit] = React.useState(100)
  const { url } = usePublishedSite()
  const manifest = useQuery({
    queryKey: ['org', org, 'deployment', deployment, 'static-files'],
    queryFn: () => api.staticFiles(org, deployment),
    enabled: expanded,
    retry: false,
  })
  const items = React.useMemo(() => {
    const term = filter.trim().toLowerCase()
    return (manifest.data?.files ?? []).filter(
      (f) => !term || f.path.toLowerCase().includes(term) || f.content_type.toLowerCase().includes(term),
    )
  }, [manifest.data, filter])
  return (
    <section className={snapshot ? 'min-w-0 border-t border-border-light pt-4' : 'min-w-0'}>
      <Card className="grid min-w-0 grid-cols-1 gap-3">
        <CardHeader
          icon={<FileText />}
          title={
            snapshot ? (
              <Button variant="link" aria-expanded={expanded} onClick={() => setExpanded((v) => !v)}>
                {w.files}
              </Button>
            ) : (
              w.files
            )
          }
          description={
            manifest.data && `${t.staticSite.deployment.files(manifest.data.file_count)} · ${fmtBytes(manifest.data.raw_bytes)}`
          }
        />
        {expanded &&
          (manifest.isPending ? (
            <Skeleton className="h-32" />
          ) : manifest.error ? (
            <ErrorState error={manifest.error} onRetry={() => void manifest.refetch()} />
          ) : (
            <>
              <IconInput
                icon={<Search />}
                type="search"
                value={filter}
                aria-label={w.filter}
                placeholder={w.filter}
                onChange={(e) => {
                  setFilter(e.target.value)
                  setLimit(100)
                }}
              />
              {!items.length ? (
                <EmptyState
                  icon={FileText}
                  title={filter ? w.noResults : w.empty}
                  action={filter && <Button onClick={() => setFilter('')}>{w.clear}</Button>}
                />
              ) : (
                <ul className="max-h-96 min-w-0 divide-y divide-border-light overflow-auto">
                  {items.slice(0, limit).map((f) => {
                    const path = f.path.replace(/^\/+/, '').split('/').map(encodeURIComponent).join('/')
                    const historical = snapshot || !url
                    const href = historical
                      ? f.size <= 4 * 1024 * 1024
                        ? `${API_BASE}/orgs/${encodeURIComponent(org)}/deployments/${encodeURIComponent(deployment)}/static-files/${path}`
                        : undefined
                      : `${url.replace(/\/$/, '')}/${path}`
                    return (
                      <li key={f.path} className="flex min-w-0 items-center gap-3 py-3 text-sm">
                        <div className="min-w-0 flex-1">
                          <p className="truncate font-mono text-xs text-title" title={f.path}>
                            {f.path}
                          </p>
                          <p className="truncate font-desc text-xs text-description">{f.content_type}</p>
                        </div>
                        <div className="text-right font-mono text-xs tabular-nums text-subtitle">
                          {fmtBytes(f.size)}
                          <p className="text-description">
                            {[f.br_size && `br ${fmtBytes(f.br_size)}`, f.gz_size && `gz ${fmtBytes(f.gz_size)}`]
                              .filter(Boolean)
                              .join(' · ')}
                          </p>
                        </div>
                        {href && (
                          <Button asChild variant="ghost" size="icon-lg">
                            <a
                              href={href}
                              title={historical ? w.download : t.service.open}
                              aria-label={historical ? w.download : t.service.open}
                              target="_blank"
                              rel="noreferrer"
                            >
                              <ArrowUpRight />
                            </a>
                          </Button>
                        )}
                      </li>
                    )
                  })}
                </ul>
              )}
              {items.length > limit && (
                <Button variant="outline" onClick={() => setLimit((n) => n + 100)}>
                  {w.more}
                </Button>
              )}
            </>
          ))}
      </Card>
    </section>
  )
}

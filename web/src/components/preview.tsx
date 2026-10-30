import * as React from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { ExternalLink, GitBranch, GitCommitHorizontal, GitFork, GitPullRequest, Link2, Moon, ShieldCheck, Sunrise } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { qk } from '@/lib/queries'
import type { Environment, List, Service } from '@/lib/types'
import { cn, shortSha } from '@/lib/utils'
import { relTime, useLang, useT, type Lang } from '@/i18n'
import type { Messages } from '@/i18n/zh'
import { toastError } from './shell'
import { EnvStatusBadge } from './common'
import { ConfirmDialog } from './confirm'
import { Badge } from './ui/badge'
import { Button } from './ui/button'
import { Card, Tile } from './ui/card'
import { toast } from './ui/feedback'
import { Tooltip } from './ui/menu'

// Older responses may omit capability_scope; the internal ID is still reserved.
function isResourceScope(e: Environment): boolean {
  return !!e.capability_scope || e.id.startsWith('env_resources_') || e.name.startsWith('env_resources_')
}

/** Production first, then live deployment previews newest PR first. */
export function visibleEnvs(envs: Environment[]): Environment[] {
  const prod = envs.filter((e) => e.kind === 'production' && !isResourceScope(e))
  const previews = envs
    .filter((e) => e.kind === 'preview' && e.status !== 'deleted' && !isResourceScope(e))
    .sort((a, b) => (b.pr_number ?? 0) - (a.pr_number ?? 0))
  return [...prod, ...previews]
}

/** Production, "PR #n", or the short DNS identity; legacy environments keep their name. */
export function envLabel(t: Messages, e: Environment): string {
  if (e.kind === 'production') return t.project.production
  if (e.pr_number) return t.project.previewOf(e.pr_number)
  return e.dns_code || (e.capability_scope || e.name.startsWith('env_resources_') ? t.project.previews : e.name)
}

export function envTone(e: Environment): 'ok' | 'warn' | 'neutral' {
  return e.status === 'pending_approval' ? 'warn' : e.status !== 'active' ? 'neutral' : 'ok'
}

/** The pull request on GitHub, when a service of the project is connected to a GitHub repository. */
export function pullRequestUrl(services: Pick<Service, 'source'>[], pr?: number): string | undefined {
  if (!pr) return undefined
  for (const s of services) {
    if (s.source.type !== 'git' || !s.source.github_repo_id) continue
    const m = /^https:\/\/github\.com\/([^/]+\/[^/]+?)(?:\.git)?\/?$/.exec(s.source.repo_url ?? '')
    if (m) return `https://github.com/${m[1]}/pull/${pr}`
  }
  return undefined
}

function host(url: string) {
  return url.replace(/^https?:\/\//, '')
}

/** Branch @sha, fork badge, last activity. */
export function PreviewFacts({ env, lang, t, className }: { env: Environment; lang: Lang; t: Messages; className?: string }) {
  return (
    <div className={cn('flex min-w-0 flex-wrap items-center gap-x-3.5 gap-y-1.5 font-desc text-sm text-description', className)}>
      {env.branch && (
        <span className="inline-flex min-w-0 items-center gap-1">
          <GitBranch className="size-3.5 shrink-0" />
          <span className="truncate font-mono text-xs text-subtitle">{env.branch}</span>
        </span>
      )}
      {env.head_sha && (
        <span className="inline-flex items-center gap-1 font-mono text-xs font-medium text-title" title={env.head_sha}>
          <GitCommitHorizontal className="size-3.5 shrink-0 text-description" />
          {shortSha(env.head_sha)}
        </span>
      )}
      {env.from_fork && (
        <Tooltip content={t.preview.forkHint}>
          <Badge tone="warn" tabIndex={0}>
            <GitFork />
            {t.preview.fork}
          </Badge>
        </Tooltip>
      )}
      {env.last_active && <span>{t.preview.lastActive(relTime(lang, env.last_active))}</span>}
    </div>
  )
}

function usePreviewActions(org: string, project: string, env: Environment) {
  const t = useT()
  const qc = useQueryClient()
  const patch = (updated: Environment) =>
    qc.setQueryData<List<Environment>>(qk.environments(org, project), (old) =>
      old ? { ...old, items: old.items.map((e) => (e.id === env.id ? { ...e, ...updated } : e)) } : old,
    )
  const refresh = () => {
    void qc.invalidateQueries({ queryKey: qk.environments(org, project) })
    void qc.invalidateQueries({ queryKey: qk.services(org, project) })
  }
  const approve = useMutation({
    // head_sha pins the commit the member looked at: a newer push in the meantime answers 409.
    mutationFn: () => api.approveEnvironment(org, env.id, env.head_sha),
    onSuccess: (u) => {
      patch(u)
      refresh()
      toast(t.preview.approved)
    },
    onError: (e) => {
      if (e instanceof ApiError && e.code === 'conflict') {
        toast(t.preview.approveStale, 'info')
        refresh()
      } else toastError(t, e)
    },
  })
  const wake = useMutation({
    mutationFn: () => env.status === 'archived' ? api.resumeEnvironment(org, env.id) : api.wakeEnvironment(org, env.id),
    onSuccess: (u) => {
      patch(u)
      refresh()
      toast(t.preview.waking)
    },
    onError: (e) => toastError(t, e),
  })
  return { approve, wake }
}

/**
 * The state of one preview environment and what a member can do about it. Used on the project
 * page (environment tab) and on the service page when a preview is selected.
 */
export function PreviewBanner({
  org,
  project,
  env,
  canWrite,
  prUrl,
  idleHours,
  onShare,
  className,
}: {
  org: string
  project: string
  env: Environment
  canWrite: boolean
  prUrl?: string
  idleHours?: number
  /** Opens the environment's share links (project page only). */
  onShare?: () => void
  className?: string
}) {
  const t = useT()
  const lang = useLang()
  const { approve, wake } = usePreviewActions(org, project, env)
  const [confirming, setConfirming] = React.useState(false)
  return (
    <Card className={cn('overflow-hidden', className)}>
      <div className="flex flex-col gap-3 p-4 sm:flex-row sm:items-center sm:justify-between">
        <div className="flex min-w-0 items-start gap-3">
          <Tile sm className="mt-0.5">
            <GitPullRequest />
          </Tile>
          <div className="flex min-w-0 flex-col gap-1">
            <div className="flex min-w-0 flex-wrap items-center gap-2">
              <span className="min-w-0 truncate text-md font-medium text-title" title={envLabel(t, env)}>
                {envLabel(t, env)}
              </span>
              <EnvStatusBadge status={env.status} />
            </div>
            <PreviewFacts env={env} lang={lang} t={t} />
          </div>
        </div>
        <div className="flex shrink-0 flex-wrap items-center gap-2">
          {onShare && (
            <Button size="sm" variant="outline" onClick={onShare}>
              <Link2 />
              {t.protection.share}
            </Button>
          )}
          {prUrl && (
            <Button size="sm" variant="outline" asChild>
              <a href={prUrl} target="_blank" rel="noreferrer">
                <GitPullRequest />
                {t.preview.openPr}
              </a>
            </Button>
          )}
          {env.url && env.status !== 'pending_approval' && (
            <Button size="sm" variant="secondary" asChild className="max-w-full">
              <a href={env.url} target="_blank" rel="noreferrer">
                <ExternalLink />
                <span className="truncate font-mono text-xs">{host(env.url)}</span>
              </a>
            </Button>
          )}
        </div>
      </div>

      {env.status === 'pending_approval' && (
        <div className="mx-4 mb-4 rounded-md border border-warning-border bg-warning-bg px-3 py-2.5">
          <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
            <div className="flex min-w-0 gap-2">
              <ShieldCheck className="mt-0.5 size-4 shrink-0 text-warning-fg" />
              <div className="min-w-0 text-base">
                <div className="font-medium text-warning-fg">{t.preview.forkWarnTitle}</div>
                <p className="mt-0.5 font-desc text-body">
                  {env.head_sha ? t.preview.forkWarnBody(shortSha(env.head_sha)) : t.preview.forkWarnBodyNoSha}
                </p>
              </div>
            </div>
            {canWrite && (
              <Button variant="primary" size="sm" className="shrink-0 self-start sm:self-center" onClick={() => setConfirming(true)}>
                <ShieldCheck />
                {t.project.approve}
              </Button>
            )}
          </div>
        </div>
      )}

      {['sleeping', 'archived', 'archiving'].includes(env.status) && (
        <div className="mx-4 mb-4 rounded-md border border-border-light bg-fill-weak px-3 py-2.5">
          <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
            <div className="flex min-w-0 gap-2">
              <Moon className="mt-0.5 size-4 shrink-0 text-description" />
              <div className="min-w-0 text-base">
                <div className="font-medium text-title">{env.status === 'archived' ? t.preview.archivedTitle : env.status === 'archiving' ? t.preview.archivingTitle : t.preview.sleepingTitle}</div>
                <p className="mt-0.5 font-desc text-body">{env.status === 'archived' ? t.preview.archivedBody : env.status === 'archiving' ? t.preview.archivingBody : t.preview.sleepingBody(idleHours || 24)}</p>
              </div>
            </div>
            {canWrite && env.status !== 'archiving' && (
              <Button size="sm" variant="primary" className="shrink-0 self-start sm:self-center" loading={wake.isPending} onClick={() => wake.mutate()}>
                {!wake.isPending && <Sunrise />}
                {env.status === 'archived' ? t.preview.resume : t.project.wake}
              </Button>
            )}
          </div>
        </div>
      )}

      <ConfirmDialog
        open={confirming}
        onOpenChange={setConfirming}
        title={t.preview.approveConfirmTitle(env.pr_number ?? 0, shortSha(env.head_sha))}
        body={t.preview.approveConfirmBody}
        confirmLabel={t.preview.approveConfirm}
        loading={approve.isPending}
        onConfirm={() => approve.mutate(undefined, { onSettled: () => setConfirming(false) })}
      />
    </Card>
  )
}

/** All previews of a project at a glance (shown under the production tab). */
export function PreviewList({
  envs,
  enabled,
  onSelect,
}: {
  envs: Environment[]
  enabled: boolean
  onSelect: (id: string) => void
}) {
  const t = useT()
  const lang = useLang()
  const previews = visibleEnvs(envs).filter((e) => e.kind === 'preview')
  if (!previews.length && !enabled) return null
  return (
    <section id="previews" className="flex scroll-mt-16 flex-col gap-3">
      <h2 className="flex items-baseline gap-2 text-lg font-medium text-title">
        {t.project.previews}
        <span className="text-sm font-medium tabular-nums text-description">{previews.length}</span>
      </h2>
      {previews.length === 0 ? (
        <p className="rounded-lg border border-dashed border-border bg-surface-medium px-4 py-8 text-center font-desc text-base text-description">
          {t.preview.noneYet}
        </p>
      ) : (
        <Card className="divide-y divide-border-light overflow-hidden">
          {previews.map((e) => (
            <div key={e.id} className="relative flex min-h-[52px] flex-col gap-2 px-4 py-3 transition-colors hover:bg-fill-weak sm:flex-row sm:items-center sm:gap-4">
              <button
                type="button"
                onClick={() => onSelect(e.id)}
                className="flex min-w-0 items-center gap-2 rounded-xs text-left after:absolute after:inset-0 focus-visible:shadow-none focus-visible:after:shadow-[inset_0_0_0_2px_var(--focus)] sm:w-28 sm:shrink-0"
              >
                <GitPullRequest className="size-3.5 shrink-0 text-description" />
                <span className="min-w-0 truncate text-base font-medium text-title" title={envLabel(t, e)}>{envLabel(t, e)}</span>
              </button>
              <PreviewFacts env={{ ...e, last_active: undefined }} lang={lang} t={t} className="min-w-0 flex-1" />
              <div className="flex min-w-0 items-center gap-3 sm:justify-end">
                <EnvStatusBadge status={e.status} />
                {e.url && e.status !== 'pending_approval' ? (
                  <a
                    href={e.url}
                    target="_blank"
                    rel="noreferrer"
                    className="relative z-10 inline-flex min-w-0 items-center gap-1 rounded-xs font-mono text-xs text-subtitle hover:text-title hover:underline hover:underline-offset-4"
                  >
                    <ExternalLink className="size-3 shrink-0" />
                    <span className="truncate sm:max-w-80">{host(e.url)}</span>
                  </a>
                ) : null}
                <span className="ml-auto shrink-0 whitespace-nowrap font-desc text-sm tabular-nums text-description sm:ml-0 sm:min-w-24 sm:text-right">{relTime(lang, e.last_active)}</span>
              </div>
            </div>
          ))}
        </Card>
      )}
    </section>
  )
}

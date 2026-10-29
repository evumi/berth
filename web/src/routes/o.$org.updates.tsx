import * as React from 'react'
import { createFileRoute } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  ArrowUpCircle,
  Check,
  CircleAlert,
  ExternalLink,
  KeyRound,
  Loader2,
  RefreshCw,
  Server,
  Settings2,
  ShieldAlert,
  ShieldCheck,
  Terminal,
  type LucideIcon,
} from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { secretInputProps } from '@/lib/form'
import { q, qk } from '@/lib/queries'
import type { NodeUpdateState, UpdateNode, UpdateStatus } from '@/lib/types'
import { cn, fmtBytes } from '@/lib/utils'
import { PANEL_STEPS, fmtVersion, isActive, parseNotes, restartPending, updateCheckState, updateErrorKey, validWindowTime } from '@/lib/updates'
import { errorText, fmtDateTime, relTime, useLang, useT } from '@/i18n'
import { toastError, useMe } from '@/components/shell'
import { GitUpdateAccessDetails, updateAppAccessQuery } from '@/components/git-update-access'
import { ErrorState, PageHeader } from '@/components/common'
import { useUpdatedPanelReload } from '@/components/app-recovery'
import { CodeBlock } from '@/components/code-block'
import { fencedLanguage } from '@/lib/highlight/types'
import { ConfirmDialog } from '@/components/confirm'
import { Badge } from '@/components/ui/badge'
import { Button, Spinner } from '@/components/ui/button'
import { Card, CardBody, CardFooter, CardHeader, Tile } from '@/components/ui/card'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Switch, Tooltip } from '@/components/ui/menu'
import { Checkbox, Field, Input, NativeSelect } from '@/components/ui/input'
import { Callout, EmptyState, Skeleton, toast } from '@/components/ui/feedback'

export const Route = createFileRoute('/o/$org/updates')({
  component: UpdatesPage,
})

function UpdatesPage() {
  const t = useT()
  const me = useMe()
  // Platform admins only: nobody else asks (they would get 403) or sees anything.
  const updates = useQuery({ ...q.updates(), enabled: me.platform_admin })
  const err = updates.error
  const forbidden = !me.platform_admin || (err instanceof ApiError && err.status === 403 && !updates.data)
  // 503: the panel runs without the update service; 404: an older panel without the route.
  const unavailable = err instanceof ApiError && (err.code === 'unavailable' || err.status === 404) && !updates.data

  return (
    <>
      <PageHeader title={t.updates.title} description={t.updates.subtitle} />
      {forbidden ? (
        <EmptyState icon={ArrowUpCircle} title={t.updates.forbidden} />
      ) : unavailable ? (
        <Card className="rounded-xl">
          <EmptyState icon={ArrowUpCircle} title={t.updates.unavailableTitle} body={t.updates.unavailableBody} />
        </Card>
      ) : updates.isPending ? (
        <Card className="p-5">
          <Skeleton className="h-4 w-48" />
          <Skeleton className="mt-4 h-10 w-full" />
          <Skeleton className="mt-3 h-24 w-full" />
        </Card>
      ) : !updates.data ? (
        <ErrorState error={err} onRetry={() => updates.refetch()} />
      ) : (
        <UpdatesBody s={updates.data} away={updates.isError} />
      )}
    </>
  )
}

function UpdatesBody({ s, away }: { s: UpdateStatus; away: boolean }) {
  const t = useT()
  useUpdatedPanelReload(s.current)
  const active = isActive(s.upgrade.state)
  // The panel answers again on the new version: whatever the cached state says, it restarted.
  const restarting = (away && (active || restartPending(s))) || restartPending(s)
  return (
    <div className="@container/updates flex min-w-0 flex-col gap-6" data-testid="updates">
      {(active || restarting || s.upgrade.state === 'failed' || s.upgrade.state === 'done') && (
        <ProgressCard s={s} restarting={restarting} />
      )}
      <VersionCard s={s} busy={active || restarting} />
      <NodesCard s={s} busy={active || restarting} />
      <LastResult s={s} />
      <div className="grid min-w-0 gap-6 @[64rem]/updates:grid-cols-2 @[64rem]/updates:items-start">
        <SettingsCard s={s} />
        <TokenCard s={s} />
      </div>
      <Callout title={t.updates.rollbackTitle}>{t.updates.rollbackNote}</Callout>
    </div>
  )
}

// ---------- version, notes, check and upgrade ----------

function VersionCard({ s, busy }: { s: UpdateStatus; busy: boolean }) {
  const t = useT()
  const lang = useLang()
  const qc = useQueryClient()
  const [confirming, setConfirming] = React.useState(false)
  const check = useMutation({
    mutationFn: api.checkUpdates,
    onSuccess: (r) => {
      qc.setQueryData(qk.updates, r)
      void qc.invalidateQueries({ queryKey: ['update-app-installations'] })
      if (updateCheckState(r) === 'error') toast(t.updates.errors[updateErrorKey(r.error_code)], 'danger')
      else toast(t.updates.checked)
    },
    onError: (e) => toastError(t, e),
  })
  const errKey = updateErrorKey(s.error_code)
  const checkState = updateCheckState(s)
  const latestBadge = s.dev ? null : checkState === 'error' ? (
    <Badge tone="warn">
      <CircleAlert />
      {t.updates.checkFailed}
    </Badge>
  ) : checkState === 'available' ? (
    <Badge tone="progress">{t.updates.available}</Badge>
  ) : checkState === 'publishing' ? (
    <Badge tone="warn">
      <Loader2 />
      {t.updates.publishing}
    </Badge>
  ) : checkState === 'current' ? (
    <Badge tone="ok">
      <Check />
      {t.updates.upToDate}
    </Badge>
  ) : null

  return (
    <Card className="rounded-xl">
      <CardHeader
        className="px-5 pt-5"
        icon={<ArrowUpCircle />}
        title={t.updates.title}
        description={
          s.checked_at
            ? t.updates.lastChecked(relTime(lang, s.checked_at)) + (s.next_check_at ? ` · ${t.updates.nextCheck(relTime(lang, s.next_check_at))}` : '')
            : t.updates.neverChecked
        }
        actions={
          <>
            <Button size="sm" variant="secondary" loading={check.isPending} disabled={busy} onClick={() => check.mutate()}>
              <RefreshCw />
              {t.updates.checkNow}
            </Button>
            {s.available && (
              <Button size="sm" variant="primary" disabled={busy} onClick={() => setConfirming(true)}>
                <ArrowUpCircle />
                {t.updates.upgradeTo(fmtVersion(s.latest))}
              </Button>
            )}
          </>
        }
      />
      <CardBody className={cn('grid min-w-0 gap-8 p-5', (s.available || s.publishing) && !s.dev && '@[56rem]/updates:grid-cols-[minmax(0,2fr)_minmax(0,3fr)]')}>
        <div className="flex min-w-0 flex-col gap-4">
          <dl className="flex min-w-0 flex-col divide-y divide-border-light" data-testid="update-versions">
            <VersionTile label={t.updates.current} value={fmtVersion(s.current)} badge={s.dev ? <Badge tone="warn">{t.updates.devBuild}</Badge> : null} />
            <VersionTile
              label={t.updates.latest}
              value={s.latest ? fmtVersion(s.latest) : t.updates.unknown}
              badge={
                <>
                  {latestBadge}
                  {s.latest && !s.dev && (s.available || s.publishing) && (
                    <Badge tone={s.signed ? 'ok' : 'warn'}>
                      {s.signed ? <ShieldCheck /> : <ShieldAlert />}
                      {s.signed ? t.updates.signed : t.updates.unsigned}
                    </Badge>
                  )}
                </>
              }
            />
          </dl>
          {s.dev && <Callout>{t.updates.devBuildHint}</Callout>}
          {s.publishing && !s.dev && <Callout tone="warn" title={t.updates.publishing}>{t.updates.publishingHint(fmtVersion(s.latest))}</Callout>}
          {checkState === 'error' && (
            <Callout
              tone="danger"
              title={t.updates.errors[errKey]}
            >
              {!errKey.startsWith('app_') && <span className="font-mono text-xs [overflow-wrap:anywhere]">{s.error}</span>}
              {(['token_missing', 'token_invalid', 'app_unavailable', 'app_ambiguous'].includes(errKey)) && (
                <div className="mt-2">
                  <Button size="sm" variant="outline" onClick={() => document.getElementById(errKey.startsWith('app_') ? 'upd-app-access' : 'upd-token')?.focus()}>
                    {errKey.startsWith('app_') ? t.updates.token.configureApp : t.updates.token.configure}
                  </Button>
                </div>
              )}
            </Callout>
          )}
          {s.available && !s.signed && <Callout tone="warn" title={t.updates.unsigned}>{t.updates.unsignedHint}</Callout>}
        </div>
        {(s.available || s.publishing) && !s.dev && (
          <section aria-label={t.updates.notes} className="flex min-w-0 flex-col gap-4">
            <div className="flex flex-wrap items-baseline justify-between gap-2">
              <h4 className="text-base font-medium text-title">
                {t.updates.notes} · <span className="font-mono">{fmtVersion(s.latest)}</span>
                {s.published_at && <span className="ml-2 font-desc text-sm font-normal text-description">{fmtDateTime(lang, s.published_at)}</span>}
              </h4>
              {s.release_url && /^https:\/\//.test(s.release_url) && (
                <a
                  href={s.release_url}
                  target="_blank"
                  rel="noopener noreferrer"
                  className="inline-flex items-center gap-1 text-sm text-subtitle underline decoration-border underline-offset-4 hover:text-title"
                >
                  {t.updates.viewRelease}
                  <ExternalLink className="size-3.5" />
                </a>
              )}
            </div>
            <ReleaseNotes text={s.notes} />
          </section>
        )}
      </CardBody>
      <UpgradeDialog s={s} open={confirming} onOpenChange={setConfirming} />
    </Card>
  )
}

function VersionTile({ label, value, badge }: { label: string; value: string; badge?: React.ReactNode }) {
  return (
    <div className="flex min-w-0 flex-wrap items-baseline justify-between gap-x-4 gap-y-2 py-4 first:pt-0 last:pb-0">
      <dt className="font-desc text-base text-description">{label}</dt>
      <dd className="flex min-w-0 flex-wrap items-center gap-2">
        <span title={value} className="min-w-0 truncate font-mono text-2xl font-medium text-title">{value}</span>
        {badge}
      </dd>
    </div>
  )
}

/** Release notes as plain text: headings, bullets and code blocks, never HTML. */
function ReleaseNotes({ text }: { text: string }) {
  const t = useT()
  const blocks = React.useMemo(() => parseNotes(text ?? ''), [text])
  if (!blocks.length) return <p className="font-desc text-sm text-description">{t.updates.noNotes}</p>
  return (
    <div className="min-w-0 max-h-[32rem] overflow-y-auto pr-2 scrollbar-thin" data-testid="release-notes">
      {blocks.map((b, i) =>
        b.kind === 'heading' ? (
          <h5 key={i} className="mb-2 mt-5 text-base font-medium text-title first:mt-0 [overflow-wrap:anywhere]">
            {b.text}
          </h5>
        ) : b.kind === 'item' ? (
          <div key={i} className="flex gap-2.5 py-1.5 font-desc text-sm text-body [overflow-wrap:anywhere]">
            <span className="mt-2 size-1 shrink-0 rounded-full bg-description" />
            <span className="min-w-0">{b.text}</span>
          </div>
        ) : b.kind === 'code' ? (
          <CodeBlock key={i} code={b.text} language={fencedLanguage(b.language)} copy={false} className="my-2" preClassName="text-xs" />
        ) : (
          <p key={i} className="my-1.5 whitespace-pre-line font-desc text-sm text-body [overflow-wrap:anywhere]">
            {b.text}
          </p>
        ),
      )}
    </div>
  )
}

function UpgradeDialog({ s, open, onOpenChange }: { s: UpdateStatus; open: boolean; onOpenChange: (v: boolean) => void }) {
  const t = useT()
  const qc = useQueryClient()
  const [ack, setAck] = React.useState(false)
  React.useEffect(() => {
    if (!open) setAck(false)
  }, [open])
  const start = useMutation({
    mutationFn: () => api.startUpgrade(s.latest, !s.signed && ack),
    onSuccess: (r) => {
      qc.setQueryData(qk.updates, r)
      onOpenChange(false)
    },
    onError: (e) => toastError(t, e),
  })
  const v = fmtVersion(s.latest)
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        title={t.updates.confirm.title(v)}
        description={t.updates.confirm.body}
        className="sm:max-w-lg"
        footer={
          <>
            <Button onClick={() => onOpenChange(false)}>{t.common.cancel}</Button>
            <Button variant="primary" loading={start.isPending} disabled={!s.signed && !ack} onClick={() => start.mutate()}>
              {t.updates.confirm.start}
            </Button>
          </>
        }
      >
        <div className="flex flex-col gap-4">
          <ol className="flex flex-col gap-2 font-desc text-sm text-subtitle">
            {t.updates.confirm.points.map((p, i) => (
              <li key={p} className="flex gap-2.5">
                <span className="grid size-5 shrink-0 place-items-center rounded-full bg-fill text-xs font-medium tabular-nums text-title">{i + 1}</span>
                <span className="min-w-0 pt-px">{p}</span>
              </li>
            ))}
          </ol>
          {!s.signed && (
            <Callout tone="warn" title={t.updates.confirm.unsignedTitle}>
              <p>{t.updates.unsignedHint}</p>
              <label className="mt-2 flex cursor-pointer items-center gap-2.5 text-base text-title">
                <Checkbox
                  type="checkbox"
                  checked={ack}
                  onChange={(e) => setAck(e.target.checked)}
                  className="size-4 shrink-0 accent-[var(--primary)]"
                  data-testid="unsigned-ack"
                />
                {t.updates.confirm.unsignedAck}
              </label>
            </Callout>
          )}
        </div>
      </DialogContent>
    </Dialog>
  )
}

// ---------- progress ----------

function ProgressCard({ s, restarting }: { s: UpdateStatus; restarting: boolean }) {
  const t = useT()
  const u = s.upgrade
  const target = fmtVersion(u.target || s.latest)
  const failed = u.state === 'failed'
  const done = u.state === 'done'
  const stepIdx = restarting ? PANEL_STEPS.indexOf('restarting') : PANEL_STEPS.indexOf(u.state as (typeof PANEL_STEPS)[number])
  const ag = u.agents
  const download = u.download
  const percent = download && download.total_bytes > 0 ? Math.min(100, Math.max(0, (download.received_bytes / download.total_bytes) * 100)) : null
  return (
    <Card data-testid="upgrade-progress" className="rounded-xl">
      <CardHeader
        className="px-5 pt-5"
        icon={failed ? <CircleAlert className="text-danger-fg" /> : done ? <Check className="text-success-fg" /> : <Spinner />}
        title={failed ? t.updates.failedTitle : done ? t.updates.doneTitle(target) : restarting ? t.updates.restarting : t.updates.progressTitle(target)}
        description={restarting ? t.updates.restartingHint : undefined}
      />
      <CardBody className="flex flex-col gap-4 px-5 pb-5 pt-4">
        <ol className="grid gap-2 @[48rem]/updates:grid-cols-2 @[80rem]/updates:grid-cols-3" aria-label={t.updates.progressTitle(target)}>
          {PANEL_STEPS.map((step, i) => {
            const state = done ? 'done' : failed ? (i < stepIdx ? 'done' : 'idle') : i < stepIdx ? 'done' : i === stepIdx ? 'now' : 'idle'
            const label = t.updates.steps[step]
            return (
              <li
                key={step}
                aria-current={state === 'now' ? 'step' : undefined}
                className={cn(
                  'flex min-w-0 items-center gap-3 rounded-lg px-4 py-4 text-sm',
                  state === 'done' && 'bg-success-bg text-success-fg',
                  state === 'now' && 'bg-info-bg font-medium text-info-fg',
                  state === 'idle' && 'bg-fill-weak text-description',
                )}
              >
                <span className="grid size-4 shrink-0 place-items-center [&_svg]:size-3.5">
                  {state === 'done' ? <Check /> : state === 'now' ? <Spinner className="size-3.5" /> : <span className="text-xs tabular-nums">{i + 1}</span>}
                </span>
                <span className="min-w-0">{label}</span>
              </li>
            )
          })}
        </ol>
        {download && (u.state === 'downloading' || failed) && (
          <div className="flex min-w-0 flex-col gap-2" data-testid="download-progress">
            <div className="flex flex-wrap items-baseline justify-between gap-x-4 gap-y-1 text-sm">
              <span className="min-w-0 break-all font-mono text-xs text-subtitle">{download.asset}</span>
              <span className="tabular-nums text-description">
                {fmtBytes(download.received_bytes)}{download.total_bytes > 0 && ` / ${fmtBytes(download.total_bytes)}`}
                {percent !== null && ` · ${percent.toFixed(1)}%`}
              </span>
            </div>
            <div className="h-1.5 overflow-hidden rounded-full bg-fill" role="progressbar" aria-label={t.updates.downloadProgress} aria-valuemin={0} aria-valuemax={100} aria-valuenow={percent ?? undefined}>
              <div className={cn('h-full rounded-full transition-[width] duration-300', failed ? 'bg-danger' : 'bg-primary')} style={{ width: `${percent ?? 0}%` }} />
            </div>
            <div className="flex flex-wrap justify-between gap-2 text-xs text-description">
              <span>{failed ? t.updates.downloadStopped : download.bytes_per_second > 0 ? `${fmtBytes(download.bytes_per_second)}/s` : t.updates.downloadConnecting}</span>
              {download.attempt > 1 && <span>{t.updates.downloadRetry(download.attempt)}</span>}
            </div>
            {!failed && <p className="text-xs text-description">{t.updates.downloadHint}</p>}
          </div>
        )}
        {ag && ag.total > 0 && (
          <div className="flex flex-col gap-1.5">
            <div className="flex flex-wrap items-baseline justify-between gap-2 font-desc text-sm text-subtitle">
              <span>{t.updates.agentsProgress(ag.done, ag.total)}</span>
              {ag.node && !failed && <span className="font-mono text-xs">{t.updates.agentsNow(ag.node)}</span>}
            </div>
            <div className="h-1.5 overflow-hidden rounded-full bg-fill" role="progressbar" aria-valuemin={0} aria-valuemax={ag.total} aria-valuenow={ag.done}>
              <div
                className={cn('h-full rounded-full transition-[width] duration-300', ag.failed ? 'bg-danger' : 'bg-success')}
                style={{ width: `${Math.round((ag.done / Math.max(1, ag.total)) * 100)}%` }}
              />
            </div>
          </div>
        )}
        {failed && u.error && (
          <Callout tone="danger" title={t.updates.failedTitle}>
            <span className="font-mono text-xs [overflow-wrap:anywhere]">{u.error}</span>
          </Callout>
        )}
      </CardBody>
    </Card>
  )
}

function LastResult({ s }: { s: UpdateStatus }) {
  const t = useT()
  const lang = useLang()
  const r = s.last_result
  if (!r) return null
  // A fresh success is already shown by the progress card.
  if (r.ok && (s.upgrade.state === 'done' || isActive(s.upgrade.state))) return null
  const at = fmtDateTime(lang, r.at)
  const from = fmtVersion(r.from)
  const to = fmtVersion(r.to)
  return (
    <Card className="rounded-xl">
      <CardHeader className="px-5 pt-5" title={t.capabilityViews.lastUpgrade} />
      <CardBody className="p-5">
        {r.ok ? (
          <Callout tone="ok">{t.updates.lastOk(from, to, at)}</Callout>
        ) : (
          <Callout tone={r.rolled_back ? 'warn' : 'danger'} title={r.rolled_back ? t.updates.lastRolledBack(from, to, at) : t.updates.lastFailed(from, to, at)}>
            {r.error && <span className="font-mono text-xs [overflow-wrap:anywhere]">{r.error}</span>}
          </Callout>
        )}
      </CardBody>
    </Card>
  )
}

// ---------- nodes ----------

const stateTone: Record<NodeUpdateState, 'ok' | 'progress' | 'warn' | 'danger' | 'neutral'> = {
  current: 'ok',
  pending: 'progress',
  updating: 'progress',
  failed: 'danger',
  manual: 'warn',
  offline: 'neutral',
}

function NodeUpdateBadge({ n }: { n: UpdateNode }) {
  const t = useT()
  return (
    <Tooltip content={n.update === 'failed' && n.error ? n.error : t.updates.nodes.hints[n.update]}>
      <Badge tone={stateTone[n.update]} tabIndex={0} data-testid={`node-update-${n.id}`}>
        {n.update === 'updating' && <Loader2 className="animate-spin" />}
        {t.updates.nodes.states[n.update]}
      </Badge>
    </Tooltip>
  )
}

function NodesCard({ s, busy }: { s: UpdateStatus; busy: boolean }) {
  const t = useT()
  const qc = useQueryClient()
  const roll = useMutation({
    mutationFn: (ids?: string[]) => api.updateAgents(ids),
    onSuccess: (r) => {
      qc.setQueryData(qk.updates, r)
      toast(t.updates.nodes.started)
    },
    onError: (e) => toastError(t, e),
  })
  const nodes = s.nodes ?? []
  const upgradable = nodes.filter((n) => n.update === 'pending' || n.update === 'failed')
  const allCurrent = nodes.length > 0 && nodes.every((n) => n.update === 'current')
  return (
    <Card className="rounded-xl">
      <CardHeader
        className="px-5 pt-5"
        icon={<Server />}
        title={t.updates.nodes.title}
        description={t.updates.nodes.description}
        actions={
          upgradable.length > 0 && (
            <Button size="sm" variant="secondary" disabled={busy} loading={roll.isPending && roll.variables === undefined} onClick={() => roll.mutate(undefined)}>
              <ArrowUpCircle />
              {t.updates.nodes.upgradeAll}
            </Button>
          )
        }
      />
      <CardBody className="px-5 pb-5 pt-4">
        {nodes.length === 0 ? (
          <p className="font-desc text-sm text-description">{t.updates.nodes.none}</p>
        ) : (
          <>
            {allCurrent && <p className="mb-3 font-desc text-sm text-description">{t.updates.nodes.allCurrent}</p>}
            <ul className="flex min-w-0 flex-col divide-y divide-border-light" data-testid="update-nodes">
              {nodes.map((n) => (
                <li key={n.id} className="flex flex-col gap-2 px-3 py-3">
                  <div className="flex flex-wrap items-center gap-x-3 gap-y-2">
                    <Tile sm>
                      <Server />
                    </Tile>
                    <div className="flex min-w-0 flex-1 flex-wrap items-center gap-x-2 gap-y-1">
                      <span title={n.name} className="min-w-0 truncate font-mono text-sm font-medium text-title">{n.name}</span>
                      {n.ingress && <Badge tone="accent">{t.updates.nodes.ingress}</Badge>}
                      <span title={fmtVersion(n.version)} className="min-w-0 truncate font-mono text-xs text-description">{fmtVersion(n.version)}</span>
                    </div>
                    <div className="flex items-center gap-2">
                      <NodeUpdateBadge n={n} />
                      {(n.update === 'pending' || n.update === 'failed') && (
                        <Button
                          size="xs"
                          variant="outline"
                          disabled={busy || roll.isPending}
                          aria-label={t.updates.nodes.upgradeOneLabel(n.name)}
                          onClick={() => roll.mutate([n.id])}
                        >
                          {t.updates.nodes.upgradeOne}
                        </Button>
                      )}
                    </div>
                  </div>
                  {n.update === 'failed' && n.error && <p className="font-mono text-xs text-danger-fg [overflow-wrap:anywhere]">{n.error}</p>}
                  {n.update === 'manual' && n.manual_command && <ManualCommand command={n.manual_command} />}
                </li>
              ))}
            </ul>
          </>
        )}
      </CardBody>
    </Card>
  )
}

function ManualCommand({ command }: { command: string }) {
  const t = useT()
  return (
    <CodeBlock
      code={command}
      language="bash"
      tone="terminal"
      wrap
      copyLabel={t.common.copy}
      label={
        <>
          <Terminal />
          {t.updates.nodes.manualCommand}
        </>
      }
    />
  )
}

// ---------- settings and token ----------

function SettingRow({ icon: Icon, title, hint, control }: { icon?: LucideIcon; title: string; hint: string; control: React.ReactNode }) {
  return (
    <label className="flex cursor-pointer items-start justify-between gap-4 border-t border-border-light py-4">
      <span className="min-w-0">
        <span className="flex items-center gap-1.5 text-base font-medium text-title">
          {Icon && <Icon className="size-4 text-description" />}
          {title}
        </span>
        <span className="mt-0.5 block font-desc text-sm text-description">{hint}</span>
      </span>
      {control}
    </label>
  )
}

function SettingsCard({ s }: { s: UpdateStatus }) {
  const t = useT()
  const qc = useQueryClient()
  const [start, setStart] = React.useState(s.settings.window_start)
  const [end, setEnd] = React.useState(s.settings.window_end)
  React.useEffect(() => {
    setStart(s.settings.window_start)
    setEnd(s.settings.window_end)
  }, [s.settings.window_start, s.settings.window_end])
  const save = useMutation({
    mutationFn: api.patchUpdateSettings,
    onSuccess: (r) => {
      qc.setQueryData(qk.updates, r)
      toast(t.updates.settings.saved)
    },
    onError: (e) => {
      if (!(e instanceof ApiError && e.field?.startsWith('window_'))) toastError(t, e)
    },
  })
  const serverErr = (f: string) => (save.error instanceof ApiError && save.error.field === f ? errorText(t, save.error) : undefined)
  const startOk = validWindowTime(start)
  const endOk = validWindowTime(end)
  const dirty = start.trim() !== s.settings.window_start || end.trim() !== s.settings.window_end
  return (
    <Card className="flex min-w-0 flex-col rounded-xl">
      <CardHeader className="px-5 pt-5" icon={<Settings2 />} title={t.updates.settings.title} description={t.updates.settings.description} />
      <CardBody className="flex flex-1 flex-col gap-3 px-5 pb-5 pt-4">
        <Field label={t.updates.settings.repo} hint={t.updates.settings.repoHint}>
          <div className="truncate rounded-md border border-border-light bg-fill-weak px-3 py-2 font-mono text-sm text-subtitle">{s.settings.repo || '—'}</div>
        </Field>
        <SettingRow
          title={t.updates.settings.auto}
          hint={t.updates.settings.autoHint}
          control={
            <Switch
              checked={s.settings.auto_upgrade}
              disabled={save.isPending}
              onCheckedChange={(v) => save.mutate({ auto_upgrade: v })}
              aria-label={t.updates.settings.auto}
            />
          }
        />
        <form
          className="flex flex-col gap-3 border-t border-border-light py-4"
          onSubmit={(e) => {
            e.preventDefault()
            if (startOk && endOk && dirty) save.mutate({ window_start: start.trim(), window_end: end.trim() })
          }}
        >
          <div className="text-base font-medium text-title">{t.updates.settings.window}</div>
          <div className="flex flex-wrap items-start gap-3">
            <Field label={t.updates.settings.windowStart} htmlFor="upd-win-start" error={!startOk ? t.updates.settings.windowInvalid : serverErr('window_start')}>
              <Input
                id="upd-win-start"
                className="w-28 font-mono"
                inputMode="numeric"
                placeholder="03:00"
                value={start}
                aria-invalid={!startOk || undefined}
                onChange={(e) => setStart(e.target.value)}
              />
            </Field>
            <Field label={t.updates.settings.windowEnd} htmlFor="upd-win-end" error={!endOk ? t.updates.settings.windowInvalid : serverErr('window_end')}>
              <Input
                id="upd-win-end"
                className="w-28 font-mono"
                inputMode="numeric"
                placeholder="05:00"
                value={end}
                aria-invalid={!endOk || undefined}
                onChange={(e) => setEnd(e.target.value)}
              />
            </Field>
            <Button type="submit" size="md" className="sm:mt-6" disabled={!dirty || !startOk || !endOk} loading={save.isPending && !!save.variables?.window_start}>
              {t.common.save}
            </Button>
          </div>
          <p className="font-desc text-xs text-description">{t.updates.settings.windowHint}</p>
        </form>
        <SettingRow
          title={t.updates.settings.prerelease}
          hint={t.updates.settings.prereleaseHint}
          control={
            <Switch
              checked={s.settings.prerelease}
              disabled={save.isPending}
              onCheckedChange={(v) => save.mutate({ prerelease: v })}
              aria-label={t.updates.settings.prerelease}
            />
          }
        />
      </CardBody>
    </Card>
  )
}

function TokenCard({ s }: { s: UpdateStatus }) {
  const t = useT()
  const qc = useQueryClient()
  const [value, setValue] = React.useState('')
  const [clearing, setClearing] = React.useState(false)
  const recheck = async () => {
    try {
      const result = await api.checkUpdates()
      qc.setQueryData(qk.updates, result)
      if (updateCheckState(result) === 'error') toast(t.updates.errors[updateErrorKey(result.error_code)], 'danger')
    } catch (e) {
      toastError(t, e)
    }
  }
  const set = useMutation({
    mutationFn: (token: string) => api.setUpdateToken(token),
    // Holds the token: never kept in the mutation cache.
    gcTime: 0,
    onSuccess: async (r) => {
      qc.setQueryData(qk.updates, r)
      setValue('')
      toast(t.updates.token.saved)
      await recheck()
    },
    onError: (e) => {
      if (!(e instanceof ApiError && e.field === 'token')) toastError(t, e)
    },
  })
  const clear = useMutation({
    mutationFn: api.clearUpdateToken,
    onSuccess: async (r) => {
      qc.setQueryData(qk.updates, r)
      setClearing(false)
      toast(t.updates.token.cleared)
      await recheck()
    },
    onError: (e) => toastError(t, e),
  })
  const st = s.settings
  const fieldErr = set.error instanceof ApiError && set.error.field === 'token' ? t.updates.token.invalid : undefined
  const savedHere = st.token_set && st.token_source === 'settings'
  const installations = useQuery(updateAppAccessQuery())
  const chooseApp = useMutation({
    mutationFn: (id: number) => api.patchUpdateSettings({ app_installation_id: id }),
    onSuccess: async (r) => {
      qc.setQueryData(qk.updates, r)
      await recheck()
    },
    onError: (e) => toastError(t, e),
  })
  const choices = installations.data
  const selectedApp = st.app_installation_id || 0
  const savedAppMissing = selectedApp > 0 && !choices?.items.some((i) => i.installation_id === selectedApp)
  return (
    <Card className="flex min-w-0 flex-col rounded-xl">
      <CardHeader
        className="px-5 pt-5"
        icon={<KeyRound />}
        title={
          <span className="inline-flex flex-wrap items-center gap-2">
            {t.updates.token.title}
            {st.token_set ? (
              <Badge tone="ok">{st.token_source === 'app' ? t.updates.token.sourceApp : st.token_source === 'env' ? t.updates.token.sourceEnv : t.updates.token.sourceSettings}</Badge>
            ) : (
              <Badge tone="warn">{t.updates.token.none}</Badge>
            )}
          </span>
        }
        description={t.updates.token.description}
      />
      <CardBody id="upd-app-access" tabIndex={-1} className="flex flex-col gap-3 rounded-md px-5 pt-4 focus-visible:outline-2 focus-visible:outline-focus">
        {st.token_source === 'app' && <Callout tone="ok">{t.updates.token.usingApp(st.app_account || '', st.app_selected_installation_id || 0)}</Callout>}
        <Field label={t.updates.token.appLabel} htmlFor="upd-app" hint={t.updates.token.appHint}>
          <NativeSelect id="upd-app" value={selectedApp} disabled={chooseApp.isPending || installations.isPending || !!installations.error} aria-busy={installations.isPending} onChange={(e) => { if (!installations.isPending) chooseApp.mutate(Number(e.target.value)) }}>
            <option value={0}>{t.updates.token.appAuto}</option>
            {savedAppMissing && <option value={selectedApp}>{t.updates.token.appMissing(selectedApp)}</option>}
            {choices?.items.map((i) => <option key={i.installation_id} value={i.installation_id}>{i.account} · #{i.installation_id}</option>)}
          </NativeSelect>
        </Field>
        {installations.error && <Callout tone="warn">{errorText(t, installations.error)}</Callout>}
        {choices && <GitUpdateAccessDetails access={choices} repo={s.settings.repo} />}
        <div className="flex flex-wrap items-center gap-3">
          {choices?.org_id && <a href={`/o/${choices.org_id}/settings/git`} className="text-sm text-subtitle underline underline-offset-4">{t.updates.token.appManage}</a>}
          <Button size="sm" variant="ghost" loading={installations.isFetching} onClick={() => void installations.refetch()}>{t.updates.token.appRefresh}</Button>
        </div>
      </CardBody>
      <form
        className="flex flex-1 flex-col"
        onSubmit={(e) => {
          e.preventDefault()
          if (value.trim()) set.mutate(value.trim())
        }}
      >
        <CardBody className="flex flex-1 flex-col gap-3 px-5 pb-5 pt-4">
          <Field
            label={t.updates.token.label}
            htmlFor="upd-token"
            error={fieldErr}
            hint={savedHere && st.token_last4 ? t.updates.token.keep(st.token_last4) : st.token_source === 'env' ? t.updates.token.fromEnv : t.updates.token.optional}
          >
            <Input
              id="upd-token"
              type="password"
              className="font-mono"
              placeholder={savedHere && st.token_last4 ? `••••${st.token_last4}` : t.updates.token.placeholder}
              value={value}
              spellCheck={false}
              aria-invalid={!!fieldErr || undefined}
              onChange={(e) => {
                setValue(e.target.value)
                if (set.error) set.reset()
              }}
              {...secretInputProps}
            />
          </Field>
        </CardBody>
        <CardFooter className="px-5">
          {savedHere && (
            <Button type="button" variant="danger-ghost" className="mr-auto" onClick={() => setClearing(true)}>
              {t.updates.token.clear}
            </Button>
          )}
          <Button type="submit" variant="primary" disabled={!value.trim()} loading={set.isPending}>
            {savedHere ? t.updates.token.replace : t.updates.token.save}
          </Button>
        </CardFooter>
      </form>
      <ConfirmDialog
        open={clearing}
        onOpenChange={setClearing}
        title={t.updates.token.clearTitle}
        body={t.updates.token.clearBody}
        danger
        confirmLabel={t.updates.token.clear}
        loading={clear.isPending}
        onConfirm={() => clear.mutate()}
      />
    </Card>
  )
}

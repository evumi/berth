import { Checkbox } from '@/components/ui/input'
import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { GitPullRequest, Link2, PanelBottom, Search, ShieldCheck } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { Environment, Project, ProjectProtection, ProjectToolbar } from '@/lib/types'
import { envProtected, protectionOf, toolbarOf } from '@/lib/protection'
import { cn } from '@/lib/utils'
import { useT } from '@/i18n'
import { toastError } from './shell'
import { Dot } from './common'
import { envLabel } from './preview'
import { ShareLinksDialog } from './share-links'
import { Badge } from './ui/badge'
import { Button } from './ui/button'
import { Card, CardBody, CardHeader } from './ui/card'
import { Skeleton } from './ui/feedback'
import { Switch } from './ui/menu'

// Settings sections, like the org settings: a bordered card with a title and a description, the
// fields, and an optional footer bar with a hint on the left and the action on the right.
export const SEC_HEAD = 'px-5 pt-5 max-sm:px-4 max-sm:pt-4'
export const SEC_BODY = 'px-5 pb-5 max-sm:px-4 max-sm:pb-4'
export const SEC_FOOT = 'min-h-14 justify-between rounded-b-lg bg-fill-weak px-5 py-3 max-sm:px-4'

/** Optimistic project PATCH: the cache flips at once and rolls back on error. */
export function useProjectPatch(org: string, project: string) {
  const t = useT()
  const qc = useQueryClient()
  const key = qk.project(org, project)
  type Patch = Parameters<typeof api.updateProject>[2]
  return useMutation({
    mutationFn: (b: Patch) => api.updateProject(org, project, b),
    onMutate: async (b) => {
      await qc.cancelQueries({ queryKey: key })
      const prev = qc.getQueryData<Project>(key)
      qc.setQueryData<Project>(key, (p) =>
        p
          ? {
              ...p,
              ...(b.previews_enabled !== undefined && { previews_enabled: b.previews_enabled }),
              protection: { ...protectionOf(p), ...b.protection },
              toolbar: { ...toolbarOf(p), ...b.toolbar },
            }
          : p,
      )
      return { prev }
    },
    onError: (e, _b, ctx) => {
      if (ctx?.prev) qc.setQueryData(key, ctx.prev)
      toastError(t, e)
    },
    onSettled: () => {
      void qc.invalidateQueries({ queryKey: key })
      void qc.invalidateQueries({ queryKey: qk.projects(org) })
    },
  })
}

/** A label + hint on the left, a switch on the right; the whole row is the label. */
export function SwitchRow({
  id,
  label,
  hint,
  warn,
  checked,
  disabled,
  onChange,
  className,
}: {
  id: string
  label: React.ReactNode
  hint?: React.ReactNode
  warn?: React.ReactNode
  checked: boolean
  disabled?: boolean
  onChange: (v: boolean) => void
  className?: string
}) {
  return (
    <div className={cn('flex items-start justify-between gap-4', className)}>
      <div className="min-w-0">
        <label htmlFor={id} className="text-base font-medium text-title">
          {label}
        </label>
        {hint && <p className="mt-0.5 font-desc text-sm text-description">{hint}</p>}
        {warn && <p className="mt-0.5 font-desc text-sm text-warning-fg">{warn}</p>}
      </div>
      <Switch id={id} checked={checked} disabled={disabled} onCheckedChange={onChange} aria-label={typeof label === 'string' ? label : undefined} className="mt-0.5 shrink-0" />
    </div>
  )
}

type ProtectionPatch = { protection?: Partial<ProjectProtection>; toolbar?: Partial<ProjectToolbar> }

/** Deployment protection and the preview toolbar. Switches save at once. */
export function ProtectionCards({ org, project, canWrite }: { org: string; project: Project; canWrite: boolean }) {
  const t = useT()
  const patch = useProjectPatch(org, project.id)
  const pr = protectionOf(project)
  const tb = toolbarOf(project)
  const set = (b: ProtectionPatch) => patch.mutate(b)
  const rows = 'divide-y divide-border-light rounded-lg border border-border-light [&>*]:px-3.5 [&>*]:py-3'
  return (
    <>
      <Card>
        <CardHeader className={SEC_HEAD} icon={<ShieldCheck />} title={t.protection.title} description={t.protection.hint} />
        <CardBody className={SEC_BODY}>
          <div className={rows}>
            <SwitchRow id="p-protect-previews" label={t.protection.previews} hint={t.protection.previewsHint} checked={pr.previews} disabled={!canWrite} onChange={(v) => set({ protection: { previews: v } })} />
            <SwitchRow id="p-protect-production" label={t.protection.production} hint={t.protection.productionHint} checked={pr.production} disabled={!canWrite} onChange={(v) => set({ protection: { production: v } })} />
            <SwitchRow id="p-forward-user" label={t.protection.forwardUser} hint={t.protection.forwardUserHint} checked={pr.forward_user} disabled={!canWrite} onChange={(v) => set({ protection: { forward_user: v } })} />
          </div>
        </CardBody>
      </Card>
      <Card>
        <CardHeader className={SEC_HEAD} icon={<PanelBottom />} title={t.protection.toolbarTitle} description={t.protection.toolbarHint} />
        <CardBody className={SEC_BODY}>
          <div className={rows}>
            <SwitchRow id="p-toolbar-previews" label={t.protection.toolbarPreviews} checked={tb.previews} disabled={!canWrite} onChange={(v) => set({ toolbar: { previews: v } })} />
            <SwitchRow id="p-toolbar-production" label={t.protection.toolbarProduction} checked={tb.production} disabled={!canWrite} onChange={(v) => set({ toolbar: { production: v } })} />
          </div>
        </CardBody>
      </Card>
    </>
  )
}

/** Share links, per environment: each row opens the environment's share links dialog. */
export function ShareLinksCard({ org, project, envs, canWrite }: { org: string; project: Project; envs: Environment[]; canWrite: boolean }) {
  const t = useT()
  const [open, setOpen] = React.useState<Environment>()
  return (
    <Card>
      <CardHeader className={SEC_HEAD} icon={<Link2 />} title={t.projectSettings.shareTitle} description={t.projectSettings.shareHint} />
      <CardBody className={SEC_BODY}>
        {envs.length === 0 ? (
          <p className="rounded-lg border border-dashed border-border px-3 py-4 text-center font-desc text-sm text-description">{t.projectSettings.shareEmpty}</p>
        ) : (
          <ul className="divide-y divide-border-light rounded-lg border border-border-light" data-testid="share-link-envs">
            {envs.map((e) => {
              const prot = envProtected(project, e)
              return (
                <li key={e.id} className="flex items-center gap-3 px-3.5 py-2.5">
                  {e.kind === 'production' ? <Dot tone="ok" className="mx-[3px]" /> : <GitPullRequest className="size-3.5 shrink-0 text-description" aria-hidden />}
                  <span className="min-w-0 flex-1 truncate text-base font-medium text-title">{envLabel(t, e)}</span>
                  <Badge tone={prot ? 'ok' : 'outline'} className="max-sm:hidden">
                    {prot ? t.projectSettings.shareProtected : t.projectSettings.shareOpen}
                  </Badge>
                  <Button size="sm" variant="outline" className="shrink-0" onClick={() => setOpen(e)} aria-label={`${t.projectSettings.shareManage}: ${envLabel(t, e)}`}>
                    {t.projectSettings.shareManage}
                  </Button>
                </li>
              )
            })}
          </ul>
        )}
      </CardBody>
      {open && (
        <ShareLinksDialog
          org={org}
          envId={open.id}
          envLabel={envLabel(t, open)}
          isProtected={envProtected(project, open)}
          canWrite={canWrite}
          open={!!open}
          onOpenChange={(v) => !v && setOpen(undefined)}
        />
      )}
    </Card>
  )
}

/**
 * Which production variable keys new previews get (rule 7: nothing by default). Only keys are
 * listed; values never reach the browser, the server copies them.
 */
export function PreviewCopyKeys({
  org,
  prodEnvId,
  value,
  onChange,
  disabled,
}: {
  org: string
  prodEnvId?: string
  value: string[]
  onChange: (keys: string[]) => void
  disabled?: boolean
}) {
  const t = useT()
  const vars = useQuery({ ...q.variables(org, prodEnvId ?? ''), enabled: !!prodEnvId })
  const [filter, setFilter] = React.useState('')
  const prodKeys = React.useMemo(() => [...new Set((vars.data?.items ?? []).map((v) => v.key))].sort(), [vars.data])
  const missing = value.filter((k) => !prodKeys.includes(k))
  const all = [...prodKeys, ...missing]
  const needle = filter.trim().toLowerCase()
  const shown = needle ? all.filter((k) => k.toLowerCase().includes(needle)) : all
  const toggle = (k: string, on: boolean) => onChange(on ? [...new Set([...value, k])].sort() : value.filter((x) => x !== k))
  return (
    <div className="flex flex-col gap-2">
      <div>
        <div className="flex items-baseline justify-between gap-3">
          <span className="text-base font-medium text-title">{t.project.copyKeys}</span>
          <span className="shrink-0 text-xs text-description tabular-nums">{t.project.copyKeysCount(value.length)}</span>
        </div>
        <p className="mt-0.5 font-desc text-sm text-description">{t.project.copyKeysHint}</p>
      </div>
      {vars.isPending && prodEnvId ? (
        <div className="flex flex-col gap-2 rounded-lg border border-border-light bg-fill-weak p-3">
          <Skeleton className="h-4 w-40" />
          <Skeleton className="h-4 w-32" />
        </div>
      ) : all.length === 0 ? (
        <p className="rounded-lg border border-dashed border-border px-3 py-4 text-center font-desc text-sm text-description">{t.project.copyKeysEmpty}</p>
      ) : (
        <div className="overflow-hidden rounded-lg border border-border-light">
          {all.length > 6 && (
            <div className="relative border-b border-border-light">
              <Search className="pointer-events-none absolute left-3.5 top-1/2 size-3.5 -translate-y-1/2 text-helper" />
              <input
                value={filter}
                onChange={(e) => setFilter(e.target.value)}
                placeholder={t.project.copyKeysFilter}
                aria-label={t.project.copyKeysFilter}
                className="h-10 w-full bg-transparent pl-9 pr-3 font-mono text-sm text-title outline-none placeholder:font-sans placeholder:text-helper focus-visible:shadow-[inset_0_0_0_2px_var(--focus)]"
              />
            </div>
          )}
          <ul className="max-h-56 divide-y divide-border-light overflow-y-auto scrollbar-thin">
            {shown.map((k) => {
              const on = value.includes(k)
              const gone = !prodKeys.includes(k)
              return (
                <li key={k}>
                  <label className={cn('flex min-h-10 cursor-pointer items-center gap-3 px-3.5 py-2 hover:bg-fill-weak', disabled && 'cursor-not-allowed opacity-60')}>
                    <Checkbox type="checkbox" checked={on} disabled={disabled} onChange={(e) => toggle(k, e.target.checked)} className="size-4 shrink-0 accent-primary" />
                    <span className="min-w-0 flex-1 truncate font-mono text-sm text-title">{k}</span>
                    {gone && <Badge tone="warn">{t.project.copyKeysMissing}</Badge>}
                  </label>
                </li>
              )
            })}
            {shown.length === 0 && <li className="px-3 py-3 text-center font-desc text-sm text-description">{t.logs.noMatch}</li>}
          </ul>
        </div>
      )}
    </div>
  )
}


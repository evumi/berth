import * as React from 'react'
import { createFileRoute, useNavigate } from '@tanstack/react-router'
import { useForm, useStore } from '@tanstack/react-form'
import { useMutation, useQueryClient, useSuspenseQuery } from '@tanstack/react-query'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { Org } from '@/lib/types'
import { fieldError } from '@/lib/form'
import { cn } from '@/lib/utils'
import { useT } from '@/i18n'
import { can, toastError, useMe, useOrgRole } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardFooter, CardHeader } from '@/components/ui/card'
import { Field, Input } from '@/components/ui/input'
import { Callout, toast } from '@/components/ui/feedback'
import { Switch } from '@/components/ui/menu'
import { GitHubCard, type GitHubReturn } from '@/components/github'
import { QuotaUsage } from '@/components/quota'

// Settings sections: a bordered card with a title, a description, the fields, and a footer bar
// with a hint on the left and the action on the right.
const SEC_HEAD = 'px-5 pt-5'
const SEC_BODY = 'px-5 pb-5'
const SEC_FOOT = 'min-h-14 justify-between rounded-b-lg bg-fill-weak px-5 py-3'

export interface SettingsSearch {
  /** Set by the panel's GitHub setup redirect (docs/API.md "GitHub"). */
  github?: 'connected' | 'error'
  reason?: string
}

export const Route = createFileRoute('/o/$org/settings/')({
  validateSearch: (s: Record<string, unknown>): SettingsSearch => ({
    ...(s.github === 'connected' || s.github === 'error' ? { github: s.github } : {}),
    ...(typeof s.reason === 'string' && s.reason ? { reason: s.reason.slice(0, 64) } : {}),
  }),
  loader: ({ context, params }) => context.queryClient.ensureQueryData(q.org(params.org)),
  ...pageDefaults,
  component: OrgSettingsPage,
})

const toValues = (o: Org) => ({
  name: o.name,
  max_services: String(o.max_services),
  max_memory_mb: String(o.max_memory_mb),
  max_cpu_milli: String(o.max_cpu_milli),
  max_previews: String(o.max_previews),
})

let handledReturn: { href: string; r: GitHubReturn } | null = null

function OrgSettingsPage() {
  const t = useT()
  const { org } = Route.useParams()
  const search = Route.useSearch()
  const navigate = useNavigate({ from: Route.fullPath })
  const role = useOrgRole(org)
  const qc = useQueryClient()
  // The setup redirect lands here once: keep its outcome on screen, then drop it from the URL so
  // a reload does not repeat the toast.
  const [returned, setReturned] = React.useState<GitHubReturn | null>(null)
  React.useEffect(() => {
    if (!search.github) return
    // The page can mount twice while the redirect settles; announce the outcome once.
    if (handledReturn?.href === location.href) {
      setReturned(handledReturn.r)
      return
    }
    const r: GitHubReturn = search.github === 'connected' ? { github: 'connected' } : { github: 'error', reason: search.reason }
    handledReturn = { href: location.href, r }
    setReturned(r)
    if (r.github === 'connected') {
      toast(t.github.connectedToast)
      void qc.invalidateQueries({ queryKey: qk.githubRepos(org) })
    } else toast(t.github.errorTitle, 'danger')
    navigate({ search: {}, replace: true })
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [search.github])
  const isOwner = can(role, 'owner')
  // Quotas bound what an org may use, so only a platform admin may change them (docs/API.md).
  const canQuota = useMe().platform_admin
  const { data } = useSuspenseQuery(q.org(org))
  const save = useMutation({
    mutationFn: (v: ReturnType<typeof toValues>) =>
      api.updateOrg(org, {
        name: v.name.trim(),
        ...(canQuota && {
          max_services: Number(v.max_services) || 0,
          max_memory_mb: Number(v.max_memory_mb) || 0,
          max_cpu_milli: Number(v.max_cpu_milli) || 0,
          max_previews: Number(v.max_previews) || 0,
        }),
      }),
    onSuccess: (o) => {
      qc.setQueryData(qk.org(org), o)
      void qc.invalidateQueries({ queryKey: qk.me })
      form.reset(toValues(o))
      toast(t.orgSettings.saveOk)
    },
    onError: (e) => toastError(t, e),
  })
  const form = useForm({ defaultValues: toValues(data), onSubmit: ({ value }) => save.mutate(value) })
  const dirty = useStore(form.store, (s) => s.isDirty)
  const quotas = [
    ['max_services', t.orgSettings.maxServices],
    ['max_previews', t.orgSettings.maxPreviews],
    ['max_memory_mb', t.orgSettings.maxMemory],
    ['max_cpu_milli', t.orgSettings.maxCpu],
  ] as const

  // One form, one save bar: with quotas on the page it sits under both cards instead of each.
  const footer = (hint: React.ReactNode, className?: string) =>
    isOwner && (
      <CardFooter className={cn(SEC_FOOT, className)}>
        <span className="min-w-0 font-desc text-sm text-description">{hint}</span>
        <div className="flex shrink-0 gap-2">
          <Button type="button" size="sm" variant="ghost" disabled={!dirty} onClick={() => form.reset()}>
            {t.common.cancel}
          </Button>
          <Button type="submit" size="sm" variant="primary" disabled={!dirty} loading={save.isPending}>
            {t.common.save}
          </Button>
        </div>
      </CardFooter>
    )

  return (
    <>
      {!isOwner && <Callout>{t.orgSettings.ownerOnly}</Callout>}
      <form
        className="flex flex-col gap-6"
        onSubmit={(e) => {
          e.preventDefault()
          void form.handleSubmit()
        }}
      >
        <Card>
          <CardHeader className={SEC_HEAD} title={t.orgSettings.name} description={t.orgSettings.nameHint} />
          <CardBody className={SEC_BODY}>
            <form.Field name="name" validators={{ onChange: ({ value }) => (!value.trim() ? t.errors.invalid : undefined) }}>
              {(f) => (
                <Field error={fieldError(f)}>
                  <Input
                    aria-label={t.orgSettings.name}
                    disabled={!isOwner}
                    value={f.state.value}
                    onBlur={f.handleBlur}
                    onChange={(e) => f.handleChange(e.target.value)}
                    className="sm:max-w-md"
                  />
                </Field>
              )}
            </form.Field>
          </CardBody>
          {!canQuota && footer(null)}
        </Card>
        <Card>
          <CardHeader
            className={SEC_HEAD}
            title={t.orgSettings.quotas}
            description={canQuota ? undefined : t.orgSettings.quotasAdminOnly}
          />
          <CardBody className={SEC_BODY}>
            <QuotaUsage org={org} limits={data} />
            {canQuota && (
              <div className="mt-5 grid gap-4 border-t border-border-light pt-5 sm:grid-cols-2">
                {quotas.map(([name, label]) => (
                  <form.Field key={name} name={name}>
                    {(f) => (
                      <Field label={label} htmlFor={`q-${name}`}>
                        <Input id={`q-${name}`} type="number" min={0} disabled={!canQuota} value={f.state.value} onChange={(e) => f.handleChange(e.target.value)} />
                      </Field>
                    )}
                  </form.Field>
                ))}
              </div>
            )}
          </CardBody>
        </Card>
        {canQuota && isOwner && <Card>{footer(t.orgSettings.quotasHint, 'rounded-lg border-t-0')}</Card>}
      </form>
      <TerminalCard org={org} enabled={data.terminal_for_members} canEdit={isOwner} />
      <GitHubCard org={org} canConnect={can(role, 'member')} returned={returned} />
    </>
  )
}

/** Owner-only switch for org.terminal_for_members; saved on toggle, outside the name/quota form. */
function TerminalCard({ org, enabled, canEdit }: { org: string; enabled: boolean; canEdit: boolean }) {
  const t = useT()
  const qc = useQueryClient()
  const save = useMutation({
    mutationFn: (on: boolean) => api.updateOrg(org, { terminal_for_members: on }),
    onSuccess: (o) => {
      qc.setQueryData(qk.org(org), o)
      toast(t.orgSettings.terminalSaved(o.terminal_for_members))
    },
    onError: (e) => toastError(t, e),
  })
  const checked = save.isPending ? !!save.variables : !!enabled
  return (
    <Card>
      <CardHeader className={SEC_HEAD} title={t.orgSettings.terminal} />
      <CardBody className={SEC_BODY}>
        <label className="flex items-start justify-between gap-4">
          <span className="min-w-0">
            <span className="block text-base font-medium text-title">{t.orgSettings.terminalForMembers}</span>
            <span className="mt-0.5 block font-desc text-sm text-description">{t.orgSettings.terminalForMembersHint}</span>
          </span>
          <Switch
            aria-label={t.orgSettings.terminalForMembers}
            checked={checked}
            disabled={!canEdit || save.isPending}
            onCheckedChange={(v) => save.mutate(v)}
            className="mt-0.5 shrink-0"
          />
        </label>
      </CardBody>
      <CardFooter className={SEC_FOOT}>
        <span className="font-desc text-sm text-description">{t.orgSettings.terminalFooter}</span>
      </CardFooter>
    </Card>
  )
}

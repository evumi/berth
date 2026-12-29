import * as React from 'react'
import { SettingsSkeleton } from '@/components/settings-skeleton'
import { createFileRoute, redirect } from '@tanstack/react-router'
import { useForm, useStore } from '@tanstack/react-form'
import { useMutation, useQueryClient, useSuspenseQuery } from '@tanstack/react-query'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { Org } from '@/lib/types'
import { fieldError } from '@/lib/form'
import { useT } from '@/i18n'
import { toastError } from '@/components/toast-error'
import { can, useMe, useOrgRole } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardFooter, CardHeader } from '@/components/ui/card'
import { Field, Input } from '@/components/ui/input'
import { Callout, toast } from '@/components/ui/feedback'
import { Switch } from '@/components/ui/menu'
import { githubReturnSearch, type GitHubReturnSearch } from '@/lib/github-nav'
import { QuotaUsage } from '@/components/quota'
import { StaticStorageSettingsCard } from '@/components/static-storage-settings'
import { SEC_BODY, SEC_FOOT, SEC_HEAD } from '@/components/project-settings'
import { OrgGeneralSectionNav } from '@/components/org-settings-nav'
import { currentOrgGeneralSection, isOrgGeneralSection, type OrgGeneralSection } from '@/lib/route-sections'


/** Set by the panel's GitHub redirects (docs/API.md "GitHub") or general settings section tab. */
export type SettingsSearch = GitHubReturnSearch & { section?: OrgGeneralSection }

export const Route = createFileRoute('/o/$org/settings/')({
  validateSearch: (s: Record<string, unknown>): SettingsSearch => ({
    ...githubReturnSearch(s),
    ...(isOrgGeneralSection(s.section) ? { section: s.section } : {}),
  }),
  beforeLoad: ({ search, params }) => {
    if (search.github) {
      const { section: _, ...ghSearch } = search
      throw redirect({ to: '/o/$org/settings/git', params, search: ghSearch, replace: true })
    }
  },
  loader: ({ context, params }) => context.queryClient.ensureQueryData(q.org(params.org)),
  ...pageDefaults,
  pendingComponent: SettingsSkeleton,
  component: OrgSettingsPage,
})

const toValues = (o: Org) => ({
  name: o.name,
  max_services: String(o.max_services),
  max_static_sites: String(o.max_static_sites ?? 0),
  max_memory_mb: String(o.max_memory_mb),
  max_cpu_milli: String(o.max_cpu_milli),
  max_previews: String(o.max_previews),
  max_static_mb: String(o.max_static_mb ?? 0),
  max_public_ports: String(o.max_public_ports),
  max_sandboxes: String(o.max_sandboxes ?? 0),
  max_sandbox_cpu_milli: String(o.max_sandbox_cpu_milli ?? 0),
  max_sandbox_memory_mb: String(o.max_sandbox_memory_mb ?? 0),
})

function OrgSettingsPage() {
  const t = useT()
  const { org } = Route.useParams()
  const search = Route.useSearch()
  const section = currentOrgGeneralSection(search)
  const role = useOrgRole(org)
  const qc = useQueryClient()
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
          max_static_sites: Number(v.max_static_sites) || 0,
          max_memory_mb: Number(v.max_memory_mb) || 0,
          max_cpu_milli: Number(v.max_cpu_milli) || 0,
          max_previews: Number(v.max_previews) || 0,
          max_static_mb: Number(v.max_static_mb) || 0,
          max_public_ports: Number(v.max_public_ports) || 0,
          max_sandboxes: Number(v.max_sandboxes) || 0,
          max_sandbox_cpu_milli: Number(v.max_sandbox_cpu_milli) || 0,
          max_sandbox_memory_mb: Number(v.max_sandbox_memory_mb) || 0,
        }),
      }),
    onSuccess: (o) => {
      qc.setQueryData(qk.org(org), o)
      void qc.invalidateQueries({ queryKey: qk.quota(org) })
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
    ['max_static_sites', t.orgSettings.maxStaticSites],
    ['max_previews', t.orgSettings.maxPreviews],
    ['max_public_ports', t.orgSettings.maxPublicPorts],
    ['max_memory_mb', t.orgSettings.maxMemory],
    ['max_cpu_milli', t.orgSettings.maxCpu],
    ['max_static_mb', t.orgSettings.maxStatic],
    ['max_sandboxes', t.orgSettings.maxSandboxes],
    ['max_sandbox_cpu_milli', t.orgSettings.maxSandboxCpu],
    ['max_sandbox_memory_mb', t.orgSettings.maxSandboxMemory],
  ] as const

  // One form, one save bar: with quotas on the page it sits under both cards instead of each.
  const footer = (hint: React.ReactNode) =>
    isOwner && (
      <CardFooter className={SEC_FOOT}>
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
      <OrgGeneralSectionNav org={org} current={section} />
      {!isOwner && <Callout>{t.orgSettings.ownerOnly}</Callout>}
      {section === 'general' && (
        <form
          className="flex flex-col gap-8"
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
            {canQuota && footer(t.orgSettings.quotasHint)}
          </Card>
        </form>
      )}
      {section === 'terminal' && <TerminalCard org={org} enabled={data.terminal_for_members} canEdit={isOwner} />}
      {section === 'staticStorage' && <StaticStorageSettingsCard scope="org" org={org} canEdit={isOwner} />}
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

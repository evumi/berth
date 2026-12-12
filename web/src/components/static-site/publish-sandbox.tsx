import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Link } from '@tanstack/react-router'
import { ArrowUpRight, Upload } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { RE } from '@/lib/form'
import type { Sandbox } from '@/lib/types'
import { safeHttpUrl } from '@/lib/utils'
import { useT, errorText } from '@/i18n'
import { useArtifacts } from '@/i18n/artifacts'
import { useOrgMembership, canEditArchitecture, effectiveProjectRoleFor } from '../shell'
import { Button } from '../ui/button'
import { Dialog, DialogContent } from '../ui/dialog'
import { Field, Input, NativeSelect } from '../ui/input'
import { Callout, Skeleton } from '../ui/feedback'
import { ErrorState } from '../common'

type Props = { org: string; sandbox: Sandbox; path: string }
export function PublishSandbox(props: Props) {
  const a = useArtifacts()
  const [open, setOpen] = React.useState(false)
  return (
    <>
      <Button variant="secondary" size="sm" type="button" onClick={() => setOpen(true)}>
        <Upload />
        {a.sandbox}
      </Button>
      <Dialog open={open} onOpenChange={setOpen}>
        {open && <PublishForm {...props} />}
      </Dialog>
    </>
  )
}

function PublishForm({ org, sandbox, path: dir }: Props) {
  const owner = useOrgMembership(org)
  const a = useArtifacts()
  const t = useT()
  const w = t.staticSite.workbench
  const qc = useQueryClient()
  const [path, setPath] = React.useState(dir.startsWith('/home/user/') ? dir : '/home/user/')
  const [destination, setDestination] = React.useState(sandbox.project_id)
  const [target, setTarget] = React.useState('')
  const [name, setName] = React.useState('')
  const [message, setMessage] = React.useState('')
  const projects = useQuery(q.projects(org))
  const allowed = projects.data?.items.filter((p) => canEditArchitecture(effectiveProjectRoleFor(owner, p.id))) ?? []
  const project = (allowed.find((p) => p.id === destination) ?? allowed[0])?.id ?? ''
  const services = useQuery({ ...q.services(org, project), enabled: !!project })
  const sites = services.data?.items.filter((s) => s.kind === 'static' && s.project_id === project && !s.paused) ?? []
  const publish = useMutation({
    mutationFn: () =>
      api.publishSandbox(org, sandbox.project_id, sandbox.id, {
        path,
        project_id: project,
        service_id: target || undefined,
        name: !target && name ? name : undefined,
        message: message.trim(),
        auto_viewer: target ? undefined : true,
      }),
    onSuccess: (d) => {
      void qc.invalidateQueries({ queryKey: qk.services(org, project) })
      void qc.invalidateQueries({ queryKey: qk.artifacts(org) })
      void qc.invalidateQueries({ queryKey: qk.quota(org) })
      void qc.invalidateQueries({ queryKey: qk.deployments(org, d.service_id, d.environment_id) })
    },
  })
  const validName = !name || RE.serviceName.test(name)
  const valid =
    project &&
    path.trim() &&
    !path.split('/').includes('..') &&
    (!path.startsWith('/') || /^\/home\/user(?:\/|$)/.test(path)) &&
    (target ? sites.some((s) => s.id === target) : validName)
  const result = publish.data
  const url = safeHttpUrl(result?.url)
  return (
    <DialogContent title={a.sandbox} description={!result ? a.sandboxHint : undefined} dismissible={!publish.isPending}>
      {result ? (
        <div className="flex flex-col gap-4">
          {url && (
            <a
              className="text-body underline underline-offset-4 [overflow-wrap:anywhere]"
              rel="noreferrer"
              target="_blank"
              href={url}
            >
              {url}
              <ArrowUpRight className="ml-1 inline size-4" />
            </a>
          )}
          <Button asChild variant="primary">
            <Link
              to="/o/$org/services/$service/deployments/$deployment"
              params={{ org, service: result.service_id, deployment: result.deployment_id || result.id }}
            >
              {a.logs}
            </Link>
          </Button>
        </div>
      ) : projects.isPending ? (
        <Skeleton className="h-48" />
      ) : projects.error ? (
        <ErrorState error={projects.error} onRetry={() => void projects.refetch()} />
      ) : !allowed.length ? (
        <Callout>{t.common.readonlyHint}</Callout>
      ) : (
        <form
          onSubmit={(e) => {
            e.preventDefault()
            if (valid && !publish.isPending) publish.mutate()
          }}
        >
          <fieldset className="flex min-w-0 flex-col gap-4" disabled={publish.isPending}>
            <Field label={a.filePath} htmlFor="publish-path">
              <Input id="publish-path" value={path} required onChange={(e) => setPath(e.target.value)} />
            </Field>
            <Field label={a.project} htmlFor="publish-project">
              <NativeSelect
                id="publish-project"
                value={project}
                onChange={(e) => {
                  setDestination(e.target.value)
                  setTarget('')
                }}
              >
                {allowed.map((p) => (
                  <option key={p.id} value={p.id}>
                    {p.name}
                  </option>
                ))}
              </NativeSelect>
            </Field>
            {services.error ? (
              <ErrorState error={services.error} onRetry={() => void services.refetch()} />
            ) : (
              <Field label={a.target} htmlFor="publish-site">
                <NativeSelect
                  id="publish-site"
                  value={target}
                  disabled={services.isPending}
                  onChange={(e) => setTarget(e.target.value)}
                >
                  <option value="">{a.newSite}</option>
                  {sites.map((s) => (
                    <option key={s.id} value={s.id}>
                      {s.name}
                    </option>
                  ))}
                </NativeSelect>
              </Field>
            )}
            {!target && (
              <Field label={a.name} htmlFor="publish-name" error={!validName ? t.wizard.serviceNameInvalid : undefined}>
                <Input
                  id="publish-name"
                  value={name}
                  maxLength={40}
                  placeholder={a.auto}
                  onChange={(e) => setName(e.target.value)}
                />
              </Field>
            )}
            <Field label={w.message} htmlFor="publish-message">
              <Input id="publish-message" value={message} onChange={(e) => setMessage(e.target.value)} />
            </Field>
            {publish.error && <Callout tone="danger">{errorText(t, publish.error)}</Callout>}
            <Button variant="primary" className="self-end" loading={publish.isPending} disabled={!valid}>
              {w.publish}
            </Button>
          </fieldset>
        </form>
      )}
    </DialogContent>
  )
}

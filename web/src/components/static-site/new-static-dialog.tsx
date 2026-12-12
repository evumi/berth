import * as React from 'react'
import { Link, useNavigate } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Globe } from 'lucide-react'
import { api } from '@/lib/api'
import { RE } from '@/lib/form'
import { envProtected } from '@/lib/protection'
import { q, qk } from '@/lib/queries'
import { generatedHostname, guessName, serviceSlug } from '@/lib/utils'
import { StaticPackError } from '@/lib/static-pack'
import type { Source } from '@/lib/types'
import { errorText, useT } from '@/i18n'
import { useGitText } from '@/i18n/git'
import { ErrorState, Segmented } from '../common'
import { RepoPicker, useGitHub, type PickerRepo } from '../github'
import { useMe } from '../shell'
import { CommandEditor } from '../command-editor'
import { Button } from '../ui/button'
import { Callout, Skeleton, toast } from '../ui/feedback'
import { Dialog, DialogContent } from '../ui/dialog'
import { Field, Input, NativeSelect } from '../ui/input'
import { Switch } from '../ui/menu'
import { StaticAnalyticsFields } from './traffic'
import { SiteExpiry } from './expiry'
import { StaticDropzone, useStaticFiles } from './upload'

type DialogProps = { org: string; project: string; open: boolean; onOpenChange: (open: boolean) => void }

export function NewStaticSiteDialog(props: DialogProps) {
  return props.open ? <CreateSite {...props} /> : null
}

function CreateSite({ org, project, onOpenChange }: DialogProps) {
  const t = useT()
  const w = t.staticSite.workbench
  const me = useMe()
  const navigate = useNavigate()
  const qc = useQueryClient()
  const envs = useQuery(q.environments(org, project))
  const prod = envs.data?.items.find((e) => e.kind === 'production')
  const projectQuery = useQuery(q.project(org, project))
  const [mode, setMode] = React.useState<'upload' | 'git'>('upload')
  const [name, setName] = React.useState('')
  const [source, setSource] = React.useState<Source>({ type: 'git', branch: 'main' })
  const [out, setOut] = React.useState('')
  const [argv, setArgv] = React.useState<string[]>([])
  const [expires, setExpires] = React.useState<string | null>(null)
  const files = useStaticFiles()
  const [autoEvumi, setAutoEvumi] = React.useState<boolean | null>(null)
  const [viewer, setViewer] = React.useState(false)
  const git = mode === 'git'
  const hasFiles = !git && !!files.selection
  const valid =
    RE.serviceName.test(name) &&
    !!prod &&
    !!projectQuery.data &&
    (git || (!files.error && !files.reading)) &&
    (!git || (!!source.branch?.trim() && RE.repoUrl.test(source.repo_url ?? '')))
  const orgSlug = me.orgs.find((m) => m.org.id === org)?.org.slug ?? org
  const host = generatedHostname(serviceSlug(name), prod?.name ?? 'production', orgSlug, me.base_domain, me.public_ip)
  const create = useMutation({
    mutationFn: async () => {
      const svc = await api.createService(org, project, {
        kind: 'static',
        name,
        public: true,
        port: 0,
        source: git ? source : { type: 'static' },
        static: {
          clean_urls: true,
          spa_fallback: true,
          not_found_page: '/404.html',
          auto_viewer: !git && viewer,
          ...(autoEvumi !== null ? { auto_evumi: autoEvumi } : {}),
          expires_at: expires,
          ...(git ? { output_dir: out.trim(), build_command: argv.filter(Boolean) } : {}),
        },
      })
      // Once created, a failed first upload should lead to a retry on the same service.
      try {
        if (git) await api.deploy(org, svc.id, { environment_id: prod!.id })
        else if (hasFiles) await files.publish(org, svc.id, prod!.id)
      } catch (err) {
        toast(err instanceof StaticPackError ? w[err.code] : errorText(t, err), 'danger')
      }
      return svc
    },
    onSuccess: (svc) => {
      qc.setQueryData(qk.service(org, svc.id), svc)
      void qc.invalidateQueries({ queryKey: qk.services(org, project) })
      void qc.invalidateQueries({ queryKey: qk.quota(org) })
      void qc.invalidateQueries({ queryKey: qk.artifacts(org) })
      onOpenChange(false)
      void navigate({ to: '/o/$org/services/$service', params: { org, service: svc.id } })
    },
  })
  const busy = create.isPending
  return (
    <Dialog open onOpenChange={(v) => !busy && onOpenChange(v)}>
      <DialogContent
        title={t.staticSite.createStaticBtn}
        dismissible={!busy}
        className="sm:max-w-[560px]"
        footer={
          <>
            <Button disabled={busy} onClick={() => onOpenChange(false)}>
              {t.common.cancel}
            </Button>
            <Button variant="primary" type="submit" form="create-static" loading={busy} disabled={!valid}>
              {git || hasFiles ? w.createPublish : t.staticSite.createStaticBtn}
            </Button>
          </>
        }
      >
        <form
          id="create-static"
          onSubmit={(e) => {
            e.preventDefault()
            if (!busy && valid) create.mutate()
          }}
        >
          <fieldset disabled={busy} className="grid min-w-0 grid-cols-1 gap-4">
            <Segmented
              aria-label={t.staticSite.sourceModeLabel}
              value={mode}
              onChange={setMode}
              className="max-w-full justify-self-start"
              options={[
                { value: 'upload', label: w.directMode },
                { value: 'git', label: w.gitMode },
              ]}
            />
            <Field
              label={t.wizard.serviceName}
              htmlFor="static-name"
              error={name && !RE.serviceName.test(name) ? t.wizard.serviceNameInvalid : undefined}
            >
              <Input id="static-name" required placeholder="docs" value={name} onChange={(e) => setName(e.target.value)} />
              {RE.serviceName.test(name) && (
                <span className="flex min-w-0 items-center gap-2 font-mono text-xs text-subtitle">
                  <Globe className="size-4 shrink-0" aria-hidden />
                  <span className="break-all">https://{host}</span>
                </span>
              )}
            </Field>
            {git ? (
              <>
                <GitSource
                  org={org}
                  source={source}
                  change={(next) => {
                    setSource(next)
                    if (!name && next.repo_url && (next.github_repo_id || next.git_repo_id)) setName(guessName(next.repo_url))
                  }}
                />
                <div className="grid gap-4 sm:grid-cols-2">
                  <Field label={t.wizard.branch} htmlFor="static-branch">
                    <Input
                      id="static-branch"
                      required
                      value={source.branch}
                      onChange={(e) => setSource({ ...source, branch: e.target.value })}
                    />
                  </Field>
                  <Field label={t.staticSite.outputDir} htmlFor="static-out">
                    <Input id="static-out" placeholder="dist" value={out} onChange={(e) => setOut(e.target.value)} />
                  </Field>
                </div>
                <Field label={t.staticSite.buildCommand}>
                  <CommandEditor id="static-command" label={t.staticSite.buildCommand} value={argv} onChange={setArgv} />
                </Field>
              </>
            ) : (
              <>
                <StaticDropzone files={files} disabled={busy} />
                <div className="flex items-center justify-between gap-3 text-sm text-title">
                  {w.viewer}
                  <Switch aria-label={w.viewer} checked={viewer} onCheckedChange={setViewer} disabled={busy} />
                </div>
              </>
            )}
            <SiteExpiry id="new-site-ttl" value={expires} onChange={setExpires} />
            <StaticAnalyticsFields org={org} project={project} value={autoEvumi} onChange={setAutoEvumi} disabled={busy} />
            {projectQuery.data && prod && (
              <div className="flex flex-wrap items-center justify-between gap-2 font-desc text-sm text-subtitle">
                {envProtected(projectQuery.data, prod) ? w.protected : w.public}
                <Button asChild variant="link">
                  <Link
                    to="/o/$org/projects/$project/settings/previews"
                    params={{ org, project }}
                    search={{ section: 'protection' }}
                  >
                    {w.protect}
                  </Link>
                </Button>
              </div>
            )}
            {create.error && <Callout tone="danger">{errorText(t, create.error)}</Callout>}
            {envs.error && <ErrorState error={envs.error} onRetry={() => void envs.refetch()} />}
            {projectQuery.error && <ErrorState error={projectQuery.error} onRetry={() => void projectQuery.refetch()} />}
          </fieldset>
        </form>
      </DialogContent>
    </Dialog>
  )
}

function GitSource({ org, source, change }: { org: string; source: Source; change: (source: Source) => void }) {
  const t = useT()
  const g = useGitText()
  const gh = useGitHub(org)
  const conns = useQuery(q.gitConnections(org))
  const picker = source.github_repo_id !== undefined ? 'github' : (source.git_connection_id ?? '')
  const remote = useQuery({ ...q.gitRepos(org, picker), enabled: !!picker && picker !== 'github' })
  const repos: (PickerRepo & { clone_url: string })[] = picker === 'github' ? (gh.repos.data?.items ?? []) : (remote.data ?? [])
  const query = picker === 'github' ? gh.repos : remote
  return (
    <>
      {(!!gh.installs.data?.items.length || !!conns.data?.length) && (
        <Field label={g.source} htmlFor="static-provider">
          <NativeSelect
            id="static-provider"
            value={picker}
            onChange={(e) => {
              const id = e.target.value
              change({
                type: 'git',
                branch: 'main',
                ...(id === 'github' ? { github_repo_id: 0 } : id ? { git_connection_id: id } : {}),
              })
            }}
          >
            <option value="">{t.wizard.publicRepoUrl}</option>
            {!!gh.installs.data?.items.length && <option value="github">{g.github}</option>}
            {conns.data?.map((c) => (
              <option key={c.id} value={c.id}>
                {c.name}
              </option>
            ))}
          </NativeSelect>
        </Field>
      )}
      {picker ? (
        query.isPending ? (
          <Skeleton className="h-16" />
        ) : query.error ? (
          <ErrorState error={query.error} onRetry={() => void query.refetch()} />
        ) : (
          <RepoPicker
            repos={repos}
            value={source.github_repo_id || source.git_repo_id || 0}
            onSelect={(r) =>
              change({
                type: 'git',
                repo_url: r.clone_url,
                branch: r.default_branch || 'main',
                ...(picker === 'github' ? { github_repo_id: r.id } : { git_connection_id: picker, git_repo_id: r.id }),
              })
            }
          />
        )
      ) : (
        <Field
          label={t.wizard.repoUrl}
          htmlFor="static-repo"
          error={source.repo_url && !RE.repoUrl.test(source.repo_url) ? t.wizard.repoUrlInvalid : undefined}
        >
          <Input
            id="static-repo"
            required
            type="url"
            value={source.repo_url ?? ''}
            placeholder={t.wizard.repoUrlPlaceholder}
            onChange={(e) => change({ ...source, repo_url: e.target.value.trim() })}
          />
        </Field>
      )}
    </>
  )
}

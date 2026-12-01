import * as React from 'react'
import { Link, createFileRoute, useNavigate } from '@tanstack/react-router'
import { useForm, useStore } from '@tanstack/react-form'
import { useQuery, useQueryClient, useSuspenseQuery } from '@tanstack/react-query'
import { ArrowLeft, ArrowRight, Box, Braces, Check, ChevronDown, Database, FileCode2, GitBranch, Globe, LayoutTemplate, Link2, Rocket, Settings2 } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { CreateServiceInput, Service, ServiceKind, Strategy } from '@/lib/types'
import { cn, fmtCpu, fmtMem, generatedHostname, guessName, serviceSlug } from '@/lib/utils'
import { fieldError, RE } from '@/lib/form'
import { cleanArgs } from '@/lib/command'
import { credentialMatches } from '@/lib/db-options'
import { checkApplies, needsCredential, pullHost, useRegistryCheck } from '@/lib/registry-check'
import { useT, errorText } from '@/i18n'
import { useGitText } from '@/i18n/git'
import { pickSource } from '@/lib/git-connections'
import { can, toastError, useMe, useOrgRole } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { Mono, PageHeader } from '@/components/common'
import { CommandEditor } from '@/components/command-editor'
import { ServiceKindPicker } from '@/components/service-kind'
import { StaticSiteFields, defaultStaticForm, toStaticConfigInput } from '@/components/static-site-fields'
import { GitHubMark } from '@/components/source'
import { PrivateImageHint, PullCredentialPicker } from '@/components/registry-hint'
import { ErrorState } from '@/components/common'
import { SettingsSkeleton } from '@/components/settings-skeleton'
import { GitHubGate, GitHubReturnCallout, RepoPicker, RepoPickerFooter, type PickerRepo, returnText, useAnnounceGitHubReturn, useGitHub } from '@/components/github'
import { NewFunctionDialog } from '@/components/worker/new-function'
import { githubReturnSearch, toReturn, type GitHubReturnSearch } from '@/lib/github-nav'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, Panel } from '@/components/ui/card'
import { Field, Input, NativeSelect } from '@/components/ui/input'
import { Collapsible, CollapsibleContent, CollapsibleTrigger, Switch } from '@/components/ui/menu'
import { Callout, toast } from '@/components/ui/feedback'

export const Route = createFileRoute('/o/$org/projects/$project/new')({
  // GitHub sends the browser back here after "Connect GitHub" from the repository step.
  validateSearch: (s: Record<string, unknown>): GitHubReturnSearch => githubReturnSearch(s),
  loader: ({ context: { queryClient: qc }, params: { org, project } }) =>
    Promise.all([qc.ensureQueryData(q.project(org, project)), qc.ensureQueryData(q.environments(org, project))]),
  ...pageDefaults,
  component: Wizard,
})

type SourceKind = 'git' | 'image' | 'static' | 'template'

const defaults = {
  sourceType: 'git' as SourceKind,
  staticSourceMode: 'git' as 'git' | 'cli',
  staticConfig: defaultStaticForm(),
  // 'github': a repository of the org's GitHub App installations or Git connections (push deploys);
  // 'url': any public https repository (manual deploys).
  gitMode: 'github' as 'github' | 'url',
  // The picked repository: of the GitHub App ('github') or of a Git connection (its id).
  // '' follows the default (GitHub, else the first connection).
  repoSource: '',
  repoId: 0,
  repoFullName: '',
  repoCloneUrl: '',
  repoCanAdmin: true,
  repoUrl: '',
  branch: 'main',
  image: '',
  // The saved registry credential that pulls the image ('' none); owners only.
  registryCredential: '',
  name: '',
  nameTouched: false,
  domain: '',
  port: '3000',
  replicas: '1',
  strategy: 'bluegreen' as Strategy,
  canaryPercent: '10',
  healthPath: '',
  kind: 'http' as ServiceKind,
  grpcService: '',
  healthCommand: [] as string[],
  cpu: '1',
  cpuRequest: '0',
  memoryMb: '512',
  command: [] as string[],
  stateful: false,
  public: true,
  subdir: '',
  dockerfilePath: '',
}
type Values = typeof defaults

// Ports of well-known images, so "just paste an image" works without opening advanced settings.
const knownPorts: [RegExp, number][] = [
  [/(^|\/)(nginx|httpd|caddy|traefik\/whoami)(:|$)/, 80],
  [/(^|\/)postgres(:|$)/, 5432],
  [/(^|\/)(mysql|mariadb)(:|$)/, 3306],
  [/(^|\/)redis(:|$)/, 6379],
  [/(^|\/)mongo(:|$)/, 27017],
  [/(^|\/)(grafana\/grafana)(:|$)/, 3000],
]
const statefulImages = /(^|\/)(postgres|mysql|mariadb|redis|mongo)(:|$)/

const STRATEGIES: Strategy[] = ['bluegreen', 'rolling', 'canary', 'recreate']

function Wizard() {
  const t = useT()
  const me = useMe()
  const { org, project } = Route.useParams()
  const qc = useQueryClient()
  const navigate = useNavigate()
  const { data: envs } = useSuspenseQuery(q.environments(org, project))
  const gh = useGitHub(org)
  const g = useGitText()
  const conns = useQuery(q.gitConnections(org))
  const connections = conns.data ?? []
  const ghRepos = gh.repos.data?.items ?? []
  const role = useOrgRole(org)
  const search = Route.useSearch()
  const [returned] = React.useState(() => toReturn(search))
  useAnnounceGitHubReturn(org, returned)
  React.useEffect(() => {
    // Back from creating the GitHub App (the panel returns here when the wizard started it).
    if (search.github_app === 'created') {
      toast(t.githubApp.createdTitle)
      void qc.invalidateQueries({ queryKey: qk.githubApp })
      void qc.invalidateQueries({ queryKey: qk.githubAppSettings })
    } else if (search.github_app === 'error') {
      toast(`${t.githubApp.errorTitle}: ${returnText(t, search.reason, t.githubApp.errorReasons)}`, 'danger')
    }
    if (search.github || search.github_app) navigate({ to: '.', search: {}, replace: true })
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])
  const returnTo = `/o/${org}/projects/${project}/new`
  // The picker is the main path once the org has connected an installation.
  const hasInstallations = gh.configured && (gh.installs.data?.items.length ?? 0) > 0
  const prod = envs.items.find((e) => e.kind === 'production')
  const orgSlug = me.orgs.find((m) => m.org.id === org)?.org.slug ?? org
  const [step, setStep] = React.useState(0)
  const [submitError, setSubmitError] = React.useState<unknown>(null)
  const [functionOpen, setFunctionOpen] = React.useState(false)
  const services = useQuery(q.services(org, project))
  const existingWorker = services.data?.items.find((service) => service.source.type === 'worker')

  const form = useForm({
    defaultValues: defaults,
    onSubmitMeta: { deploy: true },
    onSubmit: async ({ value, meta }) => {
      setSubmitError(null)
      const deploy = meta.deploy
      let svc: Service
      try {
        svc = await api.createService(org, project, toInput(value, value.gitMode === 'github' ? pickSource(value.repoSource, hasInstallations, connections) : ''))
      } catch (e) {
        setSubmitError(e)
        if (e instanceof ApiError && (e.field === 'name' || e.field?.startsWith('source'))) setStep(0)
        return
      }
      // The service exists from here on: later failures are reported on its page, since
      // retrying this form would only hit "name already taken".
      void qc.invalidateQueries({ queryKey: qk.services(org, project) })
      if ((value.kind === 'static' || value.sourceType === 'static') && value.staticConfig.storageBackend === 'internal_s3') {
        void qc.invalidateQueries({ queryKey: ['org', org, 'project', project, 'storage'] })
        void qc.invalidateQueries({ queryKey: qk.capabilities(org, project) })
      }
      const go = () => navigate({ to: '/o/$org/services/$service', params: { org, service: svc.id } })
      try {
        if (value.kind !== 'background' && value.domain.trim() && prod) await api.addDomain(org, svc.id, { environment_id: prod.id, hostname: value.domain.trim().toLowerCase() })
      } catch (e) {
        toastError(t, e)
        return go()
      }
      const isCliStatic = value.sourceType === 'static' && value.staticSourceMode === 'cli'
      if (deploy && !isCliStatic && prod) {
        try {
          await api.deploy(org, svc.id, { environment_id: prod.id })
        } catch (e) {
          toast(t.wizard.createdOnly)
          if (!(e instanceof ApiError && e.code === 'unavailable')) toastError(t, e)
          else toast(t.service.deployUnavailableTitle, 'info')
          return go()
        }
      }
      toast(deploy && !isCliStatic ? t.wizard.created : t.wizard.createdOnly)
      go()
    },
  })
  const v = useStore(form.store, (s) => s.values)
  const submitting = useStore(form.store, (s) => s.isSubmitting)
  // The repository picker: GitHub installations and/or Git connections to choose from.
  const source = pickSource(v.repoSource, hasInstallations, connections)
  const connId = source === 'github' ? '' : source
  const connection = connections.find((c) => c.id === connId)
  const connRepos = useQuery({ ...q.gitRepos(org, connId), enabled: !!connId && connection?.status !== 'error' })
  const showGitPicker = v.sourceType === 'git' || (v.sourceType === 'static' && v.staticSourceMode === 'git')
  const useGitHubRepo = showGitPicker && v.gitMode === 'github' && !!source
  const hasPicker = hasInstallations || connections.length > 0
  const pickerRepos: (PickerRepo & { clone_url: string })[] = connId ? (connRepos.data ?? []) : ghRepos
  const [repoTouched, setRepoTouched] = React.useState(false)

  // The early warning for a private image: debounced, advisory, never blocks the form.
  const isImage = v.sourceType === 'image'
  const registry = useRegistryCheck(org, isImage ? v.image : '')
  const isOwner = can(role, 'owner')
  const credentials = useQuery({ queryKey: qk.registryCredentials(org), queryFn: () => api.registryCredentials(org), enabled: isOwner && isImage })
  const usableCredentials = React.useMemo(
    () => (credentials.data?.items ?? []).filter((c) => credentialMatches(v.image.trim(), c.server)),
    [credentials.data, v.image],
  )
  const [credentialChosen, setCredentialChosen] = React.useState(false)
  const imageChecked = isImage && checkApplies(registry.data, v.image)
  React.useEffect(() => {
    // One matching credential for a private image is the obvious pick; an explicit choice wins.
    const pick = usableCredentials.some((c) => c.id === v.registryCredential) ? v.registryCredential
      : !credentialChosen && imageChecked && registry.data?.public === false && usableCredentials.length === 1 ? usableCredentials[0]!.id : ''
    if (pick !== v.registryCredential) form.setFieldValue('registryCredential', pick)
  }, [usableCredentials, v.registryCredential, credentialChosen, imageChecked, registry.data?.public, form])

  const isStatic = v.kind === 'static' || v.sourceType === 'static'
  const isCliStatic = v.sourceType === 'static' && v.staticSourceMode === 'cli'
  const step1Valid =
    RE.serviceName.test(v.name) &&
    (isCliStatic
      ? true
      : showGitPicker
        ? (useGitHubRepo ? v.repoId > 0 : RE.repoUrl.test(v.repoUrl.trim())) && !!v.branch.trim()
        : v.sourceType === 'image'
          ? RE.image.test(v.image.trim())
          : false)
  const step2Valid = !v.domain.trim() || RE.hostname.test(v.domain.trim())
  const port = v.kind === 'background' || isStatic ? 0 : Math.floor(Number(v.port) || 0)
  const isPublic = v.public && (isStatic || port > 0)
  const generated =
    v.name && isPublic && serviceSlug(v.name)
      ? generatedHostname(serviceSlug(v.name), prod?.name ?? 'production', orgSlug, me.base_domain, me.public_ip)
      : null
  const noAddressText = isPublic ? t.wizard.generatedAddressPending : t.wizard.generatedAddressNone

  function goNext() {
    if (step === 0) {
      // Touch fields so their errors show.
      const fieldsToTouch = isCliStatic ? (['name'] as const) : (['name', showGitPicker ? 'repoUrl' : 'image'] as const)
      for (const f of fieldsToTouch) form.setFieldMeta(f, (m) => ({ ...m, isTouched: true }))
      if (useGitHubRepo) setRepoTouched(true)
      if (!step1Valid) return
    }
    if (step === 1 && !step2Valid) {
      form.setFieldMeta('domain', (m) => ({ ...m, isTouched: true }))
      return
    }
    setStep((s) => Math.min(2, s + 1))
  }

  function onSourceChange(src: string, kind: 'git' | 'image') {
    if (!v.nameTouched) form.setFieldValue('name', guessName(src))
    if (kind === 'image') {
      const port = knownPorts.find(([re]) => re.test(src))?.[1]
      if (port) form.setFieldValue('port', String(port))
      if (statefulImages.test(src)) {
        form.setFieldValue('stateful', true)
        form.setFieldValue('public', false)
      }
    }
  }

  return (
    <div className="mx-auto flex w-full max-w-[720px] flex-col gap-6 py-2 sm:gap-8 sm:py-6">
      <div className="flex flex-col gap-5 sm:gap-6">
        <PageHeader title={t.wizard.title} description={t.wizard.stepOf(step + 1, 3)} />
        <Stepper step={step} onJump={(i) => i < step && setStep(i)} />
      </div>

      <form
        onSubmit={(e) => {
          e.preventDefault()
          if (step < 2) goNext()
          else void form.handleSubmit({ deploy: true })
        }}
        noValidate
      >
        <Card className="overflow-hidden">
          <div key={step} className="animate-reveal p-5 sm:p-8">
            {step === 0 && (
              <div className="flex flex-col gap-6">
                <h2 className="text-xl font-medium text-title">{t.wizard.sourceTitle}</h2>
                <form.Field name="sourceType">
                  {(f) => (
                    <div role="radiogroup" className="grid gap-2 sm:grid-cols-2 lg:grid-cols-5">
                      <SourceChoice
                        active={f.state.value === 'git'}
                        onClick={() => {
                          f.handleChange('git')
                          if (v.kind === 'static') {
                            form.setFieldValue('kind', 'http')
                            form.setFieldValue('port', '3000')
                          }
                        }}
                        icon={connections.length > 0 ? <GitBranch className="size-4" /> : <GitHubMark className="size-4" />}
                        title={connections.length > 0 ? t.wizard.sourceGitAny : t.wizard.sourceGit}
                        hint={t.wizard.sourceGitHint}
                      />
                      <SourceChoice
                        active={f.state.value === 'image'}
                        onClick={() => {
                          f.handleChange('image')
                          if (v.kind === 'static') {
                            form.setFieldValue('kind', 'http')
                            form.setFieldValue('port', '3000')
                          }
                        }}
                        icon={<Box className="size-4" />}
                        title={t.wizard.sourceImage}
                        hint={t.wizard.sourceImageHint}
                      />
                      <SourceChoice
                        active={f.state.value === 'static'}
                        onClick={() => {
                          f.handleChange('static')
                          form.setFieldValue('kind', 'static')
                          form.setFieldValue('port', '0')
                          form.setFieldValue('public', true)
                        }}
                        icon={<Globe className="size-4" />}
                        title={t.staticSite.wizardCardTitle}
                        hint={t.staticSite.wizardCardHint}
                      />
                      <SourceChoice
                        active={false}
                        onClick={() => navigate({ to: '/o/$org/projects/$project/database', params: { org, project } })}
                        icon={<Database className="size-4" />}
                        title={t.wizard.sourceDatabase}
                        hint={t.wizard.sourceDatabaseHint}
                      />
                      <SourceChoice
                        active={false}
                        disabled={!!existingWorker}
                        onClick={() => setFunctionOpen(true)}
                        icon={<Braces className="size-4" />}
                        title={t.wizard.sourceFunction}
                        hint={existingWorker ? t.wizard.workerExists : t.wizard.sourceFunctionHint}
                      />
                    </div>
                  )}
                </form.Field>
                <div className="-mt-1 flex flex-wrap items-center gap-x-1 gap-y-1 font-desc text-sm text-description">
                  <span className="mr-1">{t.wizard.orElse}</span>
                  {existingWorker && (
                    <Button variant="ghost" size="sm" asChild>
                      <Link to="/o/$org/projects/$project/functions" params={{ org, project }}>
                        <Braces />
                        {t.wizard.openWorker}
                      </Link>
                    </Button>
                  )}
                  <Button variant="ghost" size="sm" asChild>
                    <Link to="/o/$org/projects/$project/templates" params={{ org, project }}>
                      <LayoutTemplate />
                      {t.wizard.fromTemplate}
                    </Link>
                  </Button>
                  <Button variant="ghost" size="sm" asChild>
                    <Link to="/o/$org/projects/$project/compose" params={{ org, project }}>
                      <FileCode2 />
                      {t.wizard.fromCompose}
                    </Link>
                  </Button>
                </div>

                {v.sourceType === 'static' && (
                  <div className="flex flex-col gap-3">
                    <div className="text-sm font-medium text-title">{t.staticSite.sourceModeLabel}</div>
                    <form.Field name="staticSourceMode">
                      {(f) => (
                        <div role="radiogroup" className="grid gap-2 sm:grid-cols-2">
                          {(['git', 'cli'] as const).map((mode) => {
                            const active = f.state.value === mode
                            return (
                              <button
                                key={mode}
                                type="button"
                                role="radio"
                                aria-checked={active}
                                onClick={() => f.handleChange(mode)}
                                className={cn(
                                  'flex items-start gap-2.5 rounded-md border border-border-light bg-surface-medium px-3 py-2.5 text-left transition-[border-color,background-color] duration-100 hover:border-border hover:bg-fill-weak',
                                  active && 'border-primary bg-fill-weak hover:border-primary',
                                )}
                              >
                                <span className={cn('mt-0.5 grid size-4 shrink-0 place-items-center rounded-full border border-border', active && 'border-primary')}>
                                  {active && <span className="size-2 rounded-full bg-primary" />}
                                </span>
                                <span>
                                  <span className="block text-sm font-medium text-title">
                                    {mode === 'git' ? t.staticSite.sourceModeGit : t.staticSite.sourceModeCli}
                                  </span>
                                  <span className="mt-0.5 block font-desc text-xs text-description">
                                    {mode === 'git' ? t.staticSite.sourceModeGitHint : t.staticSite.sourceModeCliHint}
                                  </span>
                                </span>
                              </button>
                            )
                          })}
                        </div>
                      )}
                    </form.Field>
                    {v.staticSourceMode === 'cli' && <Callout tone="info">{t.staticSite.cliHint}</Callout>}
                  </div>
                )}

                {showGitPicker && <GitHubReturnCallout returned={returned} />}
                {showGitPicker && useGitHubRepo && (
                  <div className="flex flex-col gap-4">
                    {connections.length > 0 && (
                      <Field label={g.source} htmlFor="repo-source">
                        <NativeSelect
                          id="repo-source"
                          value={source}
                          className="sm:max-w-72"
                          onChange={(e) => {
                            form.setFieldValue('repoSource', e.target.value)
                            form.setFieldValue('repoId', 0)
                            form.setFieldValue('repoFullName', '')
                            form.setFieldValue('repoCloneUrl', '')
                            form.setFieldValue('repoCanAdmin', true)
                          }}
                        >
                          {hasInstallations && <option value="github">{g.github}</option>}
                          {connections.map((c) => (
                            <option key={c.id} value={c.id}>
                              {c.name}
                            </option>
                          ))}
                        </NativeSelect>
                      </Field>
                    )}
                    <Field
                      label={t.wizard.githubRepo}
                      error={repoTouched && !v.repoId ? t.wizard.githubRepoRequired : undefined}
                    >
                      {connId && connection?.status === 'error' ? (
                        <Callout tone="warn">{connection.problem || g.connectionProblem(connection.name)}</Callout>
                      ) : connId && connRepos.isPending ? (
                        <SettingsSkeleton variant="list" embedded />
                      ) : connId && connRepos.isError ? (
                        <ErrorState error={connRepos.error} onRetry={() => void connRepos.refetch()} />
                      ) : (
                        <RepoPicker
                          footer={connId ? (
                            <Button variant="ghost" size="sm" asChild>
                              <Link to="/o/$org/settings/git" params={{ org }}>
                                <Settings2 />
                                {g.manage}
                              </Link>
                            </Button>
                          ) : <RepoPickerFooter org={org} returnTo={returnTo} canConnect={can(role, 'member')} />}
                          repos={pickerRepos}
                          value={v.repoId}
                          invalid={repoTouched && !v.repoId}
                          onSelect={(r) => {
                            form.setFieldValue('repoSource', source)
                            form.setFieldValue('repoId', r.id)
                            form.setFieldValue('repoFullName', r.full_name)
                            form.setFieldValue('repoCloneUrl', r.clone_url)
                            form.setFieldValue('repoCanAdmin', r.can_admin !== false)
                            form.setFieldValue('branch', r.default_branch || 'main')
                            if (!v.nameTouched) form.setFieldValue('name', guessName(r.full_name))
                          }}
                        />
                      )}
                    </Field>
                    {v.repoId > 0 && !v.repoCanAdmin && <Callout tone="warn">{g.noWebhookNote}</Callout>}
                    <form.Field name="branch">
                      {(f) => (
                        <Field label={t.wizard.branch} htmlFor="branch" hint={v.repoCanAdmin ? t.wizard.pushDeploys : undefined}>
                          <Input id="branch" value={f.state.value} onChange={(e) => f.handleChange(e.target.value)} className="font-mono sm:max-w-60" />
                        </Field>
                      )}
                    </form.Field>
                    <button
                      type="button"
                      onClick={() => form.setFieldValue('gitMode', 'url')}
                      className="inline-flex items-center gap-1.5 self-start rounded-xs text-base font-medium text-subtitle transition-colors hover:text-title"
                    >
                      <Link2 className="size-3.5" />
                      {t.wizard.usePublicUrl}
                    </button>
                  </div>
                )}
                {showGitPicker && !useGitHubRepo && (
                  <div className="flex flex-col gap-4">
                    <div className="grid gap-4 sm:grid-cols-[1fr_10rem]">
                      <form.Field
                        name="repoUrl"
                        validators={{ onChange: ({ value }) => (!RE.repoUrl.test(value.trim()) ? t.wizard.repoUrlInvalid : undefined) }}
                      >
                        {(f) => (
                          <Field label={hasPicker ? t.wizard.publicRepoUrl : t.wizard.repoUrl} htmlFor="repo" error={fieldError(f)}>
                            <Input
                              id="repo"
                              autoFocus
                              inputMode="url"
                              placeholder={t.wizard.repoUrlPlaceholder}
                              value={f.state.value}
                              onBlur={f.handleBlur}
                              onChange={(e) => {
                                f.handleChange(e.target.value)
                                onSourceChange(e.target.value, 'git')
                              }}
                              aria-invalid={!!fieldError(f)}
                              className="font-mono"
                            />
                          </Field>
                        )}
                      </form.Field>
                      <form.Field name="branch">
                        {(f) => (
                          <Field label={t.wizard.branch} htmlFor="branch">
                            <Input id="branch" value={f.state.value} onChange={(e) => f.handleChange(e.target.value)} className="font-mono" />
                          </Field>
                        )}
                      </form.Field>
                    </div>
                    {hasPicker ? (
                      <div className="flex flex-col gap-2">
                        <p className="font-desc text-xs text-description">{t.wizard.publicUrlManual}</p>
                        <button
                          type="button"
                          onClick={() => form.setFieldValue('gitMode', 'github')}
                          className="inline-flex items-center gap-1.5 self-start rounded-xs text-base font-medium text-subtitle transition-colors hover:text-title"
                        >
                          {hasInstallations ? <GitHubMark className="size-3.5" /> : <Link2 className="size-3.5" />}
                          {hasInstallations ? t.wizard.useGitHubRepos : g.pickConnected}
                        </button>
                      </div>
                    ) : gh.app.isSuccess ? (
                      <div className="overflow-hidden rounded-lg border border-border-light bg-surface" data-testid="wizard-github-gate">
                        <GitHubGate org={org} canConnect={can(role, 'member')} returnTo={returnTo} />
                      </div>
                    ) : null}
                  </div>
                )}
                {v.sourceType === 'image' && (
                  <form.Field
                    name="image"
                    validators={{ onChange: ({ value }) => (!RE.image.test(value.trim()) ? t.wizard.imageInvalid : undefined) }}
                  >
                    {(f) => (
                      <Field label={t.wizard.image} htmlFor="image" error={fieldError(f)}>
                        <Input
                          id="image"
                          autoFocus
                          placeholder={t.wizard.imagePlaceholder}
                          value={f.state.value}
                          onBlur={f.handleBlur}
                          onChange={(e) => {
                            f.handleChange(e.target.value)
                            onSourceChange(e.target.value, 'image')
                          }}
                          aria-invalid={!!fieldError(f)}
                          className="font-mono"
                        />
                      </Field>
                    )}
                  </form.Field>
                )}
                {v.sourceType === 'image' && needsCredential(registry.data, v.image) && (
                  <PrivateImageHint org={org} host={pullHost(v.image)} owner={isOwner} hasCredential={false} />
                )}
                {v.sourceType === 'image' && !isOwner && imageChecked && registry.data?.public === false && registry.data.has_credential && (
                  <PrivateImageHint org={org} host={pullHost(v.image)} owner={false} hasCredential />
                )}
                {v.sourceType === 'image' && isOwner && usableCredentials.length > 0 && (
                  <PullCredentialPicker
                    credentials={usableCredentials}
                    value={v.registryCredential}
                    onChange={(id) => { setCredentialChosen(true); form.setFieldValue('registryCredential', id) }}
                  />
                )}

                {v.sourceType !== 'template' && (
                  <form.Field
                    name="name"
                    validators={{ onChange: ({ value }) => (!RE.serviceName.test(value) ? t.wizard.serviceNameInvalid : undefined) }}
                  >
                    {(f) => (
                      <Field label={t.wizard.serviceName} htmlFor="name" hint={t.wizard.serviceNameHint} error={fieldError(f)}>
                        <Input
                          id="name"
                          value={f.state.value}
                          onBlur={f.handleBlur}
                          onChange={(e) => {
                            form.setFieldValue('nameTouched', true)
                            f.handleChange(e.target.value.toLowerCase())
                          }}
                          aria-invalid={!!fieldError(f)}
                          className="font-mono sm:max-w-72"
                        />
                      </Field>
                    )}
                  </form.Field>
                )}
              </div>
            )}

            {step === 1 && (
              <div className="flex flex-col gap-6">
                <div>
                  <h2 className="text-xl font-medium text-title">{t.wizard.domainTitle}</h2>
                  <p className="mt-1 font-desc text-base text-description">{t.wizard.domainSubtitle}</p>
                </div>
                <Panel className="p-4">
                  <div className="text-xs font-medium text-description">{t.wizard.generatedAddress}</div>
                  <div className="mt-2 flex min-w-0 items-start gap-2.5">
                    <span className="grid size-7 shrink-0 place-items-center rounded-full bg-success-bg text-success-fg">
                      <Globe className="size-3.5" />
                    </span>
                    {generated ? (
                      <span className="min-w-0 pt-0.5">
                        <Mono className="block break-all text-sm font-medium text-title">https://{generated}</Mono>
                        <span className="mt-0.5 block font-desc text-xs text-description">{t.wizard.generatedAddressNote}</span>
                      </span>
                    ) : (
                      <span className="pt-1 font-desc text-base text-subtitle">{noAddressText}</span>
                    )}
                  </div>
                </Panel>
                <form.Field
                  name="domain"
                  validators={{
                    onChange: ({ value }) => (value.trim() && !RE.hostname.test(value.trim()) ? t.wizard.domainInvalid : undefined),
                  }}
                >
                  {(f) => (
                    <Field
                      label={t.wizard.customDomain}
                      optional={t.common.optional}
                      htmlFor="domain"
                      hint={t.wizard.customDomainHint}
                      error={fieldError(f)}
                    >
                      <Input
                        id="domain"
                        autoFocus
                        inputMode="url"
                        placeholder={t.wizard.customDomainPlaceholder}
                        value={f.state.value}
                        onBlur={f.handleBlur}
                        onChange={(e) => f.handleChange(e.target.value)}
                        aria-invalid={!!fieldError(f)}
                        className="font-mono"
                      />
                    </Field>
                  )}
                </form.Field>
              </div>
            )}

            {step === 2 && (
              <div className="flex flex-col gap-6">
                <h2 className="text-xl font-medium text-title">{t.wizard.confirmTitle}</h2>
                <dl className="grid grid-cols-1 gap-x-8 gap-y-3.5 rounded-lg border border-border-light bg-fill-weak p-4 sm:grid-cols-[max-content_minmax(0,1fr)] sm:p-5">
                  <SummaryRow label={t.wizard.serviceName}>
                    <Mono>{v.name}</Mono>
                  </SummaryRow>
                  <SummaryRow label={t.wizard.confirmSource}>
                    <span className="inline-flex min-w-0 items-center gap-1.5">
                      {isCliStatic ? (
                        <Globe className="size-3.5 shrink-0" />
                      ) : showGitPicker ? (
                        <GitHubMark className="size-3.5 shrink-0" />
                      ) : (
                        <Box className="size-3.5 shrink-0" />
                      )}
                      <Mono className="truncate">
                        {isCliStatic
                          ? 'berth deploy --dir'
                          : showGitPicker
                            ? `${useGitHubRepo ? v.repoFullName : v.repoUrl.replace(/^https:\/\//, '')} @ ${v.branch}`
                            : v.image}
                      </Mono>
                      {useGitHubRepo && v.repoCanAdmin && (
                        <Badge tone="ok" className="shrink-0">
                          {t.wizard.autoDeployBadge}
                        </Badge>
                      )}
                    </span>
                  </SummaryRow>
                  <SummaryRow label={t.wizard.confirmDomain}>
                    <span className="flex min-w-0 flex-col gap-0.5">
                      {generated ? <Mono className="truncate">{generated}</Mono> : <span className="text-description">{noAddressText}</span>}
                      {v.domain.trim() && v.kind !== 'background' && <Mono className="truncate">{v.domain.trim().toLowerCase()}</Mono>}
                      {v.domain.trim() && v.kind === 'background' && <span className="text-description">{t.serviceKind.backgroundNoDomain}</span>}
                    </span>
                  </SummaryRow>
                  {isStatic ? (
                    <SummaryRow label={t.staticSite.sectionTitle}>
                      <span className="font-desc">
                        {t.staticSite.zeroContainerTitle} · {v.staticConfig.outputDir || 'dist'}
                        {v.staticConfig.storageBackend === 'internal_s3'
                          ? ` · VaultS3 (${v.staticConfig.storageBucket || 'static-sites'})`
                          : v.staticConfig.storageBackend === 'local'
                            ? ` · ${t.staticSite.deployment.backendNames.local}`
                            : ''}
                      </span>
                    </SummaryRow>
                  ) : (
                    <>
                      <SummaryRow label={t.wizard.confirmStrategy}>
                        {t.wizard.strategies[v.stateful ? 'recreate' : v.strategy].name}
                        <span className="ml-1.5 text-description">· {t.wizard.strategies[v.stateful ? 'recreate' : v.strategy].hint}</span>
                      </SummaryRow>
                      <SummaryRow label={t.wizard.confirmResources}>
                        {fmtCpu(Number(v.cpu) * 1000)} CPU · {fmtMem(Number(v.memoryMb))} · {t.project.replicas(Number(v.replicas) || 1)} ·{' '}
                        {t.wizard.port} {port || '—'}
                      </SummaryRow>
                    </>
                  )}
                </dl>
                {isStatic ? (
                  <form.Field name="staticConfig">
                    {(f) => (
                      <div className="border-t border-border-light pt-5">
                        <StaticSiteFields
                          org={org}
                          projectId={project}
                          value={f.state.value}
                          onChange={(sc) => f.handleChange(sc)}
                          showBuildFields={!isCliStatic}
                          idPrefix="wizard-static"
                        />
                      </div>
                    )}
                  </form.Field>
                ) : (
                  <Advanced form={form} v={v} org={org} project={project} />
                )}
                {submitError != null && <Callout tone="danger">{errorText(t, submitError)}</Callout>}
              </div>
            )}
          </div>

          <div className="flex flex-col-reverse gap-2 border-t border-border-light bg-fill-weak px-5 py-4 sm:flex-row sm:items-center sm:justify-between sm:px-8">
            <div>
              {step > 0 && (
                <Button type="button" variant="outline" onClick={() => setStep((s) => s - 1)} className="w-full bg-surface-medium sm:w-auto">
                  <ArrowLeft />
                  {t.common.back}
                </Button>
              )}
            </div>
            <div className="flex flex-col-reverse gap-2 sm:flex-row">
              {step === 1 && !v.domain.trim() && (
                <Button type="button" variant="ghost" onClick={() => setStep(2)}>
                  {t.common.skip}
                </Button>
              )}
              {step === 2 && !isCliStatic && (
                <Button type="button" variant="outline" className="bg-surface-medium" onClick={() => void form.handleSubmit({ deploy: false })} disabled={submitting}>
                  {t.wizard.createOnly}
                </Button>
              )}
              {step < 2 ? (
                <Button type="submit" variant="primary" disabled={step === 0 && v.sourceType === 'template'}>
                  {t.common.next}
                  <ArrowRight />
                </Button>
              ) : (
                <Button type="submit" variant="primary" loading={submitting}>
                  {!submitting && <Rocket />}
                  {submitting ? t.wizard.deploying : isCliStatic ? t.staticSite.createStaticBtn : t.wizard.deploy}
                </Button>
              )}
            </div>
          </div>
        </Card>
      </form>
      <NewFunctionDialog org={org} project={project} open={functionOpen} onOpenChange={setFunctionOpen} />
    </div>
  )
}

/** `from`: '' (a typed URL), 'github' (a GitHub App repository) or a Git connection's id. */
function toInput(v: Values, from: string): CreateServiceInput {
  const isStatic = v.kind === 'static' || v.sourceType === 'static'
  const isCliStatic = v.sourceType === 'static' && v.staticSourceMode === 'cli'
  const background = v.kind === 'background'
  const port = background || isStatic ? 0 : Math.max(0, Math.floor(Number(v.port) || 0))
  const healthCommand = cleanArgs(v.healthCommand)
  const gitSource =
    isCliStatic
      ? ({ type: 'git' } as const)
      : ({
          type: 'git' as const,
          ...(from === 'github' && v.repoId
            ? { github_repo_id: v.repoId, repo_url: v.repoCloneUrl }
            : from && v.repoId
              ? { git_connection_id: from, git_repo_id: v.repoId, repo_url: v.repoCloneUrl }
              : { repo_url: v.repoUrl.trim() }),
          branch: v.branch.trim() || 'main',
          subdir: v.subdir.trim() || undefined,
          dockerfile_path: v.dockerfilePath.trim() || undefined,
        })
  if (isStatic) {
    return {
      name: v.name,
      kind: 'static',
      source: gitSource,
      port: 0,
      public: v.public,
      replicas: 1,
      stateful: false,
      static: toStaticConfigInput(v.staticConfig),
    }
  }
  return {
    name: v.name,
    kind: v.kind,
    source:
      v.sourceType === 'git'
        ? gitSource
        : { type: 'image', image: v.image.trim(), ...(v.registryCredential ? { registry_credential_id: v.registryCredential } : {}) },
    port,
    public: v.public && port > 0,
    replicas: v.stateful ? 1 : Math.max(1, Math.floor(Number(v.replicas) || 1)),
    strategy: v.stateful ? 'recreate' : v.strategy,
    canary_percent: v.strategy === 'canary' ? Math.min(99, Math.max(1, Number(v.canaryPercent) || 10)) : undefined,
    health:
      v.kind === 'grpc'
        ? { grpc_service: v.grpcService.trim() || undefined }
        : background
          ? { command: healthCommand.length ? healthCommand : undefined }
          : { path: v.healthPath.trim() || undefined },
    resources: { cpu_request_milli: Math.round(Number(v.cpuRequest) || 0), cpu_milli: Math.round((Number(v.cpu) || 1) * 1000), memory_mb: Math.floor(Number(v.memoryMb) || 512) },
    command: cleanArgs(v.command).length ? cleanArgs(v.command) : undefined,
    stateful: v.stateful,
  }
}

function Stepper({ step, onJump }: { step: number; onJump: (i: number) => void }) {
  const t = useT()
  return (
    <ol className="flex items-center gap-3" aria-label={t.wizard.stepOf(step + 1, 3)}>
      {t.wizard.steps.map((label, i) => {
        const done = i < step
        const active = i === step
        return (
          <li key={label} className="flex flex-1 items-center gap-3 last:flex-none">
            <button
              type="button"
              onClick={() => onJump(i)}
              disabled={!done}
              aria-current={active ? 'step' : undefined}
              className={cn(
                'flex items-center gap-2 rounded-full pr-1 text-base font-medium transition-colors disabled:cursor-default',
                active ? 'text-title' : done ? 'text-subtitle hover:text-title' : 'text-description',
              )}
            >
              <span
                className={cn(
                  'grid size-6 shrink-0 place-items-center rounded-full text-xs font-medium transition-[background-color,color] duration-200',
                  active && 'bg-primary text-on-primary',
                  done && 'bg-success-bg text-success-fg',
                  !active && !done && 'bg-fill text-subtitle',
                )}
              >
                {done ? <Check className="size-3.5" strokeWidth={2.4} /> : i + 1}
              </span>
              <span className={cn('whitespace-nowrap', !active && 'hidden sm:inline')}>{label}</span>
            </button>
            {i < 2 && (
              <span className="h-px min-w-4 flex-1 overflow-hidden rounded-full bg-border">
                <span
                  className="block h-full origin-left bg-success transition-transform duration-300 ease-out"
                  style={{ transform: `scaleX(${done ? 1 : 0})` }}
                />
              </span>
            )}
          </li>
        )
      })}
    </ol>
  )
}

function SourceChoice({
  active,
  onClick,
  icon,
  title,
  hint,
  disabled,
  badge,
}: {
  active: boolean
  onClick: () => void
  icon: React.ReactNode
  title: string
  hint: string
  disabled?: boolean
  badge?: string
}) {
  return (
    <button
      type="button"
      role="radio"
      aria-checked={active}
      disabled={disabled}
      onClick={onClick}
      className={cn(
        'relative flex flex-row items-start gap-3 rounded-lg border border-border-light bg-surface-medium p-3.5 text-left shadow-xs transition-[border-color,background-color] duration-100 hover:border-border hover:bg-fill-weak disabled:cursor-not-allowed disabled:opacity-60 sm:flex-col sm:gap-3',
        active && 'border-primary bg-fill-weak hover:border-primary',
      )}
    >
      <span
        className={cn(
          'grid size-8 shrink-0 place-items-center rounded-[10px] border border-border-light bg-surface text-subtitle',
          active && 'border-primary bg-primary text-on-primary',
        )}
      >
        {icon}
      </span>
      <span className="min-w-0">
        <span className="flex items-center gap-1.5 text-base font-medium text-title">
          {title}
          {badge && <Badge tone="neutral" className="h-4 px-1.5 text-[10px]">{badge}</Badge>}
        </span>
        <span className="mt-0.5 block font-desc text-xs text-description">{hint}</span>
      </span>
    </button>
  )
}

function SummaryRow({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <div className="contents">
      <dt className="font-desc text-sm text-description max-sm:-mb-2.5 sm:whitespace-nowrap">{label}</dt>
      <dd className="min-w-0 font-desc text-base text-title [overflow-wrap:anywhere]">{children}</dd>
    </div>
  )
}

// The advanced block reads/writes the same TanStack form; typed loosely to avoid repeating its generics.
function Advanced({ form, v, org, project }: { form: any; v: Values; org: string; project: string }) {
  const t = useT()
  const [open, setOpen] = React.useState(false)
  const num = (name: keyof Values, label: string, hint?: string, props?: React.InputHTMLAttributes<HTMLInputElement>) => (
    <form.Field name={name}>
      {(f: any) => (
        <Field label={label} hint={hint} htmlFor={`adv-${name}`}>
          <Input id={`adv-${name}`} type="number" inputMode="numeric" value={f.state.value} onChange={(e) => f.handleChange(e.target.value)} {...props} />
        </Field>
      )}
    </form.Field>
  )
  const text = (name: keyof Values, label: string, hint?: string, placeholder?: string) => (
    <form.Field name={name}>
      {(f: any) => (
        <Field label={label} hint={hint} htmlFor={`adv-${name}`}>
          <Input id={`adv-${name}`} value={f.state.value} placeholder={placeholder} onChange={(e) => f.handleChange(e.target.value)} className="font-mono" />
        </Field>
      )}
    </form.Field>
  )
  return (
    <Collapsible open={open} onOpenChange={setOpen} className="rounded-lg border border-border-light">
      <CollapsibleTrigger className="flex w-full items-center justify-between gap-3 rounded-lg px-4 py-3 text-left transition-colors hover:bg-fill-weak">
        <span>
          <span className="block text-base font-medium text-title">{t.wizard.advanced}</span>
          <span className="block font-desc text-xs text-description">{t.wizard.advancedHint}</span>
        </span>
        <span className="grid size-8 shrink-0 place-items-center rounded-full bg-secondary text-subtitle">
          <ChevronDown className={cn('size-4 transition-transform duration-200', open && 'rotate-180')} />
        </span>
      </CollapsibleTrigger>
      <CollapsibleContent className="border-t border-border-light p-4">
        <div className="flex flex-col gap-5">
          <form.Field name="kind">
            {(f: any) => (
              <ServiceKindPicker
                value={f.state.value}
                onChange={(k) => {
                  f.handleChange(k)
                  if (k === 'static') {
                    form.setFieldValue('port', '0')
                    form.setFieldValue('public', true)
                  }
                }}
              />
            )}
          </form.Field>
          {v.kind === 'static' && (
            <form.Field name="staticConfig">
              {(f: any) => (
                <StaticSiteFields
                  org={org}
                  projectId={project}
                  value={f.state.value}
                  onChange={(sc) => f.handleChange(sc)}
                  idPrefix="adv-static"
                />
              )}
            </form.Field>
          )}
          {v.kind !== 'static' && (
            <>
              <div className="grid gap-4 sm:grid-cols-2">
                {v.kind !== 'background' && num('port', t.wizard.port, t.wizard.portHint, { min: v.kind === 'grpc' ? 1 : 0, max: 65535 })}
                {num('replicas', t.wizard.replicasLabel, t.wizard.replicasHint, { min: 1, max: 20, disabled: v.stateful })}
              </div>
              <div>
                <div className="mb-2 text-base font-medium text-title">{t.wizard.strategy}</div>
                <form.Field name="strategy">
                  {(f: any) => (
                    <div role="radiogroup" className="grid gap-2 sm:grid-cols-2">
                      {STRATEGIES.map((s) => {
                        const active = (v.stateful ? 'recreate' : f.state.value) === s
                        return (
                          <button
                            key={s}
                            type="button"
                            role="radio"
                            aria-checked={active}
                            disabled={v.stateful && s !== 'recreate'}
                            onClick={() => f.handleChange(s)}
                            className={cn(
                              'flex items-start gap-2.5 rounded-md border border-border-light px-3 py-2.5 text-left transition-[border-color,background-color] duration-100 hover:border-border hover:bg-fill-weak disabled:cursor-not-allowed disabled:opacity-50',
                              active && 'border-primary bg-fill-weak hover:border-primary',
                            )}
                          >
                            <span
                              className={cn(
                                'mt-0.5 grid size-4 shrink-0 place-items-center rounded-full border border-border',
                                active && 'border-primary',
                              )}
                            >
                              {active && <span className="size-2 rounded-full bg-primary" />}
                            </span>
                            <span>
                              <span className="block text-base font-medium text-title">{t.wizard.strategies[s].name}</span>
                              <span className="block font-desc text-xs text-description">{t.wizard.strategies[s].hint}</span>
                            </span>
                          </button>
                        )
                      })}
                    </div>
                  )}
                </form.Field>
              </div>
              {v.strategy === 'canary' && !v.stateful && num('canaryPercent', t.wizard.canaryPercent, undefined, { min: 1, max: 99 })}
              {v.kind === 'http' && text('healthPath', t.wizard.healthPath, t.wizard.healthPathHint, '/healthz')}
              {v.kind === 'grpc' && text('grpcService', t.serviceKind.grpcService, t.serviceKind.grpcServiceHint, 'pkg.v1.Users')}
              {v.kind === 'background' && (
                <form.Field name="healthCommand">
                  {(f: any) => (
                    <Field label={t.serviceKind.healthCommand} hint={t.serviceKind.healthCommandHint}>
                      <CommandEditor id="adv-health-command" label={t.serviceKind.healthCommand} value={f.state.value} onChange={(x) => f.handleChange(x)} />
                    </Field>
                  )}
                </form.Field>
              )}
              <div className="grid gap-4 sm:grid-cols-2">
                {num('cpu', t.wizard.cpu, undefined, { min: 0.01, step: 0.01 })}
                {num('cpuRequest', t.wizard.cpuRequest, t.wizard.cpuRequestHint, { min: 0, max: Math.round(Number(v.cpu) * 1000), step: 1 })}
                {num('memoryMb', t.wizard.memory, undefined, { min: 64, step: 64 })}
              </div>
              <form.Field name="command">
                {(f: any) => (
                  <Field label={t.wizard.command} hint={t.wizard.commandHint}>
                    <CommandEditor id="adv-command" value={f.state.value} onChange={(x) => f.handleChange(x)} />
                  </Field>
                )}
              </form.Field>
              {v.sourceType === 'git' && (
                <div className="grid gap-4 sm:grid-cols-2">
                  {text('subdir', t.wizard.subdir, t.wizard.subdirHint, 'apps/web')}
                  {text('dockerfilePath', t.wizard.dockerfile, t.wizard.dockerfileHint, 'Dockerfile')}
                </div>
              )}
              {v.kind !== 'background' && <ToggleRow form={form} name="public" label={t.wizard.public} hint={t.wizard.publicHint} />}
              <ToggleRow form={form} name="stateful" label={t.wizard.stateful} hint={t.wizard.statefulHint} />
            </>
          )}
        </div>
      </CollapsibleContent>
    </Collapsible>
  )
}

function ToggleRow({ form, name, label, hint }: { form: any; name: keyof Values; label: string; hint: string }) {
  return (
    <form.Field name={name}>
      {(f: any) => (
        <div className="flex items-start justify-between gap-4">
          <div>
            <div className="text-base font-medium text-title">{label}</div>
            <p className="mt-0.5 font-desc text-xs text-description">{hint}</p>
          </div>
          <Switch checked={!!f.state.value} onCheckedChange={(c) => f.handleChange(c)} aria-label={label} />
        </div>
      )}
    </form.Field>
  )
}

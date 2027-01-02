import { queryOptions } from '@tanstack/react-query'
import { api, ApiError } from './api'
import { TERMINAL_STATUSES, type ProjectCapabilities, type RunnerJobStatus, type Sandbox, type SandboxStatus, type ServiceEnvStatus, type ServiceWithStatus } from './types'
import { pollInterval } from './updates'
import { nodesPollInterval } from './node-ops'
import { meshPollInterval } from './mesh'
import { metricPlaceholder } from './metrics'
import { domainsRefetchInterval } from './domain-dns'
import { CELL, cellsBusy, sameQueryOtherCell } from './valkey-cells'

// One key prefix per resource so mutations can invalidate precisely.
export const qk = {
  instanceDatabases: (org: string, s: string, env: string) => ['org', org, 'service', s, 'instance-databases', env] as const,
  buildIntegration: (org: string, s: string) => ['org', org, 'service', s, 'build-integration'] as const,
  buildWorkflow: (org: string, s: string) => ['org', org, 'service', s, 'build-workflow'] as const,
  registryCredentials: (org: string) => ['org', org, 'registry-credentials'] as const,
  orgVariables: (org: string) => ['org', org, 'org-variables'] as const,
  inheritedVariables: (org: string, s: string, env: string) => ['org', org, 'org-variables', 'inherited', s, env] as const,
  logDrains: (org: string) => ['org', org, 'log-drains'] as const,
  otelPlatform: ['plugins', 'otel'] as const,
  otelDestinations: (org: string) => ['org', org, 'otel-destinations'] as const,
  otelOverview: (org: string, p: string, env: string) => ['org', org, 'project', p, 'otel', 'overview', env] as const,
  otelServiceMap: (org: string, p: string, env: string, from: string, to: string) => ['org', org, 'project', p, 'otel', 'service-map', env, from, to] as const,
  otelProjectTraces: (org: string, p: string, key: string) => ['org', org, 'project', p, 'otel', 'traces', key] as const,
  otelEnvPreview: (org: string, s: string, env: string) => ['org', org, 'service', s, 'otel', 'env-preview', env] as const,
  otelRed: (org: string, s: string, env: string, from: string, to: string) => ['org', org, 'service', s, 'otel', 'red', env, from, to] as const,
  otelServiceTraces: (org: string, s: string, key: string) => ['org', org, 'service', s, 'otel', 'traces', key] as const,
  otelTrace: (org: string, traceId: string) => ['org', org, 'traces', traceId] as const,
  otelProjectErrors: (org: string, p: string, key: string) => ['org', org, 'project', p, 'otel', 'errors', key] as const,
  otelServiceErrors: (org: string, s: string, key: string) => ['org', org, 'service', s, 'otel', 'errors', key] as const,
  otelErrorDetail: (org: string, issueId: string) => ['org', org, 'errors', issueId] as const,
  logRetention: (org: string, s: string, env: string) => ['org', org, 'service', s, 'log-retention', env] as const,
  logSearch: (org: string, s: string, key: string) => ['org', org, 'service', s, 'log-search', key] as const,
  logContext: (org: string, s: string, env: string, line: number, before: number, after: number) => ['org', org, 'service', s, 'log-context', env, line, before, after] as const,
  analyticsProviders: (org: string) => ['org', org, 'analytics', 'providers'] as const,
  analyticsConnections: (org: string) => ['org', org, 'analytics', 'connections'] as const,
  production: (org: string, s: string) => ['org', org, 'service', s, 'production'] as const,
 projectHTTPS: (org:string,p:string)=>org&&p?["org",org,"project",p,"https"] as const:["platform","https"] as const,
 orgHTTPS: (org: string) => ['org', org, 'https'] as const,
 certificateRecords: ['platform', 'https', 'records'] as const,
  setup: ['setup'] as const,
  me: ['me'] as const,
  org: (org: string) => ['org', org] as const,
  quota: (org: string) => ['org', org, 'quota'] as const,
  members: (org: string) => ['org', org, 'members'] as const,
  projectMembers: (org: string, p: string) => ['org', org, 'project', p, 'members'] as const,
  chatIdentities: ['account', 'chat-identities'] as const,
  audit: (org: string) => ['org', org, 'audit'] as const,
  artifacts: (org: string, project?: string) => ['org', org, 'artifacts', ...(project ? [project] : [])] as const,
  projects: (org: string) => ['org', org, 'projects'] as const,
  project: (org: string, p: string) => ['org', org, 'project', p] as const,
  environments: (org: string, p: string) => ['org', org, 'project', p, 'environments'] as const,
  services: (org: string, p: string) => ['org', org, 'project', p, 'services'] as const,
  projectDependencies: (org: string, p: string, env = '') => ['org', org, 'project', p, 'dependencies', env] as const,
  analyticsTracked: (org: string, p: string) => ['org', org, 'project', p, 'analytics', 'tracked'] as const,
  service: (org: string, s: string) => ['org', org, 'service', s] as const,
  check: (org: string, s: string) => ['org', org, 'service', s, 'check'] as const,
  regions: (org: string) => ['org', org, 'regions'] as const,
  // Under the service prefix, so a saved service refreshes its placement too.
  placement: (org: string, s: string, env: string) => ['org', org, 'service', s, 'placement', env] as const,
  nodeMigrations: (org: string, s: string, env: string) => ['org', org, 'service', s, 'node-migrations', env] as const,
  placementCheck: (org: string, s: string, env: string, regions: readonly string[]) => ['org', org, 'service', s, 'placement-check', env, ...regions] as const,
  instances: (org: string, s: string, env: string) => ['org', org, 'service', s, 'instances', env] as const,
  instanceDiagnostics: (org: string, instance: string) => ['org', org, 'instance', instance, 'diagnostics'] as const,
  databaseMembers: (org: string, s: string, env: string) => ['org', org, 'service', s, 'members', env] as const,
  databasePromotion: (org: string, s: string, env: string) => ['org', org, 'service', s, 'promotion', env] as const,
  deployments: (org: string, s: string, env: string) => ['org', org, 'service', s, 'deployments', env] as const,
  // Under the service prefix, so every mutation that refreshes the service refreshes it too.
  deploymentPages: (org: string, s: string, env: string, status: string) =>
    ['org', org, 'service', s, 'deployment-pages', env, status] as const,
  deployment: (org: string, d: string) => ['org', org, 'deployment', d] as const,
  deploymentApprovals: (org: string, d: string) => ['org', org, 'deployment', d, 'approvals'] as const,
  scaleEvents: (org: string, s: string, env: string) => ['org', org, 'service', s, 'scale-events', env] as const,
  orgReleasePolicy: (org: string) => ['org', org, 'release-policy'] as const,
  projectReleasePolicy: (org: string, p: string) => ['org', org, 'project', p, 'release-policy'] as const,
  pendingApprovals: (org: string) => ['org', org, 'approvals'] as const,
  buildLog: (org: string, d: string) => ['org', org, 'deployment', d, 'build-log'] as const,
  domains: (org: string, s: string, env: string) => ['org', org, 'service', s, 'domains', env] as const,
  metrics: (org: string, s: string, env: string, since: string) =>
    ['org', org, 'service', s, 'metrics', env, since] as const,
  edgeTraffic: (org: string, s: string, env: string, range: string) =>
    ['org', org, 'service', s, 'edge-traffic', env, range] as const,
  edgeTrafficPrefix: (org: string, s: string) =>
    ['org', org, 'service', s, 'edge-traffic'] as const,
  edgeRedirects: (org: string, s: string) =>
    ['org', org, 'service', s, 'edge-redirects'] as const,
  variables: (org: string, env: string) => ['org', org, 'env', env, 'variables'] as const,
  serviceFiles: (org: string, env: string, s: string) => ['org', org, 'env', env, 'service', s, 'files'] as const,
  shareLinks: (org: string, env: string) => ['org', org, 'env', env, 'share-links'] as const,
  config: (org: string, p: string, env: string) => ['org', org, 'project', p, 'config', env] as const,
  configVersions: (org: string, p: string, env: string) => ['org', org, 'project', p, 'config', env, 'versions'] as const,
  projectFlags: (org: string, p: string, env: string) => ['org', org, 'project', p, 'flags', env] as const,
  projectFlagVersions: (org: string, p: string, env: string) => ['org', org, 'project', p, 'flags', env, 'versions'] as const,
  orgFeatureFlags: (org: string) => ['org', org, 'feature-flags'] as const,
  configTokens: (org: string, p: string) => ['org', org, 'project', p, 'config-tokens'] as const,
  apiTokens: (org: string, p: string) => ['org', org, 'project', p, 'api-tokens'] as const,
  capabilities: (org: string, p: string) => ['org', org, 'project', p, 'capabilities'] as const,
  kv: (org: string, p: string, env: string) => ['org', org, 'project', p, 'kv', env] as const,
  // Each Valkey cell of a regional project is its own dataset: keys, values and stats sit under its region ('' is the home cell).
  kvCell: (org: string, p: string, env: string, region: string) => ['org', org, 'project', p, 'kv', env, CELL, region] as const,
  // Everything about one environment's queues sits under this prefix (list, detail, DLQ, ...).
  queues: (org: string, p: string, env: string) => ['org', org, 'project', p, 'queues', env] as const,
  queuesCell: (org: string, p: string, env: string, region: string) => ['org', org, 'project', p, 'queues', env, CELL, region] as const,
  queue: (org: string, p: string, env: string, name: string) => ['org', org, 'project', p, 'queues', env, 'q', name] as const,
  queueCell: (org: string, p: string, env: string, name: string, region: string) => ['org', org, 'project', p, 'queues', env, 'q', name, CELL, region] as const,
  alarms: (org: string, p: string, env: string) => ['org', org, 'project', p, 'alarms', env] as const,
  cron: (org: string, p: string) => ['org', org, 'project', p, 'cron'] as const,
  cronJobs: (org: string, p: string, env: string) => ['org', org, 'project', p, 'cron', 'jobs', env] as const,
  cronRuns: (org: string, p: string, job: string, env: string) => ['org', org, 'project', p, 'cron', 'runs', job, env] as const,
  cronRun: (org: string, p: string, run: string) => ['org', org, 'project', p, 'cron', 'run', run] as const,
  githubApp: ['github', 'app'] as const,
  githubAppSettings: ['platform', 'github-app'] as const,
  githubRepos: (org: string) => ['org', org, 'github', 'repos'] as const,
  githubInstallations: (org: string) => ['org', org, 'github', 'installations'] as const,
  gitConnections: (org: string) => ['org', org, 'git', 'connections'] as const,
  gitRepos: (org: string, connection: string) => ['org', org, 'git', 'connections', connection, 'repos'] as const,
  gitTrustedHosts: ['platform', 'git-trusted-hosts'] as const,
  nodes: ['nodes'] as const,
  nodeResources: ['nodes', 'resources'] as const,
  panelEndpoints: ['nodes', 'panel-endpoints'] as const,
  panelBackends: ['nodes', 'panel-backends'] as const,
  panelMove: ['nodes', 'panel-move'] as const,
  nodeMetrics: (node: string, since: string) => ['nodes', node, 'metrics', since] as const,
  nodeMetricsLastHour: (node: string) => ['nodes', node, 'metrics', 'last-hour'] as const,
  mesh: ['platform', 'mesh'] as const,
  updates: ['updates'] as const,
  nodeCleanup: ['platform', 'node-cleanup'] as const,
  systemStorage: ['platform', 'storage'] as const,
  platformStaticStorage: ['platform', 'static-storage'] as const,
  orgStaticStorage: (org: string) => ['org', org, 'static-storage'] as const,
  panelDomain: ['platform', 'panel-domain'] as const,
  platformDemo: ['platform', 'demo'] as const,
  platformFeatureFlags: ['platform', 'feature-flags'] as const,
  platformFeatureFlag: (key: string) => ['platform', 'feature-flags', key] as const,
  platformOrgFeatureFlags: (org: string) => ['platform', 'orgs', org, 'feature-flags'] as const,
  platformPublicPorts: ['platform', 'public-ports'] as const,
  platformSandboxSettings: ['platform', 'sandbox-settings'] as const,
  platformTelemetry: ['platform', 'telemetry'] as const,
  cloudProviders: ['platform', 'cloud-providers'] as const,
  machinePools: ['platform', 'machine-pools'] as const,
  machines: (includeDeleted = false) => ['platform', 'machines', includeDeleted ? 'all' : 'active'] as const,
  cloudKillSwitch: ['platform', 'cloud-kill-switch'] as const,
  runnerProfiles: (org: string) => ['org', org, 'runner-profiles'] as const,
  runnerJobs: (org: string, status = '') => ['org', org, 'runner-jobs', status] as const,
  sandboxes: (org: string) => ['org', org, 'sandboxes'] as const,
  sandboxesLists: (org: string) => ['org', org, 'sandboxes', 'list'] as const,
  sandboxesList: (org: string, status = '') => ['org', org, 'sandboxes', 'list', status] as const,
  sandbox: (org: string, sandbox: string) => ['org', org, 'sandboxes', 'item', sandbox] as const,
  sandboxStats: (org: string, sandbox: string) => ['org', org, 'sandboxes', 'item', sandbox, 'stats'] as const,
  sandboxTemplates: (org: string) => ['org', org, 'sandboxes', 'templates'] as const,
  sandboxFiles: (org: string, sandbox: string, path: string) => ['org', org, 'sandboxes', 'item', sandbox, 'files', path] as const,
  sandboxProcesses: (org: string, sandbox: string) => ['org', org, 'sandboxes', 'item', sandbox, 'processes'] as const,
  sandboxSnapshots: (org: string) => ['org', org, 'sandboxes', 'snapshots'] as const,
  sandboxUsage: (org: string, granularity = 'day', groupBy = 'org') =>
    ['org', org, 'sandboxes', 'usage', granularity, groupBy] as const,
  publicPorts: (org: string, s: string) => ['org', org, 'service', s, 'public-ports'] as const,
  platformOrgs: ['platform', 'orgs'] as const,
  links: (org: string, s: string) => ['org', org, 'service', s, 'links'] as const,
  databaseCatalog: ['database-catalog'] as const,
  databaseStorage: (org: string, s: string, env?: string) => ['org', org, 'service', s, 'storage', env ?? ''] as const,
  sharedDatabases: (org: string, project: string) => ['org', org, 'shared-databases', project] as const,
  connection: (org: string, s: string, env: string) => ['org', org, 'service', s, 'connection', env] as const,
  backups: (org: string, s: string) => ['org', org, 'service', s, 'backups'] as const,
  backupSettings: (org: string, s: string, env?: string) => ['org', org, 'service', s, 'backup-settings', env ?? ''] as const,
  backupRestores: (org: string, s: string, bak: string) => ['org', org, 'service', s, 'backups', bak, 'restores'] as const,
  backupRestore: (org: string, s: string, bak: string, rst: string) => ['org', org, 'service', s, 'backups', bak, 'restores', rst] as const,
  backupTarget: (org: string) => ['org', org, 'backup-target'] as const,
  projectBackupSettings: (org: string, project: string) => ['org', org, 'project', project, 'backup-settings'] as const,
  pitr: (org: string, s: string, env?: string) => ['org', org, 'service', s, 'pitr', env ?? ''] as const,
  pitrRestore: (org: string, s: string, restore: string) => ['org', org, 'service', s, 'pitr-restore', restore] as const,
  notifications: (org: string) => ['org', org, 'notifications'] as const,
  // Alerts and monitors: one prefix each so a write refreshes every view of them.
  alerts: (org: string) => ['org', org, 'alerts'] as const,
  alertKinds: (org: string) => ['org', org, 'alerts', 'kinds'] as const,
  alertRules: (org: string) => ['org', org, 'alerts', 'rules'] as const,
  alertIncidents: (org: string, state: string) => ['org', org, 'alerts', 'incidents', state] as const,
  /** Every list and count of incidents, whatever the state. */
  alertIncidentLists: (org: string) => ['org', org, 'alerts', 'incidents'] as const,
  alertSilences: (org: string) => ['org', org, 'alerts', 'silences'] as const,
  monitors: (org: string) => ['org', org, 'uptime'] as const,
  monitor: (org: string, m: string) => ['org', org, 'uptime', 'monitor', m] as const,
  serviceMonitors: (org: string, s: string, env: string) => ['org', org, 'uptime', 'service', s, env] as const,
  machineTokens: (org: string) => ['org', org, 'machine-tokens'] as const,
  deployHooks: (org: string, s: string) => ['org', org, 'service', s, 'deploy-hooks'] as const,
  statusPages: (org: string) => ['org', org, 'status-pages'] as const,
  statusPage: (org: string, p: string) => ['org', org, 'status-pages', p] as const,
  publicStatusPage: (slug: string) => ['public', 'status-page', slug] as const,
  publicTemplates: ['public', 'templates'] as const,
  templates: ['templates'] as const,
}

export const q = {
 projectHTTPS: (org:string,p:string)=>queryOptions({queryKey:qk.projectHTTPS(org,p),queryFn:()=>api.projectHTTPS(org,p),refetchInterval:(query)=>query.state.data?.certificates.some(c=>['pending','issuing','deploying'].includes(c.status))?3000:30000,refetchOnWindowFocus:'always'}),
 orgHTTPS: (org: string) => queryOptions({ queryKey: qk.orgHTTPS(org), queryFn: () => api.orgHTTPS(org), refetchInterval: (query) => query.state.data?.certificates.some(c => ['pending', 'issuing', 'deploying'].includes(c.status)) ? 3000 : 30000, refetchOnWindowFocus: 'always' }),
 certificateRecords: () => queryOptions({ queryKey: qk.certificateRecords, queryFn: api.certificateRecords, refetchInterval: (query) => query.state.data?.items.some(c => ['pending', 'issuing', 'deploying'].includes(c.status)) ? 3_000 : 30_000, refetchOnWindowFocus: 'always' }),
  setup: () => queryOptions({ queryKey: qk.setup, queryFn: api.setupStatus, staleTime: 60_000 }),
  me: () =>
    queryOptions({
      queryKey: qk.me,
      queryFn: async () => {
        try {
          return await api.me()
        } catch (e) {
          if (e instanceof ApiError && e.status === 401) return null
          throw e
        }
      },
      staleTime: 60_000,
    }),
  org: (org: string) => queryOptions({ queryKey: qk.org(org), queryFn: () => api.org(org) }),
  quota: (org: string) => queryOptions({ queryKey: qk.quota(org), queryFn: () => api.quota(org), refetchInterval: 15_000 }),
  members: (org: string) => queryOptions({ queryKey: qk.members(org), queryFn: () => api.members(org) }),
  artifacts: (org: string, project?: string) =>
    queryOptions({
      queryKey: qk.artifacts(org, project),
      queryFn: ({ signal }) => api.artifacts(org, project, signal),
      // An upload may finish while the gallery is open, without a deployment stream.
      refetchInterval: (query) => (servicesBusy(query.state.data?.items) ? 10_000 : 60_000),
    }),
  projects: (org: string) => queryOptions({ queryKey: qk.projects(org), queryFn: () => api.projects(org), staleTime: 60_000 }),
  project: (org: string, p: string) =>
    queryOptions({ queryKey: qk.project(org, p), queryFn: () => api.project(org, p), staleTime: 60_000 }),
  environments: (org: string, p: string) =>
    queryOptions({ queryKey: qk.environments(org, p), queryFn: () => api.environments(org, p), refetchInterval: 15_000 }),
  // Faster while a deployment runs, so preview readiness follows it without a reload.
  services: (org: string, p: string) =>
    queryOptions({ queryKey: qk.services(org, p), queryFn: () => api.services(org, p), refetchInterval: (query) => (servicesBusy(query.state.data?.items) ? 3_000 : 15_000) }),
  service: (org: string, s: string) =>
    queryOptions({ queryKey: qk.service(org, s), queryFn: () => api.service(org, s), staleTime: 60_000 }),
  instances: (org: string, s: string, env: string) =>
    queryOptions({ queryKey: qk.instances(org, s, env), queryFn: () => api.instances(org, s, env), refetchInterval: 15_000 }),
  // Not polled: each fetch makes the node's engine take a stats sample; the page refreshes by hand.
  instanceDiagnostics: (org: string, instance: string) =>
    queryOptions({ queryKey: qk.instanceDiagnostics(org, instance), queryFn: () => api.instanceDiagnostics(org, instance), staleTime: 0, gcTime: 0, retry: false }),
  databaseMembers: (org: string, s: string, env: string) =>
    queryOptions({ queryKey: qk.databaseMembers(org, s, env), queryFn: () => api.databaseMembers(org, s, env), refetchInterval: 10_000 }),
  databasePromotion: (org: string, s: string, env: string) =>
    queryOptions({ queryKey: qk.databasePromotion(org, s, env), queryFn: () => api.databasePromotion(org, s, env), refetchInterval: 15_000 }),
  check: (org: string, s: string) =>
    queryOptions({ queryKey: qk.check(org, s), queryFn: () => api.serviceCheck(org, s) }),
  deployments: (org: string, s: string, env: string) =>
    queryOptions({
      queryKey: qk.deployments(org, s, env),
      queryFn: () => api.deployments(org, s, env, 30),
    }),
  deployment: (org: string, d: string) =>
    queryOptions({ queryKey: qk.deployment(org, d), queryFn: () => api.deployment(org, d) }),
  deploymentApprovals: (org: string, d: string) =>
    queryOptions({ queryKey: qk.deploymentApprovals(org, d), queryFn: () => api.deploymentApprovals(org, d), refetchInterval: 10_000 }),
  scaleEvents: (org: string, s: string, env: string) =>
    queryOptions({ queryKey: qk.scaleEvents(org, s, env), queryFn: () => api.scaleEvents(org, s, 50), refetchInterval: 15_000 }),
  orgReleasePolicy: (org: string) => queryOptions({ queryKey: qk.orgReleasePolicy(org), queryFn: () => api.orgReleasePolicy(org) }),
  projectReleasePolicy: (org: string, p: string) =>
    queryOptions({ queryKey: qk.projectReleasePolicy(org, p), queryFn: () => api.projectReleasePolicy(org, p), refetchInterval: 60_000 }),
  pendingApprovals: (org: string) =>
    queryOptions({ queryKey: qk.pendingApprovals(org), queryFn: () => api.pendingApprovals(org), refetchInterval: 20_000 }),
  buildLog: (org: string, d: string) =>
    queryOptions({ queryKey: qk.buildLog(org, d), queryFn: () => api.buildLog(org, d), staleTime: Infinity }),
  domains: (org: string, s: string, env: string) =>
    queryOptions({ queryKey: qk.domains(org, s, env), queryFn: () => api.domains(org, s, env),
      refetchInterval: (query) => domainsRefetchInterval(query.state.data?.items),
      refetchOnWindowFocus: true,
    }),
  httpMetrics: (org: string, s: string, env: string, since: string) =>
    queryOptions({
      queryKey: ['org', org, 'service', s, 'http-metrics', env, since],
      queryFn: () => api.httpMetrics(org, s, env, since),
      placeholderData: metricPlaceholder<Awaited<ReturnType<typeof api.httpMetrics>>>(['org', org, 'service', s, 'http-metrics', env]),
      refetchInterval: 30_000,
    }),
  metrics: (org: string, s: string, env: string, since: string) =>
    queryOptions({
      queryKey: qk.metrics(org, s, env, since),
      queryFn: () => api.metrics(org, s, env, since),
      placeholderData: metricPlaceholder<Awaited<ReturnType<typeof api.metrics>>>(['org', org, 'service', s, 'metrics', env]),
      refetchInterval: 60_000,
    }),
  variables: (org: string, env: string) =>
    queryOptions({ queryKey: qk.variables(org, env), queryFn: () => api.variables(org, env) }),
  serviceFiles: (org: string, env: string, s: string) =>
    queryOptions({ queryKey: qk.serviceFiles(org, env, s), queryFn: () => api.serviceFiles(org, env, s) }),
  shareLinks: (org: string, env: string) =>
    queryOptions({ queryKey: qk.shareLinks(org, env), queryFn: () => api.shareLinks(org, env) }),
  config: (org: string, p: string, env: string) =>
    queryOptions({ queryKey: qk.config(org, p, env), queryFn: () => api.config(org, p, env) }),
  projectFlags: (org: string, p: string, env: string) =>
    queryOptions({ queryKey: qk.projectFlags(org, p, env), queryFn: () => api.projectFlags(org, p, env) }),
  orgFeatureFlags: (org: string) =>
    queryOptions({ queryKey: qk.orgFeatureFlags(org), queryFn: () => api.orgFeatureFlags(org), staleTime: 60_000 }),
  configTokens: (org: string, p: string) =>
    queryOptions({ queryKey: qk.configTokens(org, p), queryFn: () => api.configTokens(org, p) }),
  apiTokens: (org: string, p: string) =>
    queryOptions({ queryKey: qk.apiTokens(org, p), queryFn: () => api.apiTokens(org, p) }),
  // Follows the Valkey instance every 2 s while it is being created or deleted.
  capabilities: (org: string, p: string) =>
    queryOptions({
      queryKey: qk.capabilities(org, p),
      queryFn: () => api.capabilities(org, p),
      staleTime: 60_000,
      retry: false,
      // Also while a regional cell is being created: stops once every cell has settled.
      refetchInterval: (query) => (valkeyBusy(query.state.data) || cellsBusy(query.state.data?.valkey) ? 2_000 : false),
    }),
  // Stats move by themselves; follow them while the page is open. A region switch keeps the
  // previous cell's numbers on screen until the next cell's arrive.
  queues: (org: string, p: string, env: string, region = '') => {
    const queryKey = [...qk.queuesCell(org, p, env, region), 'list']
    return queryOptions({
      queryKey,
      queryFn: () => api.queues(org, p, env, region),
      retry: false,
      refetchInterval: 10_000,
      placeholderData: (prev, prevQuery) => (prevQuery && sameQueryOtherCell(prevQuery.queryKey, queryKey) ? prev : undefined),
    })
  },
  queue: (org: string, p: string, env: string, name: string, region = '') => {
    const queryKey = [...qk.queueCell(org, p, env, name, region), 'detail']
    return queryOptions({
      queryKey,
      queryFn: () => api.queue(org, p, env, name, region),
      retry: false,
      refetchInterval: 10_000,
      placeholderData: (prev, prevQuery) => (prevQuery && sameQueryOtherCell(prevQuery.queryKey, queryKey) ? prev : undefined),
    })
  },
  queueDeliveries: (org: string, p: string, env: string, name: string, region = '') => {
    const queryKey = [...qk.queueCell(org, p, env, name, region), 'deliveries']
    return queryOptions({
      queryKey,
      queryFn: () => api.queueDeliveries(org, p, env, name, 50, region),
      retry: false,
      refetchInterval: 10_000,
      placeholderData: (prev, prevQuery) => (prevQuery && sameQueryOtherCell(prevQuery.queryKey, queryKey) ? prev : undefined),
    })
  },
  alarmDeliveries: (org: string, p: string, env: string) =>
    queryOptions({
      queryKey: [...qk.alarms(org, p, env), 'deliveries'],
      queryFn: () => api.alarmDeliveries(org, p, env, 50),
      retry: false,
      refetchInterval: 10_000,
    }),
  gitConnections: (org: string) => queryOptions({ queryKey: qk.gitConnections(org), queryFn: () => api.gitConnections(org), staleTime: 30_000 }),
  gitRepos: (org: string, connection: string) =>
    queryOptions({ queryKey: qk.gitRepos(org, connection), queryFn: () => api.gitRepos(org, connection), staleTime: 60_000, retry: false }),
  gitTrustedHosts: () => queryOptions({ queryKey: qk.gitTrustedHosts, queryFn: api.gitTrustedHosts }),
  githubApp: () => queryOptions({ queryKey: qk.githubApp, queryFn: api.githubApp, staleTime: 60_000 }),
  githubAppSettings: () => queryOptions({ queryKey: qk.githubAppSettings, queryFn: api.githubAppSettings }),
  githubInstallations: (org: string) =>
    queryOptions({ queryKey: qk.githubInstallations(org), queryFn: () => api.githubInstallations(org), staleTime: 60_000 }),
  // The API caches repositories for a minute; no point asking more often.
  githubRepos: (org: string) =>
    queryOptions({ queryKey: qk.githubRepos(org), queryFn: () => api.githubRepos(org), staleTime: 60_000, retry: false }),
  nodeResources: () => queryOptions({ queryKey: qk.nodeResources, queryFn: api.nodeResources, refetchInterval: 15_000 }),
  platformOrgs: () => queryOptions({ queryKey: qk.platformOrgs, queryFn: api.platformOrgs, staleTime: 30_000 }),
  nodes: () =>
    queryOptions({
      queryKey: qk.nodes,
      queryFn: api.nodes,
      refetchInterval: (query) => nodesPollInterval(query.state.data?.items),
    }),
  panelEndpoints: () => queryOptions({ queryKey: qk.panelEndpoints, queryFn: api.panelEndpoints, refetchInterval: 15_000 }),
  // Platform admins only. Follows a running operation, also while its set-up restarts the panel.
  mesh: () => queryOptions({ queryKey: qk.mesh, queryFn: api.mesh, retry: false, refetchInterval: (query) => meshPollInterval(query.state.data) }),
  panelBackends: () => queryOptions({ queryKey: qk.panelBackends, queryFn: api.panelBackends }),
  nodeMetrics: (node: string, since: string) =>
    queryOptions({ queryKey: qk.nodeMetrics(node, since), queryFn: () => api.nodeMetrics(node, since), refetchInterval: 60_000 }),
  // A sliding window: `since` is taken at each fetch, so a page left open keeps asking for one hour.
  nodeMetricsLastHour: (node: string) =>
    queryOptions({
      queryKey: qk.nodeMetricsLastHour(node),
      queryFn: () => api.nodeMetrics(node, new Date(Date.now() - 3600e3).toISOString()),
      refetchInterval: 60_000,
      // One series per node: a focus or remount within the minute reuses it.
      staleTime: 55_000,
    }),
  // Platform admins only. Polls fast while an upgrade runs and while the panel restarts itself
  // (requests fail until the new binary serves; the last good status stays in the cache).
  updates: () =>
    queryOptions({
      queryKey: qk.updates,
      queryFn: api.updates,
      retry: false,
      refetchOnWindowFocus: true,
      refetchInterval: (query) => pollInterval(query.state.data, query.state.status === 'error' || !!query.state.error),
      refetchIntervalInBackground: true,
    }),
  // The certificate is ordered in the background: follow it while pending, and slowly while a
  // failed order waits for its retry.
  nodeCleanup: () => queryOptions({
    queryKey: qk.nodeCleanup,
    queryFn: api.nodeCleanup,
    refetchInterval: (query) => query.state.data?.running && !query.state.error ? 2_000 : false,
  }),
  // Measuring walks every volume on every node: the panel and agents cache it, and so does this.
  systemStorage: () => queryOptions({
    queryKey: qk.systemStorage,
    queryFn: () => api.systemStorage(),
    staleTime: 30_000,
    refetchOnWindowFocus: false,
  }),
  platformStaticStorage: () => queryOptions({
    queryKey: qk.platformStaticStorage,
    queryFn: () => api.platformStaticStorage(),
    retry: false,
  }),
  orgStaticStorage: (org: string) => queryOptions({
    queryKey: qk.orgStaticStorage(org),
    queryFn: () => api.orgStaticStorage(org),
    retry: false,
  }),
  panelDomain: () =>
    queryOptions({
      queryKey: qk.panelDomain,
      queryFn: api.panelDomain,
      retry: false,
      refetchInterval: (query) => {
        const d = query.state.data
        if (!d?.domain) return false
        return d.cert.status === 'pending' ? 5_000 : d.cert.status === 'failed' ? 30_000 : false
      },
    }),
  platformPublicPorts: () => queryOptions({ queryKey: qk.platformPublicPorts, queryFn: api.platformPublicPorts, retry: false }),
  platformSandboxSettings: () =>
    queryOptions({ queryKey: qk.platformSandboxSettings, queryFn: api.platformSandboxSettings, retry: false }),
  platformDemo: () =>
    queryOptions({ queryKey: qk.platformDemo, queryFn: api.platformDemo, retry: false }),
  platformFeatureFlags: () =>
    queryOptions({ queryKey: qk.platformFeatureFlags, queryFn: api.platformFeatureFlags, retry: false }),
  platformFeatureFlag: (key: string) =>
    queryOptions({ queryKey: qk.platformFeatureFlag(key), queryFn: () => api.platformFeatureFlag(key), retry: false }),
  platformOrgFeatureFlags: (org: string) =>
    queryOptions({ queryKey: qk.platformOrgFeatureFlags(org), queryFn: () => api.platformOrgFeatureFlags(org), retry: false }),
  sandboxTemplates: (org: string) =>
    queryOptions({ queryKey: qk.sandboxTemplates(org), queryFn: () => api.sandboxTemplates(org), staleTime: 5 * 60_000 }),
  sandboxes: (org: string, status: SandboxStatus | '' = '') =>
    queryOptions({
      queryKey: qk.sandboxesList(org, status),
      queryFn: () => api.sandboxes(org, { status }),
      refetchInterval: (query) => (query.state.data?.items.some(sandboxActive) ? 5_000 : 15_000),
    }),
  sandbox: (org: string, sandbox: string) =>
    queryOptions({
      queryKey: qk.sandbox(org, sandbox),
      queryFn: () => api.sandbox(org, sandbox),
      refetchInterval: (query) => (query.state.data && sandboxActive(query.state.data) ? 5_000 : false),
    }),
  sandboxStats: (org: string, sandbox: string, running: boolean) =>
    queryOptions({
      queryKey: qk.sandboxStats(org, sandbox),
      queryFn: () => api.sandboxStats(org, sandbox),
      refetchInterval: running ? 10_000 : false,
      retry: false,
    }),
  sandboxFiles: (org: string, sandbox: string, path: string) =>
    queryOptions({
      queryKey: qk.sandboxFiles(org, sandbox, path),
      queryFn: () => api.listSandboxFiles(org, sandbox, path, 1),
      retry: false,
    }),
  sandboxSnapshots: (org: string) =>
    queryOptions({
      queryKey: qk.sandboxSnapshots(org),
      queryFn: () => api.sandboxSnapshots(org),
      retry: false,
    }),
  sandboxProcesses: (org: string, sandbox: string, running: boolean) =>
    queryOptions({
      queryKey: qk.sandboxProcesses(org, sandbox),
      queryFn: () => api.sandboxProcesses(org, sandbox),
      refetchInterval: running ? 5_000 : false,
      retry: false,
    }),
  sandboxUsage: (
    org: string,
    granularity: 'day' | 'hour' = 'day',
    groupBy: 'org' | 'project' | 'external_user' | 'template' | 'sandbox' = 'org',
  ) =>
    queryOptions({
      queryKey: qk.sandboxUsage(org, granularity, groupBy),
      queryFn: () => api.sandboxUsage(org, { granularity, group_by: groupBy }),
      retry: false,
    }),
  publicPorts: (org: string, s: string) => queryOptions({ queryKey: qk.publicPorts(org, s), queryFn: () => api.publicPorts(org, s), refetchInterval: 15_000 }),
  cloudProviders: () => queryOptions({ queryKey: qk.cloudProviders, queryFn: () => api.cloudProviders(), retry: false }),
  machinePools: () => queryOptions({ queryKey: qk.machinePools, queryFn: () => api.machinePools(), retry: false }),
  machines: (includeDeleted = false) =>
    queryOptions({
      queryKey: qk.machines(includeDeleted),
      queryFn: () => api.machines({ include_deleted: includeDeleted }),
      refetchInterval: 10_000,
      retry: false,
    }),
  cloudKillSwitch: () => queryOptions({ queryKey: qk.cloudKillSwitch, queryFn: () => api.cloudKillSwitch(), retry: false }),
  runnerProfiles: (org: string) => queryOptions({ queryKey: qk.runnerProfiles(org), queryFn: () => api.runnerProfiles(org), retry: false }),
  runnerJobs: (org: string, status: RunnerJobStatus | '' = '') =>
    queryOptions({
      queryKey: qk.runnerJobs(org, status),
      queryFn: () => api.runnerJobs(org, { status, limit: 100 }),
      refetchInterval: 8_000,
      retry: false,
    }),
  links: (org: string, s: string) => queryOptions({ queryKey: qk.links(org, s), queryFn: () => api.links(org, s) }),
  databaseCatalog: () => queryOptions({ queryKey: qk.databaseCatalog, queryFn: () => api.databaseCatalog(), staleTime: 10 * 60_000 }),
  databaseStorage: (org: string, s: string, env?: string) =>
    queryOptions({ queryKey: qk.databaseStorage(org, s, env), queryFn: () => api.databaseStorage(org, s, env), staleTime: 30_000 }),
  sharedDatabases: (org: string, project: string) =>
    queryOptions({ queryKey: qk.sharedDatabases(org, project), queryFn: () => api.sharedDatabases(org, project) }),
  projectDependencies: (org: string, project: string, env?: string) =>
    queryOptions({
      queryKey: qk.projectDependencies(org, project, env ?? ''),
      queryFn: () => api.projectDependencies(org, project, env || undefined),
    }),
  connection: (org: string, s: string, env: string) =>
    queryOptions({ queryKey: qk.connection(org, s, env), queryFn: () => api.connection(org, s, env), refetchInterval: 15_000 }),
  backups: (org: string, s: string) =>
    queryOptions({
      queryKey: qk.backups(org, s),
      queryFn: () => api.backups(org, s),
      // A running backup finishes in the background; follow it without a stream.
      refetchInterval: (query) => (query.state.data?.items.some((b) => b.status === 'running') ? 3_000 : false),
    }),
  backupSettings: (org: string, s: string, env?: string) =>
    queryOptions({
      queryKey: qk.backupSettings(org, s, env),
      queryFn: () => api.serviceBackupSettings(org, s, env),
      retry: false,
    }),
  backupRestore: (org: string, s: string, bak: string, rst: string) =>
    queryOptions({
      queryKey: qk.backupRestore(org, s, bak, rst),
      queryFn: () => api.backupRestoreStatus(org, s, bak, rst),
      refetchInterval: (query) => (query.state.data && ['succeeded', 'failed'].includes(query.state.data.status) ? false : 2_000),
    }),
  // 404 stays an error; the card renders nothing for pitr_unsupported (no retry: it never changes).
  pitr: (org: string, s: string, env?: string) =>
    queryOptions({
      queryKey: qk.pitr(org, s, env),
      queryFn: () => api.pitr(org, s, env),
      retry: false,
      // Lag and ranges move on their own; a base backup or a restore moves faster.
      refetchInterval: (query) => {
        const v = query.state.data
        if (!v?.enabled) return false
        return v.bases.some((b) => b.status === 'running') ? 3_000 : 30_000
      },
    }),
  pitrRestore: (org: string, s: string, restore: string) =>
    queryOptions({
      queryKey: qk.pitrRestore(org, s, restore),
      queryFn: () => api.pitrRestoreStatus(org, s, restore),
      refetchInterval: (query) => (query.state.data && ['succeeded', 'failed'].includes(query.state.data.status) ? false : 3_000),
    }),
  backupTarget: (org: string) => queryOptions({ queryKey: qk.backupTarget(org), queryFn: () => api.backupTarget(org) }),
  projectBackupSettings: (org: string, project: string) =>
    queryOptions({ queryKey: qk.projectBackupSettings(org, project), queryFn: () => api.projectBackupSettings(org, project) }),
  notifications: (org: string) =>
    queryOptions({ queryKey: qk.notifications(org), queryFn: () => api.notifications(org), retry: false }),
  alertKinds: (org: string) =>
    queryOptions({ queryKey: qk.alertKinds(org), queryFn: () => api.alertKinds(org), staleTime: 5 * 60_000, retry: false }),
  alertRules: (org: string) => queryOptions({ queryKey: qk.alertRules(org), queryFn: () => api.alertRules(org), retry: false }),
  alertSilences: (org: string) => queryOptions({ queryKey: qk.alertSilences(org), queryFn: () => api.alertSilences(org), retry: false }),
  projectMembers: (org: string, p: string) => queryOptions({ queryKey: qk.projectMembers(org, p), queryFn: () => api.projectMembers(org, p), retry: false }),
  chatIdentities: () => queryOptions({ queryKey: qk.chatIdentities, queryFn: () => api.chatIdentities(), retry: false }),
  // Probes run every 30 s at the fastest; follow them without a manual reload.
  monitors: (org: string) =>
    queryOptions({ queryKey: [...qk.monitors(org), 'list'] as const, queryFn: () => api.monitors(org), refetchInterval: 30_000, retry: false }),
  monitor: (org: string, m: string) =>
    queryOptions({ queryKey: qk.monitor(org, m), queryFn: () => api.monitor(org, m), refetchInterval: 30_000 }),
  serviceMonitors: (org: string, s: string, env: string) =>
    queryOptions({ queryKey: qk.serviceMonitors(org, s, env), queryFn: () => api.serviceMonitors(org, s, env), refetchInterval: 60_000, retry: false }),
  publicTemplates: () =>
    queryOptions({
      queryKey: qk.publicTemplates,
      queryFn: async () => (await api.publicTemplates()).items,
      staleTime: 60_000,
    }),
  templates: () =>
    queryOptions({
      queryKey: qk.templates,
      queryFn: async () => {
        try {
          return (await api.templates()).items
        } catch {
          return []
        }
      },
      staleTime: Infinity,
    }),
}

/** The service's summary for one environment, from GET /projects/{p}/services. */
/** Some service has a deployment in flight in some environment. */
export function servicesBusy(items: ServiceWithStatus[] | undefined): boolean {
  return !!items?.some((s) => s.environments?.some((e) => !!e.status && !TERMINAL_STATUSES.includes(e.status)))
}

export function serviceStatusFor(svc: ServiceWithStatus, envId: string): ServiceEnvStatus | undefined {
  return svc.environments?.find((x) => x.environment_id === envId)
}

/** The Valkey instance is changing state (being created or deleted). */
export function valkeyBusy(c: ProjectCapabilities | undefined): boolean {
  const st = c?.valkey?.status
  return st === 'provisioning' || st === 'deleting'
}

/** Whether a sandbox is still active or transitioning and worth polling. */
export function sandboxActive(s: Pick<Sandbox, 'status'>): boolean {
  return (
    s.status === 'creating' ||
    s.status === 'running' ||
    s.status === 'stopping' ||
    s.status === 'starting' ||
    s.status === 'pausing' ||
    s.status === 'resuming'
  )
}

import type {
  DemoStatus,
  DemoSweepReport,
  DomainDNSRecord,
  PlatformPublicPortsSettings,
  PublicPortInput,
  Sandbox,
  SandboxCreateInput,
  SandboxExecInput,
  SandboxExecResult,
  SandboxExposePortInput,
  SandboxExposePortResponse,
  SandboxFileListResponse,
  SandboxFileReadResponse,
  SandboxFileWriteInput,
  SandboxFileWriteResponse,
  SandboxPlatformSettings,
  SandboxProcess,
  SandboxProcessStartInput,
  SandboxResumeResponse,
  SandboxSnapshot,
  SandboxStats,
  SandboxStatus,
  SandboxTokenIssueInput,
  SandboxTokenIssueResponse,
  SandboxUsageQuery,
  SandboxUsageResponse,
  CustomSandboxTemplate,
  CustomSandboxTemplateInput,
  CustomSandboxTemplateUpdate,
  SandboxTemplatesResponse,
  ServicePublicPortsResponse,
  ValkeyMode,
  CloudProvider,
  CloudProviderInput,
  CloudProviderPatch,
  CloudRegionOption,
  CloudInstanceTypeOption,
  MachinePool,
  MachinePoolInput,
  MachineInstance,
  CloudKillSwitch,
  RunnerProfile,
  RunnerProfileInput,
  ColdArchiveCompactionReport,
  ColdArchiveDataset,
  ColdArchivePartition,
  DuckDBBinaryStatus,
  DuckQueryRequest,
  DuckQueryResult,
  RunnerJob,
  RunnerJobStatus,
  TelemetryPlatformPutInput,
  TelemetryPlatformView,
  FeatureFlag,
  FlagEvalResult,
  OrgEffectiveFeatureFlags,
  OrgFeatureFlagWithOrg,
  OrgFlagAssignment,
  OrgPlatformFlagsView,
  PlatformFeatureFlag,
  PlatformFeatureFlagInput,
  ProjectFlagsDocument,
  ProjectFlagsEvalResponse,
  ProjectFlagVersion,
  ProjectFlagVersionDetail,
} from './types'
import { regionQuery } from './valkey-cells'
// Typed client for docs/API.md. Every call goes through request(); SSE through openStream().
import type {
  AnalyticsCandidate,
  AnalyticsConnection,
  AnalyticsProvider,
  AnalyticsTrackedService,
  EdgeRedirect,
  EdgeTrafficRange,
  EdgeTrafficReport,
  NodeCleanupSettings,
  NodeCleanupState,
  StorageCleanupRequest,
  StorageCleanupView,
  StorageVolumeResult,
  SystemStorage,
  StaticStorageConfigView,
  ArtifactDiff,
  ArtifactList,
  ArtifactPublish,
  StaticManifest,
  StaticStorageConfigInput,
  RegistryCredential, RegistryCredentialInput, RegistryCheck, OrgVariable, OrgVariableInput, OrgVariableTarget, OrgVariableWrite, InheritedVariable, ProductionState, BuildIntegration, DatabaseCatalog, DatabaseStorage,
  AccountPolicy, MailSettings, AccountSecurity, PlatformUser, SignInResult, TotpEnrollment, PasskeyItem, PlatformSso, SignInMethods, SsoProviderId, SsoProviderInput, SsoProviderView, WebAuthnFlow, CliApproval, CliAuthView, CliGrant, MailSettingsInput, Invitation, AccountLink, InvitationInfo,
  MachineToken, MachineTokenCreateInput, MachineTokenCreated,
  DeployHook, DeployHookCreateInput, DeployHookCreated,
  StatusPage, StatusPageDetail, StatusPageInput, StatusPageItem, StatusPageItemInput,
  StatusIncident, StatusIncidentInput, StatusIncidentState, PublicStatusPage,
  ProjectHTTPS,
  CertificateRecord,
  PlatformOrgsList,
 DatabaseRows,
 DatabaseQueryInput,
 DatabaseQueryResult,
  AuditEntry,
  BerthNode,
  NodeMemory,
  NodePatch,
  DrainResult,
  PanelBackends,
  PanelEndpoints,
  CapabilityName,
  CronJob,
  D2View,
  CronJobInput,
  CronRun,
  KvInput,
  KvItem,
  KvValue,
  ProjectCapabilities,
  PlacementConflict,
  PlacementPlan, ServiceMigration, ServiceMigrationsView, PanelMove, PanelMoveStatus,
  RegionOption,
  DeadLetter,
  DlqSelection,
  Queue,
  AlarmsPage,
  AlarmTargetInput,
  PendingAlarm,
  QueueDelivery,
  QueueDetail,
  QueueInput,
  QueueMessage,
  SendMessageInput,
  SendMessageResult,
  CheckHint,
  ConfigDocument,
  ConfigToken,
  ConfigVersion,
  ConfigVersionDetail,
  CopyVariablesResult,
  CreateServiceInput,
  ApprovalsView,
  OrgReleasePolicyView,
  ProjectReleasePolicyView,
  ReleasePolicyBody,
  ScaleEvent,
  ServicePauseResult,
  ServiceResumeResult,
  ServiceWakeResult,
  Deployment,
  DeploymentDetail,
  DeployEvent,
  DeployStatus,
  GitConnection,
  GitConnectionInput,
  GitRepo,
  GitHubApp,
  GitHubAppStatus,
  GitHubInstallationView,
  GitHubManifestInput,
  GitHubManifestStart,
  GitHubRepo,
  Domain,
  Environment,
  HTTPMetrics,
  JoinTokenResult,
  List,
  LogLine,
  LogContext,
  LogDrain,
  LogDrainInput,
  LogDrainTestResult,
  LogRetention,
  LogSearchPage,
  RuntimeLogHit,
  BuildLogHit,
  Me,
  Member,
  Org,
  OrgQuota,
  NodeResourceList,
  AccessScope,
  ChatIdentity,
  ChatIdentityPairing,
  Project,
  ProjectGrant,
  ProjectMember,
  ProjectProtection,
  ProjectRole,
  ProjectToolbar,
  Role,
  Service,
  ServiceMetricsResponse,
  ShareLink,
  ApiToken,
  ApiTokenPermission,
  ServiceWithStatus,
  ServiceInstance,
  InstanceDiagnostics,
  DatabaseMembers,
  PromotionAssessment,
  PromotionOutcome,
  Backup,
  BackupDownloadInput,
  BackupDownloadResponse,
  BackupRestore,
  BackupRestoreInput,
  BackupSchedule,
  BackupScheduleView,
  BackupTarget,
  BackupTargetInput,
  ServiceBackupSettings,
  ServiceBackupSettingsInput,
  PitrBase,
  PitrRestore,
  PitrView,
  ChannelInput,
  DatabaseKind,
  DatabaseView,
  PreviewDatabaseMode,
  PreviewModeChange,
  ProjectDependenciesView,
  ServiceDependency,
  AddServiceDependencyInput,
  SharedDatabase,
  DatabaseConnection,
  DatabaseCredentials,
  ExternalAccessInput,
  ExternalAccessResult,
  ImportResult,
  NotificationSettings,
  NotifyTestInput,
  NotifyTestResult,
  PanelDnsCheck,
  PanelDomainInput,
  PanelDomainState,
  Template,
  TemplateDatabaseChoice,
  UpdateSettingsInput,
  UpdateStatus,
  User,
  ServiceFile,
  ServiceFileInput,
  Variable,
  VariableInput,
} from './types'
import type { AlertIncident, AlertKindInfo, AlertRule, AlertRuleInput, AlertRuleParams, AlertSilence, AlertSilenceInput, IncidentState, MonitorInput, UptimeMonitor } from './alerts'

/** Lists may arrive as null from older panels; the UI always gets arrays. */
function normConnection(c: DatabaseConnection): DatabaseConnection {
  return { ...c, external: { ...c.external, allow_cidrs: c.external.allow_cidrs ?? [], allowlist_enforced: c.external.allowlist_enforced ?? null } }
}

export const API_BASE = '/api/v1'
const CSRF_COOKIE = 'berth_csrf'
const HOST_CSRF_COOKIE = '__Host-berth_csrf'
const CSRF_HEADER = 'X-Berth-CSRF'
const MOCK = import.meta.env.VITE_MOCK === '1'

export type ErrorCode =
  | 'not_found'
  | 'conflict'
  | 'version_conflict'
  | 'invalid'
  | 'forbidden'
  | 'unauthorized'
  | 'quota_exceeded'
  | 'rate_limited'
  | 'too_large'
  | 'unavailable'
  | 'not_implemented'
  | 'internal'
  | 'github_error'
  | 'confirm_required'
  | 'capability_disabled'
  | 'write_outcome_unknown'
  | 'database_busy'
  | 'database_permission'
  | 'query_timeout'
  | 'network'
  | 'no_provider_for_zone'
  | 'ambiguous_provider'
  | 'shared_name_not_owned'
  | 'provider_in_use'
  | 'provider_shared_in_use'
  | 'certificate_pending'
  | 'publicly_trusted'
  | 'analytics_in_use'
  | 'reauth_required'
  | 'bad_code'
  | 'two_factor_required'
  | 'data_migration_required'
  | 'release_frozen'
  | 'pitr_unsupported'
  | 'pitr_unavailable'
  | 'pitr_window'
  | 'pitr_out_of_range'
  | 'quorum'
  | 'cluster_busy'
  | 'still_finishing'
  | 'not_ready'

const KNOWN_CODES = new Set<string>([
  'not_found',
  'conflict',
  'version_conflict',
  'invalid',
  'forbidden',
  'unauthorized',
  'quota_exceeded',
  'rate_limited',
  'too_large',
  'unavailable',
  'not_implemented',
  'internal',
  'github_error',
  'confirm_required',
  'capability_disabled',
  'write_outcome_unknown',
  'no_provider_for_zone',
  'ambiguous_provider',
  'shared_name_not_owned',
  'provider_in_use',
  'provider_shared_in_use',
  'certificate_pending',
  'publicly_trusted',
  'analytics_in_use',
  'reauth_required',
  'bad_code',
  'two_factor_required',
  'database_busy',
  'database_permission',
  'query_timeout',
  'data_migration_required',
  'release_frozen',
  'pitr_unsupported',
  'pitr_unavailable',
  'pitr_window',
  'pitr_out_of_range',
  'quorum',
  'cluster_busy',
  'still_finishing',
  'not_ready',
])

/** Error envelope: {"error": {"code", "message", "field?"}}. */
export class ApiError extends Error {
  readonly status: number
  readonly code: ErrorCode
  readonly field?: string
  readonly retryAfter?: number
  /** `ambiguous_provider` only: the DNS provider ids the client may offer to choose from. */
  readonly candidates?: string[]
  /** False when the response had no JSON error envelope (e.g. a proxy's 502 page). */
  readonly envelope: boolean
  /** `data_migration_required` only: why the region list would leave data outside it. */
  readonly conflicts?: PlacementConflict[]
  constructor(status: number, code: ErrorCode, message: string, field?: string, retryAfter?: number, envelope = true, candidates?: string[], conflicts?: PlacementConflict[]) {
    super(message)
    this.name = 'ApiError'
    this.status = status
    this.code = code
    this.field = field
    this.retryAfter = retryAfter
    this.envelope = envelope
    this.candidates = candidates
    this.conflicts = conflicts
  }
}

/** The conflicts of a 409 `data_migration_required`, else undefined. */
export function placementConflicts(err: unknown): PlacementConflict[] | undefined {
  return err instanceof ApiError && err.code === 'data_migration_required' ? (err.conflicts ?? []) : undefined
}

const STATUS_CODES: Record<number, ErrorCode> = {
  401: 'unauthorized',
  403: 'forbidden',
  404: 'not_found',
  409: 'conflict',
  413: 'too_large',
  422: 'invalid',
  429: 'rate_limited',
  502: 'github_error',
  501: 'not_implemented',
  503: 'unavailable',
}

// Go encodes an unset time.Time as year 1; treat it as absent so `x ?? fallback` works.
const ZERO_TIME = '0001-01-01T00:00:00Z'
function reviver(_k: string, v: unknown) {
  return v === ZERO_TIME ? undefined : v
}

type FetchLike = (input: string, init: RequestInit) => Promise<Response>

let mockFetch: Promise<FetchLike> | null = null
function transport(): Promise<FetchLike> {
  if (MOCK) {
    // localStorage berth.mockDelay (ms) slows the mock so loading states can be seen.
    mockFetch ??= import('../mock/server').then((m) => async (input: string, init: RequestInit) => {
      const delay = Number(localStorage.getItem('berth.mockDelay')) || 0
      if (delay > 0) await new Promise((r) => setTimeout(r, delay))
      return m.mockFetch(input, init)
    })
    return mockFetch
  }
  return Promise.resolve((input, init) => fetch(input, init))
}

export function readCookie(name: string): string | undefined {
  if (typeof document === 'undefined') return undefined
  let found: string | undefined
  for (const part of document.cookie.split(';')) {
    const [k, ...v] = part.trim().split('=')
    if (k === name) {
      if (found !== undefined) return undefined
      found = decodeURIComponent(v.join('='))
    }
  }
  return found
}

export function readCSRFCookie(): string | undefined {
  return readCookie(HOST_CSRF_COOKIE) ?? readCookie(CSRF_COOKIE)
}

type Query = Record<string, string | number | boolean | undefined | null>

function withQuery(path: string, q?: Query): string {
  if (!q) return path
  const p = new URLSearchParams()
  for (const [k, v] of Object.entries(q)) {
    // An explicitly empty base is a compare-and-set for the first publish.
    if (v === undefined || v === null || (v === '' && k !== 'base_deployment_id')) continue
    p.set(k, String(v))
  }
  const s = p.toString()
  return s ? `${path}?${s}` : path
}

interface RequestOptions {
  method?: 'GET' | 'POST' | 'PUT' | 'PATCH' | 'DELETE'
  body?: unknown
  /** Binary upload; retains the same session, CSRF and error handling as JSON requests. */
  rawBody?: Blob
  onUploadProgress?: (bytes: number, total: number) => void
  query?: Query
  /** Expect text/plain instead of JSON. */
  text?: boolean
  /** Expect binary Blob instead of JSON. */
  blob?: boolean
  signal?: AbortSignal
}

/** Advisories a successful mutating request carried (Berth-Warnings: a JSON string array). */
type WarningListener = (messages: string[]) => void
const warningListeners = new Set<WarningListener>()

export function onServerWarnings(fn: WarningListener): () => void {
  warningListeners.add(fn)
  return () => warningListeners.delete(fn)
}

function emitWarnings(res: Response) {
  const raw = res.headers?.get('Berth-Warnings')
  if (!raw) return
  try {
    const list = JSON.parse(raw) as unknown
    if (Array.isArray(list) && list.length > 0) warningListeners.forEach((f) => f(list.map(String)))
  } catch {
    // A malformed header is not worth failing a request that succeeded.
  }
}

// XMLHttpRequest exposes upload progress on browsers that buffer fetch request streams.
// Adapt the result to Response so CSRF, server warnings and API errors stay on the same path.
function upload(url: string, headers: Record<string, string>, body: Blob, progress: NonNullable<RequestOptions['onUploadProgress']>) {
  return new Promise<Response>((resolve, reject) => {
    const req = new XMLHttpRequest()
    req.open('POST', url)
    for (const [key, value] of Object.entries(headers)) req.setRequestHeader(key, value)
    req.upload.onprogress = e => progress(e.loaded, e.lengthComputable ? e.total : body.size)
    req.onerror = req.onabort = () => reject(new Error('upload interrupted'))
    req.onload = () => {
      const responseHeaders = new Headers()
      for (const name of ['Retry-After', 'Berth-Warnings']) {
        const value = req.getResponseHeader(name)
        if (value) responseHeaders.set(name, value)
      }
      resolve(new Response(req.responseText || null, { status: req.status, statusText: req.statusText, headers: responseHeaders }))
    }
    req.send(body)
  })
}

export async function request<T>(path: string, opts: RequestOptions = {}): Promise<T> {
  const method = opts.method ?? 'GET'
  const headers: Record<string, string> = {
    Accept: opts.blob ? '*/*' : opts.text ? 'text/plain' : 'application/json',
  }
  if (opts.body !== undefined) headers['Content-Type'] = 'application/json'
  if (opts.rawBody !== undefined) headers['Content-Type'] = opts.rawBody.type || 'application/octet-stream'
  if (method !== 'GET') {
    const csrf = readCSRFCookie()
    if (csrf) headers[CSRF_HEADER] = csrf
  }
  const doFetch = await transport()
  let res: Response
  try {
    const url = API_BASE + withQuery(path, opts.query)
    res = !MOCK && method === 'POST' && opts.rawBody && opts.onUploadProgress
      ? await upload(url, headers, opts.rawBody, opts.onUploadProgress)
      : await doFetch(url, {
          method,
          headers,
          credentials: 'same-origin',
          body: opts.rawBody ?? (opts.body === undefined ? undefined : JSON.stringify(opts.body)),
          signal: opts.signal,
        })
  } catch (e) {
    if (e instanceof DOMException && e.name === 'AbortError') throw e
    throw new ApiError(0, 'network', 'network error')
  }
  if (!res.ok) throw await toApiError(res)
  emitWarnings(res)
  if (opts.blob) return (await res.blob()) as T
  if (opts.text) return (await res.text()) as T
  if (res.status === 204) return undefined as T
  const raw = await res.text()
  return (raw ? JSON.parse(raw, reviver) : undefined) as T
}

async function toApiError(res: Response): Promise<ApiError> {
  const fallback = STATUS_CODES[res.status] ?? 'internal'
  const header = res.headers.get('Retry-After')
  const seconds = header === null ? NaN : /^\d+$/.test(header) ? Number(header) : Math.ceil((Date.parse(header) - Date.now()) / 1000)
  const retryAfter = Number.isFinite(seconds) ? Math.max(0, seconds) : undefined
  try {
    const body = (await res.json()) as { error?: { code?: string; message?: string; field?: string; candidates?: string[]; conflicts?: PlacementConflict[] } }
    if (body?.error) {
      const code = body.error.code && KNOWN_CODES.has(body.error.code) ? (body.error.code as ErrorCode) : fallback
      return new ApiError(
        res.status,
        code,
        body.error.message ?? res.statusText,
        body.error.field || undefined,
        retryAfter,
        true,
        body.error.candidates,
        Array.isArray(body.error.conflicts) ? body.error.conflicts : undefined,
      )
    }
  } catch {
    // not JSON
  }
  return new ApiError(res.status, fallback, res.statusText, undefined, retryAfter, false)
}

/**
 * Every list endpoint answers `{items, next}`. Anything without an `items` array is a contract
 * break and fails loudly; a missing or null `next` just means "no more pages".
 */
export function asList<T>(v: unknown, path = ''): List<T> {
  const o = v as Partial<List<T>> | null | undefined
  if (!o || typeof o !== 'object' || !Array.isArray(o.items)) {
    throw new ApiError(0, 'internal', `unexpected list response from ${path || 'server'}`)
  }
  return { items: o.items, next: typeof o.next === 'string' ? o.next : '' }
}

async function list<T>(path: string, query?: Query): Promise<List<T>> {
  return asList<T>(await request<unknown>(path, { query }), path)
}

const o = (org: string) => `/orgs/${encodeURIComponent(org)}`
const id = encodeURIComponent
const envp = (org: string, project: string, env: string) => `${o(org)}/projects/${id(project)}/environments/${id(env)}`
const qp = (org: string, project: string, env: string) => `${envp(org, project, env)}/queues`
const ap = (org: string, project: string, env: string) => `${envp(org, project, env)}/alarms`

/**
 * SSO sign-in is a top-level navigation, not a fetch. The mock backend has no provider to
 * visit, so it lands straight on the outcome: Google as an unlinked identity, OIDC as success.
 */
export function ssoStartUrl(provider: SsoProviderId, next?: string): string {
  if (MOCK) return provider === 'google' ? '/login?sso_error=unbound' : '/?mock=in'
  return withQuery(`${API_BASE}/auth/sso/${encodeURIComponent(provider)}/start`, { next })
}

const httpsPath=(org:string,project:string)=>org&&project?`/orgs/${id(org)}/projects/${id(project)}/https`:'/platform/https'
export const api = {
  registration: () => request<AccountPolicy>('/auth/registration'),
  register: (body: {email: string; password: string; name: string; org_name: string; org_slug?: string}) => request<{user: User; org: Org}>('/auth/register', {method: 'POST', body}),
  accountPolicy: () => request<AccountPolicy>('/platform/accounts'),
  saveAccountPolicy: (body: AccountPolicy) => request<AccountPolicy>('/platform/accounts', {method: 'PATCH', body}),
  platformUsers: (search: string, offset: number) => request<{items: PlatformUser[]; has_more: boolean}>('/platform/accounts/users', {query: {search, offset, limit: 25}}),
  resetUserTwoFactor: (user: string) => request<void>(`/platform/accounts/users/${id(user)}/two-factor`, {method: 'DELETE'}),
  createPasswordReset: (user: string, send_email: boolean) => request<AccountLink>(`/platform/accounts/users/${id(user)}/reset-password`, {method: 'POST', body: {send_email}}),
  resetPassword: (body: {token: string; password: string}) => request<void>('/auth/reset-password', {method: 'POST', body}),
  mailSettings: () => request<MailSettings>('/platform/mail'),
  saveMailSettings: (body: MailSettingsInput) => request<MailSettings>('/platform/mail', {method: 'PUT', body}),
  testMail: () => request<void>('/platform/mail/test', {method: 'POST'}),
  invitations: (org: string) => request<{items: Invitation[]; email_enabled: boolean}>(`${o(org)}/invitations`),
  createInvitation: (org: string, body: {email: string; role: Role; access_scope?: AccessScope; project_grants?: ProjectGrant[]; send_email: boolean}) => request<AccountLink>(`${o(org)}/invitations`, {method: 'POST', body}),
  renewInvitation: (org: string, invitation: string, send_email: boolean) => request<AccountLink>(`${o(org)}/invitations/${id(invitation)}/renew`, {method: 'POST', body: {send_email}}),
  revokeInvitation: (org: string, invitation: string) => request<void>(`${o(org)}/invitations/${id(invitation)}`, {method: 'DELETE'}),
  inspectInvitation: (body: {org: string; token: string}) => request<InvitationInfo>('/auth/invitations/inspect', {method: 'POST', body}),
  acceptInvitation: (body: {org: string; token: string; name: string; password: string; code?: string; recovery_code?: string}) => request<{org_id: string}>('/auth/invitations/accept', {method: 'POST', body}),
 setPlatformDefaultDNSProvider:(provider_id:string,rebind_certificates?:boolean)=>request<ProjectHTTPS>('/platform/https/default-provider',{method:'PUT',body:{provider_id,...(rebind_certificates?{rebind_certificates:true}:{})}}),
 browseDatabase: (org:string,service:string,environment:string,body:{collection?:string;schema?:string;offset?:number;cursor?:string},signal?:AbortSignal)=>request<DatabaseRows>(`${o(org)}/services/${id(service)}/data`,{method:'POST',query:{environment},body,signal}),
 queryDatabase: (org:string,service:string,environment:string,body:DatabaseQueryInput,signal?:AbortSignal)=>request<DatabaseQueryResult>(`${o(org)}/services/${id(service)}/query`,{method:'POST',query:{environment},body,signal}),
  // Organization-level HTTPS (new)
  orgHTTPS: (org: string) => request<ProjectHTTPS>(`${o(org)}/https`),
  saveOrgDNSProvider: (org: string, body: { id?: string; name: string; kind?: string; token?: string; key_id?: string; key_secret?: string; ttl?: number; propagation_timeout?: number }) => request<ProjectHTTPS>(`${o(org)}/https/providers`, { method: 'PUT', body }),
  testOrgDNSProvider: (org: string, id: string) => request<{ok: boolean}>(`${o(org)}/https/providers/${id}/test`, { method: 'POST' }),
  requestOrgCertificates: (org: string, provider_id: string | undefined, names: string[], project_id?: string) => request<ProjectHTTPS>(`${o(org)}/https/certificates`, { method: 'POST', body: { provider_id, names, project_id } }),
  setOrgCertificateProvider: (org: string, id: string, provider_id: string) => request<ProjectHTTPS>(`${o(org)}/https/certificates/${id}/provider`, { method: 'PUT', body: { provider_id } }),
  deleteOrgDNSProvider: (org: string, id: string, replaceWith?: string) => request<ProjectHTTPS>(`${o(org)}/https/providers/${id}${replaceWith ? `?replace_with=${encodeURIComponent(replaceWith)}` : ''}`, { method: 'DELETE' }),
  retryOrgCertificate: (org: string, id: string) => request<ProjectHTTPS>(`${o(org)}/https/certificates/${id}/retry`, { method: 'POST' }),
  // Platform-level HTTPS
  projectHTTPS: (org: string, project: string) => request<ProjectHTTPS>(`${httpsPath(org,project)}`),
  certificateRecords: () => request<List<CertificateRecord>>('/platform/https/records'),
  setPlatformDNSProvider: (body: { id?: string; name: string; kind?: string; token?: string; key_id?: string; key_secret?: string; ttl?: number; propagation_timeout?: number; shared_org_ids?: string[] }) => request<ProjectHTTPS>('/platform/https/providers', { method: 'PUT', body }),
  testPlatformDNSProvider: (id: string) => request<{ok: boolean}>(`/platform/https/providers/${id}/test`, { method: 'POST' }),
  setPlatformCertificateProvider: (id: string, provider_id: string) => request<ProjectHTTPS>(`/platform/https/certificates/${id}/provider`, { method: 'PUT', body: { provider_id } }),
  deletePlatformDNSProvider: (id: string, replaceWith?: string) => request<ProjectHTTPS>(`/platform/https/providers/${id}${replaceWith ? `?replace_with=${encodeURIComponent(replaceWith)}` : ''}`, { method: 'DELETE' }),
  setPlatformDBCertificate: (enabled: boolean) => request<{ enabled: boolean; status: 'issued' | 'pending' | 'failed' | 'off' }>('/platform/https/db-certificate', { method: 'PUT', body: { enabled } }),
  platformOrgs: () => request<PlatformOrgsList>('/platform/orgs'),
  // Legacy project-level HTTPS (deprecated)
  requestCertificates: (org: string, project: string, provider_id: string | undefined, names: string[]) => request<ProjectHTTPS>(`${httpsPath(org,project)}/certificates`, { method: 'POST', body: { provider_id, names } }),
  retryProjectCertificate: (org: string, project: string, id: string) => request<ProjectHTTPS>(`${httpsPath(org,project)}/certificates/${id}/retry`, { method: 'POST' }),

  // Auth and account
  setupStatus: () => request<{ needs_setup: boolean }>('/setup'),
  setup: (body: { email: string; password: string; name: string; org_name: string; org_slug?: string }) =>
    request<{ user: User; org?: Org }>('/setup', { method: 'POST', body }),
  login: (body: { email: string; password: string }) =>
    request<SignInResult>('/auth/login', { method: 'POST', body }),
  demoLogin: () =>
    request<{ user: User; demo_org_id: string; demo_ttl_seconds: number }>('/auth/demo-login', { method: 'POST', body: {} }),
  /** Second step of a sign-in: one of `code` (authenticator app) or `recovery_code`. */
  loginTwoFactor: (body: { challenge: string; code?: string; recovery_code?: string }) =>
    request<{ user: User }>('/auth/login/2fa', { method: 'POST', body }),
  sendLoginCode: (email: string) => request<void>('/auth/code/send', { method: 'POST', body: { email } }),
  verifyLoginCode: (email: string, code: string) => request<SignInResult>('/auth/code/verify', { method: 'POST', body: { email, code } }),
  logout: () => request<void>('/auth/logout', { method: 'POST' }),
  me: () => request<Me>('/me'),
  // Account security (passkeys, SSO, step-up). Bearer tokens are refused on all of these.
  signInMethods: () => request<SignInMethods>('/auth/methods'),
  passkeyLoginBegin: (conditional: boolean) => request<WebAuthnFlow>('/auth/passkey/begin', { method: 'POST', body: { conditional } }),
  passkeyLoginFinish: (flow: string, credential: unknown) => request<{ user: User }>('/auth/passkey/finish', { method: 'POST', body: { flow, credential } }),
  accountSecurity: () => request<AccountSecurity>('/account/security'),
  // Two-factor (TOTP). Step-up guarded except where noted; codes and recovery codes are never cached.
  totpStart: () => request<TotpEnrollment>('/account/two-factor/totp/start', { method: 'POST', body: {} }),
  totpEnable: (code: string) => request<{ recovery_codes: string[] }>('/account/two-factor/totp/enable', { method: 'POST', body: { code } }),
  totpDisable: (proof: { code?: string; recovery_code?: string }) => request<void>('/account/two-factor/disable', { method: 'POST', body: proof }),
  regenerateRecoveryCodes: (proof: { code?: string; recovery_code?: string }) => request<{ recovery_codes: string[] }>('/account/two-factor/recovery-codes', { method: 'POST', body: proof }),
  reauth: (password: string) => request<{ reauth_until: string }>('/account/reauth', { method: 'POST', body: { password } }),
  reauthPasskeyBegin: () => request<WebAuthnFlow>('/account/reauth/passkey/begin', { method: 'POST', body: {} }),
  reauthPasskeyFinish: (flow: string, credential: unknown) => request<{ reauth_until: string }>('/account/reauth/passkey/finish', { method: 'POST', body: { flow, credential } }),
  updateProfile: (name: string) => request<{ user: User }>('/account/profile', { method: 'PATCH', body: { name } }),
  changeEmail: (email: string) => request<{ user: User }>('/account/email', { method: 'PUT', body: { email } }),
  changePassword: (body: { current_password: string; new_password: string; sign_out_others: boolean; code?: string; recovery_code?: string }) =>
    request<{ signed_out_others: boolean }>('/account/password', { method: 'POST', body }),
  // With two-factor on, adding a passkey or linking SSO also needs a code or a recovery code.
  passkeyBegin: (proof?: { code?: string; recovery_code?: string }) => request<WebAuthnFlow>('/account/passkeys/begin', { method: 'POST', ...(proof ? { body: proof } : {}) }),
  passkeyFinish: (flow: string, credential: unknown, name?: string) =>
    request<PasskeyItem>('/account/passkeys/finish', { method: 'POST', body: { flow, credential, ...(name ? { name } : {}) } }),
  renamePasskey: (passkey: string, name: string) => request<void>(`/account/passkeys/${id(passkey)}`, { method: 'PATCH', body: { name } }),
  deletePasskey: (passkey: string) => request<void>(`/account/passkeys/${id(passkey)}`, { method: 'DELETE' }),
  linkSso: (provider: SsoProviderId, return_to: string, proof?: { code?: string; recovery_code?: string }) => request<{ url: string }>(`/account/sso/${id(provider)}/link`, { method: 'POST', body: { return_to, ...proof } }),
  unlinkSso: (provider: SsoProviderId) => request<void>(`/account/sso/${id(provider)}`, { method: 'DELETE' }),
  platformSso: () => request<PlatformSso>('/platform/sso'),
  savePlatformSso: (provider: SsoProviderId, body: SsoProviderInput) => request<SsoProviderView>(`/platform/sso/${id(provider)}`, { method: 'PUT', body }),
  // CLI sign-in: cookie session only (an OAuth token can never approve another sign-in).
  cliDevice: (userCode: string) => request<CliAuthView>('/oauth/device', { query: { user_code: userCode } }),
  cliRequest: (req: string) => request<CliAuthView>(`/oauth/requests/${id(req)}`),
  approveCli: (req: string, body: CliApproval) =>
    request<{ grant: CliGrant; redirect: string }>(`/oauth/requests/${id(req)}/approve`, { method: 'POST', body }),
  denyCli: (req: string) => request<{ redirect: string }>(`/oauth/requests/${id(req)}/deny`, { method: 'POST' }),
  cliGrants: () => list<CliGrant>('/oauth/grants'),
  revokeCliGrant: (grant: string) => request<void>(`/oauth/grants/${id(grant)}`, { method: 'DELETE' }),
  createOrg: (name: string, slug?: string) => request<Org>('/orgs', { method: 'POST', body: { name, slug } }),

  // Org
  org: (org: string) => request<Org>(o(org)),
  quota: (org: string) => request<OrgQuota>(`${o(org)}/quota`),
  updateOrg: (
    org: string,
    body: Partial<
      Pick<
        Org,
        | 'name'
        | 'max_services'
        | 'max_static_sites'
        | 'max_memory_mb'
        | 'max_cpu_milli'
        | 'max_previews'
        | 'max_static_mb'
        | 'max_public_ports'
        | 'max_sandboxes'
        | 'max_sandbox_cpu_milli'
        | 'max_sandbox_memory_mb'
        | 'terminal_for_members'
      >
    >,
  ) => request<Org>(o(org), { method: 'PATCH', body }),
  orgStaticStorage: (org: string) => request<StaticStorageConfigView>(`${o(org)}/static-storage`),
  putOrgStaticStorage: (org: string, body: StaticStorageConfigInput) =>
    request<StaticStorageConfigView>(`${o(org)}/static-storage`, { method: 'PUT', body }),
  deleteOrgStaticStorage: (org: string) => request<void>(`${o(org)}/static-storage`, { method: 'DELETE' }),
  members: (org: string) => list<Member>(`${o(org)}/members`),
  updateMember: (org: string, user: string, body: Role | { role?: Role; access_scope?: AccessScope; project_grants?: ProjectGrant[] }) =>
    request<Member>(`${o(org)}/members/${id(user)}`, { method: 'PATCH', body: typeof body === 'string' ? { role: body } : body }),
  removeMember: (org: string, user: string) =>
    request<void>(`${o(org)}/members/${id(user)}`, { method: 'DELETE' }),
  projectMembers: (org: string, project: string) => list<ProjectMember>(`${o(org)}/projects/${id(project)}/members`),
  setProjectMember: (org: string, project: string, body: { user_id?: string; email?: string; role: ProjectRole }) =>
    request<ProjectMember>(`${o(org)}/projects/${id(project)}/members`, { method: 'PUT', body }),
  updateProjectMember: (org: string, project: string, user: string, role: ProjectRole) =>
    request<ProjectMember>(`${o(org)}/projects/${id(project)}/members/${id(user)}`, { method: 'PUT', body: { role } }),
  removeProjectMember: (org: string, project: string, user: string) =>
    request<void>(`${o(org)}/projects/${id(project)}/members/${id(user)}`, { method: 'DELETE' }),
  chatIdentities: () => list<ChatIdentity>('/account/chat-identities'),
  beginChatIdentityPairing: (provider: 'telegram' | 'slack' | 'feishu') =>
    request<ChatIdentityPairing>('/account/chat-identities/begin', { method: 'POST', body: { provider } }),
  deleteChatIdentity: (identity: string) => request<void>(`/account/chat-identities/${id(identity)}`, { method: 'DELETE' }),
  audit: (org: string, before?: string) => list<AuditEntry>(`${o(org)}/audit`, { before }),

  // Projects and environments
  projects: (org: string) => list<Project>(`${o(org)}/projects`),
  createProject: (org: string, name: string) =>
    request<{ project: Project; production_environment: Environment }>(`${o(org)}/projects`, {
      method: 'POST',
      body: { name },
    }),
  project: (org: string, project: string) => request<Project>(`${o(org)}/projects/${id(project)}`),
  updateProject: (
    org: string,
    project: string,
    body: Partial<Pick<Project, 'name' | 'previews_enabled' | 'preview_idle_hours' | 'preview_copy_keys' | 'demo_protected'>> & {
      protection?: Partial<ProjectProtection>
      toolbar?: Partial<ProjectToolbar>
    },
  ) => request<Project>(`${o(org)}/projects/${id(project)}`, { method: 'PATCH', body }),
  shareLinks: (org: string, env: string) => list<ShareLink>(`${o(org)}/environments/${id(env)}/share-links`),
  /** The URL (with its token) is returned only here, never again. */
  createShareLink: (org: string, env: string, ttlHours: number) =>
    request<{ share_link: ShareLink; url: string }>(`${o(org)}/environments/${id(env)}/share-links`, {
      method: 'POST',
      body: { ttl_hours: ttlHours },
    }),
  revokeShareLink: (org: string, link: string) => request<void>(`${o(org)}/share-links/${id(link)}`, { method: 'DELETE' }),
  deleteProject: (org: string, project: string) =>
    request<void>(`${o(org)}/projects/${id(project)}`, { method: 'DELETE' }),
  // Capabilities (cron, KV, queues, alarms) and the project's Valkey behind KV/queues/alarms.
  capabilities: (org: string, project: string) =>
    request<ProjectCapabilities>(`${o(org)}/projects/${id(project)}/capabilities`),
  /** Disabling the last Valkey-backed capability deletes the instance: `confirm` must be the project name. */
  setCapability: (org: string, project: string, name: CapabilityName, enabled: boolean, confirm?: string) =>
    request<ProjectCapabilities>(`${o(org)}/projects/${id(project)}/capabilities/${id(name)}`, {
      method: 'PUT',
      body: enabled || confirm === undefined ? { enabled } : { enabled, confirm },
    }),
  /** Owners only. [] is Auto; 409 `data_migration_required` (with conflicts) when data would be left outside. */
  setValkeyRegions: (org: string, project: string, regions: string[]) =>
    request<ProjectCapabilities>(`${o(org)}/projects/${id(project)}/capabilities/valkey/regions`, { method: 'PUT', body: { deployment_regions: regions } }),
  /** Owners only. 1, 3 or 5; 422 for an even count, 409 going from several back to one. */
  setValkeyMembers: (org: string, project: string, members: number, region?: string) =>
    request<ProjectCapabilities>(`${o(org)}/projects/${id(project)}/capabilities/valkey/members`, { method: 'PUT', body: region ? { members, region } : { members } }),
  /**
   * Owners only. `regional` keeps one cell per listed region (2–4, the home cell's first); dropping a
   * cell, or going back to `single` with cells, deletes its data and needs `confirm` (the project name).
   */
  setValkeyMode: (org: string, project: string, body: { mode: ValkeyMode; regions?: string[]; members_per_cell?: number; confirm?: string }) =>
    request<ProjectCapabilities>(`${o(org)}/projects/${id(project)}/capabilities/valkey/mode`, { method: 'PUT', body }),
  resetPreviewData: (org: string, project: string, name: 'kv' | 'queues' | 'alarms' | 'storage' | 'd2', confirm: string) =>
    request<void>(`${o(org)}/projects/${id(project)}/capabilities/${id(name)}/reset-preview`, { method: 'POST', body: { confirm, scope: 'preview' } }),
  d2: (org: string, project: string, env: string) =>
    request<D2View>(`${o(org)}/projects/${id(project)}/d2`, { query: { environment: env } }),
  setD2: (org: string, project: string, enabled: boolean) =>
    request<D2View>(`${o(org)}/projects/${id(project)}/d2`, { method: 'PUT', body: { enabled } }),
  bindD2Service: (org: string, project: string, serviceId: string) =>
    request<D2View>(`${o(org)}/projects/${id(project)}/d2/bindings`, { method: 'POST', body: { service_id: serviceId } }),
  unbindD2Service: (org: string, project: string, serviceId: string) =>
    request<void>(`${o(org)}/projects/${id(project)}/d2/bindings/${id(serviceId)}`, { method: 'DELETE' }),
  browseD2: (org: string, project: string, env: string, body: { collection?: string; schema?: string; offset?: number; cursor?: string }, signal?: AbortSignal) =>
    request<DatabaseRows>(`${o(org)}/projects/${id(project)}/d2/data`, { method: 'POST', query: { environment: env }, body, signal }),
  queryD2: (org: string, project: string, env: string, body: DatabaseQueryInput, signal?: AbortSignal) =>
    request<DatabaseQueryResult>(`${o(org)}/projects/${id(project)}/d2/query`, { method: 'POST', query: { environment: env }, body, signal }),
  // `region` picks one cell of a regional KV store; '' or left out is the home cell.
  kvKeys: (org: string, project: string, env: string, opts: { prefix?: string; cursor?: string; limit?: number; region?: string }) =>
    list<KvItem>(`${o(org)}/projects/${id(project)}/environments/${id(env)}/kv`, { ...opts, region: opts.region || undefined }),
  kvGet: (org: string, project: string, env: string, key: string, region?: string) =>
    request<KvValue>(`${o(org)}/projects/${id(project)}/environments/${id(env)}/kv/${id(key)}`, { query: regionQuery(region) }),
  kvPut: (org: string, project: string, env: string, key: string, body: KvInput, region?: string) =>
    request<unknown>(`${o(org)}/projects/${id(project)}/environments/${id(env)}/kv/${id(key)}`, { method: 'PUT', body, query: regionQuery(region) }),
  kvDelete: (org: string, project: string, env: string, key: string, region?: string) =>
    request<void>(`${o(org)}/projects/${id(project)}/environments/${id(env)}/kv/${id(key)}`, { method: 'DELETE', query: regionQuery(region) }),
  // Queues and alarms: definitions per environment; messages in the project's Valkey (503 while it is not ready).
  // Regional projects: `region` works on one Valkey cell ('' or left out: the home cell).
  queues: (org: string, project: string, env: string, region?: string) => list<Queue>(qp(org, project, env), regionQuery(region)),
  queue: (org: string, project: string, env: string, name: string, region?: string) => request<QueueDetail>(`${qp(org, project, env)}/${id(name)}`, { query: regionQuery(region) }),
  createQueue: (org: string, project: string, env: string, body: QueueInput) =>
    request<Queue>(qp(org, project, env), { method: 'POST', body }),
  updateQueue: (org: string, project: string, env: string, name: string, body: QueueInput) =>
    request<Queue>(`${qp(org, project, env)}/${id(name)}`, { method: 'PATCH', body }),
  deleteQueue: (org: string, project: string, env: string, name: string) =>
    request<void>(`${qp(org, project, env)}/${id(name)}`, { method: 'DELETE' }),
  sendQueueMessage: (org: string, project: string, env: string, name: string, body: SendMessageInput, region?: string) =>
    request<SendMessageResult>(`${qp(org, project, env)}/${id(name)}/messages`, { method: 'POST', body, query: regionQuery(region) }),
  queueMessage: (org: string, project: string, env: string, name: string, message: string, region?: string) =>
    request<QueueMessage>(`${qp(org, project, env)}/${id(name)}/messages/${id(message)}`, { query: regionQuery(region) }),
  queueDeliveries: (org: string, project: string, env: string, name: string, limit = 50, region?: string) =>
    list<QueueDelivery>(`${qp(org, project, env)}/${id(name)}/deliveries`, { limit, ...regionQuery(region) }),
  queueDlq: (org: string, project: string, env: string, name: string, opts: { cursor?: string; limit?: number } = {}, region?: string) =>
    list<DeadLetter>(`${qp(org, project, env)}/${id(name)}/dlq`, { ...opts, ...regionQuery(region) }),
  replayDlq: (org: string, project: string, env: string, name: string, body: DlqSelection, region?: string) =>
    request<{ replayed: number }>(`${qp(org, project, env)}/${id(name)}/dlq/replay`, { method: 'POST', body, query: regionQuery(region) }),
  purgeDlq: (org: string, project: string, env: string, name: string, body: DlqSelection, region?: string) =>
    request<{ purged: number }>(`${qp(org, project, env)}/${id(name)}/dlq/purge`, { method: 'POST', body, query: regionQuery(region) }),
  // Alarms of an environment: the target, pending alarms, deliveries and failed ones.
  alarms: async (org: string, project: string, env: string, opts: { cursor?: string; limit?: number } = {}): Promise<AlarmsPage> => {
    const r = await request<AlarmsPage>(ap(org, project, env), { query: opts })
    // stats is null and items may be null while the Valkey is not ready; the target is still there.
    return { target: r?.target ?? null, stats: r?.stats ?? null, items: (r?.items ?? []) as PendingAlarm[], next: typeof r?.next === 'string' ? r.next : '' }
  },
  putAlarmTarget: (org: string, project: string, env: string, body: AlarmTargetInput) =>
    request<AlarmsPage>(`${ap(org, project, env)}/target`, { method: 'PUT', body }),
  deleteAlarmTarget: (org: string, project: string, env: string) => request<void>(`${ap(org, project, env)}/target`, { method: 'DELETE' }),
  cancelAlarm: (org: string, project: string, env: string, key: string) =>
    request<void>(`${ap(org, project, env)}/${id(key)}`, { method: 'DELETE' }),
  alarmDeliveries: (org: string, project: string, env: string, limit = 50) =>
    list<QueueDelivery>(`${ap(org, project, env)}/deliveries`, { limit }),
  alarmDead: (org: string, project: string, env: string, opts: { cursor?: string; limit?: number } = {}) =>
    list<DeadLetter>(`${ap(org, project, env)}/dead`, opts),
  alarmMessage: (org: string, project: string, env: string, message: string) =>
    request<QueueMessage>(`${ap(org, project, env)}/messages/${id(message)}`),
  replayAlarms: (org: string, project: string, env: string, body: DlqSelection) =>
    request<{ replayed: number }>(`${ap(org, project, env)}/dead/replay`, { method: 'POST', body }),
  purgeAlarms: (org: string, project: string, env: string, body: DlqSelection) =>
    request<{ purged: number }>(`${ap(org, project, env)}/dead/purge`, { method: 'POST', body }),
  // Cron (docs/API.md "Cron").
  cronJobs: (org: string, project: string, env?: string) =>
    list<CronJob>(`${o(org)}/projects/${id(project)}/cron/jobs`, { environment: env }),
  createCronJob: (org: string, project: string, body: CronJobInput) =>
    request<CronJob>(`${o(org)}/projects/${id(project)}/cron/jobs`, { method: 'POST', body }),
  updateCronJob: (org: string, project: string, job: string, body: Partial<Omit<CronJobInput, 'service_id'>>) =>
    request<CronJob>(`${o(org)}/projects/${id(project)}/cron/jobs/${id(job)}`, { method: 'PATCH', body }),
  deleteCronJob: (org: string, project: string, job: string) =>
    request<void>(`${o(org)}/projects/${id(project)}/cron/jobs/${id(job)}`, { method: 'DELETE' }),
  runCronJob: (org: string, project: string, job: string, env?: string) =>
    request<CronRun>(`${o(org)}/projects/${id(project)}/cron/jobs/${id(job)}/run`, { method: 'POST', body: env ? { environment_id: env } : {} }),
  cronRuns: (org: string, project: string, job: string, env?: string, limit = 20) =>
    list<CronRun>(`${o(org)}/projects/${id(project)}/cron/jobs/${id(job)}/runs`, { environment: env, limit }),
  cronRun: (org: string, project: string, run: string) => request<CronRun>(`${o(org)}/projects/${id(project)}/cron/runs/${id(run)}`),
  cronRunLog: (org: string, project: string, run: string) =>
    request<string>(`${o(org)}/projects/${id(project)}/cron/runs/${id(run)}/log`, { text: true }),
  cancelCronRun: (org: string, project: string, run: string) =>
    request<CronRun>(`${o(org)}/projects/${id(project)}/cron/runs/${id(run)}/cancel`, { method: 'POST' }),
  cronSchedule: (org: string, project: string, expr: string, count = 5) =>
    request<{ expr: string; next: string[] }>(`${o(org)}/projects/${id(project)}/cron/schedule`, { query: { expr, count } }),
  environments: (org: string, project: string) =>
    list<Environment>(`${o(org)}/projects/${id(project)}/environments`),
  /** `head_sha` pins the commit the member reviewed; a newer push answers 409. */
  approveEnvironment: (org: string, env: string, headSha?: string) =>
    request<Environment>(`${o(org)}/environments/${id(env)}/approve`, {
      method: 'POST',
      body: headSha ? { head_sha: headSha } : {},
    }),
  resumeEnvironment: (org: string, env: string) =>
    request<Environment>(`${o(org)}/environments/${id(env)}/resume`, { method: 'POST' }),
  wakeEnvironment: (org: string, env: string) =>
    request<Environment>(`${o(org)}/environments/${id(env)}/wake`, { method: 'POST' }),

  registryCredentials: (org: string) => list<RegistryCredential>(`${o(org)}/registry-credentials`),
  createRegistryCredential: (org: string, body: RegistryCredentialInput) => request<RegistryCredential>(`${o(org)}/registry-credentials`, { method: 'POST', body }),
  updateRegistryCredential: (org: string, credential: string, body: RegistryCredentialInput) => request<RegistryCredential>(`${o(org)}/registry-credentials/${id(credential)}`, { method: 'PUT', body }),
  deleteRegistryCredential: (org: string, credential: string) => request<void>(`${o(org)}/registry-credentials/${id(credential)}`, { method: 'DELETE' }),
  checkRegistryImage: (org: string, image: string, signal?: AbortSignal) => request<RegistryCheck>(`${o(org)}/registry/check`, { method: 'POST', body: { image }, signal }),
  analyticsProviders: (org: string) => list<AnalyticsProvider>(`${o(org)}/analytics/providers`),
  analyticsConnections: (org: string) => list<AnalyticsConnection>(`${o(org)}/analytics/connections`),
  deleteAnalyticsProvider: (org: string, provider: string) => request<void>(`${o(org)}/analytics/providers/${id(provider)}`, { method: 'DELETE' }),
  deleteAnalyticsConnection: (org: string, connection: string) => request<void>(`${o(org)}/analytics/connections/${id(connection)}`, { method: 'DELETE' }),
  analyticsTracked: (org: string, project: string) => list<AnalyticsTrackedService>(`${o(org)}/projects/${id(project)}/analytics/services`),
  analyticsCandidates: (org: string, project: string) => list<AnalyticsCandidate>(`${o(org)}/projects/${id(project)}/analytics/candidates`),
  trackAnalyticsService: (org: string, project: string, service: string) =>
    request<void>(`${o(org)}/projects/${id(project)}/analytics/services`, { method: 'POST', body: { service_id: service } }),
  untrackAnalyticsService: (org: string, project: string, service: string) =>
    request<void>(`${o(org)}/projects/${id(project)}/analytics/services/${id(service)}`, { method: 'DELETE' }),
  buildIntegration: (org: string, service: string) => request<BuildIntegration>(`${o(org)}/services/${id(service)}/build/integration`),
  buildWorkflow: (org: string, service: string) => request<{ path: string; content: string }>(`${o(org)}/services/${id(service)}/build/workflow`),
  production: (org: string, service: string) => request<ProductionState>(`${o(org)}/services/${id(service)}/production`),
  artifacts: (org: string, project?: string, signal?: AbortSignal) =>
    request<ArtifactList>(`${o(org)}/artifacts`, { query: { range: '7d', project_id: project }, signal }),
  // Services
  services: (org: string, project: string) =>
    list<ServiceWithStatus>(`${o(org)}/projects/${id(project)}/services`),
  createService: (org: string, project: string, body: CreateServiceInput) =>
    request<Service>(`${o(org)}/projects/${id(project)}/services`, { method: 'POST', body }),
  service: (org: string, service: string) => request<Service>(`${o(org)}/services/${id(service)}`),
  updateService: (org: string, service: string, body: Partial<CreateServiceInput>) =>
    request<Service>(`${o(org)}/services/${id(service)}`, { method: 'PATCH', body }),
  /** Node regions a service may be limited to, with whether each has a schedulable worker now. */
  regions: (org: string) => list<RegionOption>(`${o(org)}/regions`),
  /** Where the service runs against its saved deployment regions; environment defaults to production. */
  placement: (org: string, service: string, environment?: string) =>
    request<PlacementPlan>(`${o(org)}/services/${id(service)}/placement`, { query: { environment } }),
  /** The plan a region list would give, without saving (members; 422 like PATCH). */
  checkPlacement: (org: string, service: string, body: { deployment_regions: string[]; environment_id?: string }, signal?: AbortSignal) =>
    request<PlacementPlan>(`${o(org)}/services/${id(service)}/placement/check`, { method: 'POST', body, signal }),
  /** Platform admins: where the service's volumes are, the nodes it could move to and its moves. */
  nodeMigrations: (org: string, service: string, environment?: string) =>
    request<ServiceMigrationsView>(`${o(org)}/services/${id(service)}/node-migrations`, { query: { environment } }),
  /** Platform admins: stop the service, copy its volumes to the node and start it there. */
  migrateService: (org: string, service: string, body: { environment_id: string; node_id: string; confirm: string }) =>
    request<ServiceMigration>(`${o(org)}/services/${id(service)}/node-migrations`, { method: 'POST', body }),
  deleteService: (org: string, service: string) =>
    request<void>(`${o(org)}/services/${id(service)}`, { method: 'DELETE' }),
  /** Stops the service in every environment and keeps it stopped; nothing is deleted. */
  pauseService: (org: string, service: string) =>
    request<ServicePauseResult>(`${o(org)}/services/${id(service)}/pause`, { method: 'POST' }),
  /** Starts a paused service again from the image of its last live deployment. */
  resumeService: (org: string, service: string) =>
    request<ServiceResumeResult>(`${o(org)}/services/${id(service)}/resume`, { method: 'POST' }),
  /** Scales an eligible Scale-to-Zero service down to zero production containers now. */
  sleepService: (org: string, service: string) =>
    request<ServicePauseResult>(`${o(org)}/services/${id(service)}/sleep`, { method: 'POST' }),
  /** Wakes a sleeping Scale-to-Zero service from its last live production image. */
  wakeService: (org: string, service: string) =>
    request<ServiceWakeResult>(`${o(org)}/services/${id(service)}/wake`, { method: 'POST' }),
  /** Running instances (starting, healthy, draining) of the service in an environment, newest first. */
  instances: (org: string, service: string, environment?: string) =>
    list<ServiceInstance>(`${o(org)}/services/${id(service)}/instances`, { environment }),
  /** What the container engine reports about a running instance; needs nothing inside the image. */
  instanceDiagnostics: (org: string, instance: string) => request<InstanceDiagnostics>(`${o(org)}/instances/${id(instance)}/diagnostics`),
  /** Members of a clustered database (primary and replicas) in an environment. */
  databaseMembers: (org: string, service: string, environment?: string) =>
    request<DatabaseMembers>(`${o(org)}/services/${id(service)}/members`, { query: { environment } }),
  /** Whether a PostgreSQL or MySQL replica may be promoted now (the primary's node is lost), and what each would lose. */
  databasePromotion: (org: string, service: string, environment?: string) =>
    request<PromotionAssessment>(`${o(org)}/services/${id(service)}/database/promotion`, { query: { environment } }),
  /** Owner only. Promotes a replica; confirm is the phrase the assessment names for that member. */
  promoteDatabase: (org: string, service: string, environment: string | undefined, body: { member: number; confirm: string; accept_data_loss: boolean }) =>
    request<PromotionOutcome>(`${o(org)}/services/${id(service)}/database/promote`, { method: 'POST', query: { environment }, body }),
  serviceCheck: (org: string, service: string) =>
    list<CheckHint>(`${o(org)}/services/${id(service)}/check`),

  // Variables: lists are masked; reveals require an explicit POST.
  // Config (project configuration, per environment)
  config: (org: string, project: string, env: string) =>
    request<ConfigDocument>(`${o(org)}/projects/${id(project)}/environments/${id(env)}/config`),
  putConfig: (org: string, project: string, env: string, body: { document: Record<string, unknown>; base_version: number }) =>
    request<ConfigDocument>(`${o(org)}/projects/${id(project)}/environments/${id(env)}/config`, { method: 'PUT', body }),
  configVersions: (org: string, project: string, env: string, before?: string, limit = 20) =>
    list<ConfigVersion>(`${o(org)}/projects/${id(project)}/environments/${id(env)}/config/versions`, { before, limit }),
  configVersion: (org: string, project: string, env: string, version: number) =>
    request<ConfigVersionDetail>(`${o(org)}/projects/${id(project)}/environments/${id(env)}/config/versions/${version}`),
  rollbackConfig: (org: string, project: string, env: string, body: { version: number; base_version: number }) =>
    request<ConfigDocument>(`${o(org)}/projects/${id(project)}/environments/${id(env)}/config/rollback`, { method: 'POST', body }),

  // Project Feature Flags (per environment)
  projectFlags: (org: string, project: string, env: string) =>
    request<ProjectFlagsDocument>(`${envp(org, project, env)}/flags`),
  putProjectFlags: (org: string, project: string, env: string, body: { flags: FeatureFlag[]; base_version: number }) =>
    request<ProjectFlagsDocument>(`${envp(org, project, env)}/flags`, { method: 'PUT', body }),
  upsertProjectFlag: (org: string, project: string, env: string, key: string, body: { flag: FeatureFlag; base_version?: number }) =>
    request<ProjectFlagsDocument>(`${envp(org, project, env)}/flags/${id(key)}`, { method: 'PUT', body }),
  deleteProjectFlag: (org: string, project: string, env: string, key: string, baseVersion?: number) =>
    request<ProjectFlagsDocument>(`${envp(org, project, env)}/flags/${id(key)}`, {
      method: 'DELETE',
      query: baseVersion !== undefined ? { base_version: baseVersion } : undefined,
    }),
  rotateProjectFlagSalt: (org: string, project: string, env: string, key: string, baseVersion?: number) =>
    request<ProjectFlagsDocument>(`${envp(org, project, env)}/flags/${id(key)}/rotate-salt`, {
      method: 'POST',
      body: baseVersion !== undefined ? { base_version: baseVersion } : {},
    }),
  evaluateProjectFlags: (
    org: string,
    project: string,
    env: string,
    body: { subject?: string; subjects?: string[]; internal?: boolean; attributes?: Record<string, string>; keys?: string[] },
  ) => request<ProjectFlagsEvalResponse>(`${envp(org, project, env)}/flags/evaluate`, { method: 'POST', body }),
  projectFlagVersions: (org: string, project: string, env: string, before?: string, limit = 20) =>
    list<ProjectFlagVersion>(`${envp(org, project, env)}/flags/versions`, { before, limit }),
  projectFlagVersion: (org: string, project: string, env: string, version: number) =>
    request<ProjectFlagVersionDetail>(`${envp(org, project, env)}/flags/versions/${version}`),
  rollbackProjectFlags: (org: string, project: string, env: string, body: { version: number; base_version: number }) =>
    request<ProjectFlagsDocument>(`${envp(org, project, env)}/flags/rollback`, { method: 'POST', body }),
  orgFeatureFlags: (org: string) => request<OrgEffectiveFeatureFlags>(`${o(org)}/feature-flags`),
  apiTokens: (org: string, project: string) => list<ApiToken>(`${o(org)}/projects/${id(project)}/api-tokens`),
  /** The secret is returned only here, never again. */
  createApiToken: (
    org: string,
    project: string,
    body: { name: string; environment_id: string; permissions: ApiTokenPermission[]; expires_in_days: number | null },
  ) => request<{ token: ApiToken; secret: string }>(`${o(org)}/projects/${id(project)}/api-tokens`, { method: 'POST', body }),
  revokeApiToken: (org: string, project: string, token: string) =>
    request<void>(`${o(org)}/projects/${id(project)}/api-tokens/${id(token)}`, { method: 'DELETE' }),
  configTokens: (org: string, project: string) => list<ConfigToken>(`${o(org)}/projects/${id(project)}/config/tokens`),
  rotateConfigToken: (org: string, project: string, environmentId?: string) =>
    request<{ items: ConfigToken[] }>(`${o(org)}/projects/${id(project)}/config/rotate-token`, {
      method: 'POST',
      body: environmentId ? { environment_id: environmentId } : {},
    }),

  variables: (org: string, env: string) => list<Variable>(`${o(org)}/environments/${id(env)}/variables`),
  revealVariable: (org: string, env: string, variable: string, signal?: AbortSignal) =>
    request<{ id: string; value: string }>(`${o(org)}/environments/${id(env)}/variables/${id(variable)}/reveal`, { method: 'POST', signal }),
  putVariables: (org: string, env: string, items: VariableInput[]) =>
    request<List<Variable>>(`${o(org)}/environments/${id(env)}/variables`, { method: 'PUT', body: { items } }),
  serviceFiles: (org: string, env: string, service: string) =>
    list<ServiceFile>(`${o(org)}/environments/${id(env)}/services/${id(service)}/files`),
  putServiceFile: (org: string, env: string, service: string, body: ServiceFileInput) =>
    request<ServiceFile>(`${o(org)}/environments/${id(env)}/services/${id(service)}/files`, { method: 'PUT', body }),
  deleteServiceFile: (org: string, env: string, service: string, file: string) =>
    request<void>(`${o(org)}/environments/${id(env)}/services/${id(service)}/files/${id(file)}`, { method: 'DELETE' }),
  deleteVariable: (org: string, variable: string) =>
    request<void>(`${o(org)}/variables/${id(variable)}`, { method: 'DELETE' }),
  copyVariables: (org: string, env: string, body: { from_environment: string; keys: string[] }) =>
    request<CopyVariablesResult>(`${o(org)}/environments/${id(env)}/variables/copy`, { method: 'POST', body }),

  // Org variables: metadata only; writes answer with the targets to redeploy.
  orgVariables: (org: string) => list<OrgVariable>(`${o(org)}/org-variables`),
  createOrgVariable: (org: string, body: OrgVariableInput) =>
    request<OrgVariableWrite>(`${o(org)}/org-variables`, { method: 'POST', body }),
  updateOrgVariable: (org: string, variable: string, body: OrgVariableInput) =>
    request<OrgVariableWrite>(`${o(org)}/org-variables/${id(variable)}`, { method: 'PATCH', body }),
  deleteOrgVariable: (org: string, variable: string) =>
    request<{ affected: OrgVariableTarget[] }>(`${o(org)}/org-variables/${id(variable)}`, { method: 'DELETE' }),
  orgVariableAffected: (org: string, variable: string) => list<OrgVariableTarget>(`${o(org)}/org-variables/${id(variable)}/affected`),
  revealOrgVariable: (org: string, variable: string, signal?: AbortSignal) =>
    request<{ id: string; value: string }>(`${o(org)}/org-variables/${id(variable)}/reveal`, { method: 'POST', signal }),
  inheritedVariables: (org: string, service: string, environment: string) =>
    list<InheritedVariable>(`${o(org)}/services/${id(service)}/inherited-variables`, { environment }),

  // Domains
  domainDNSTargets: (org: string, service: string, environment?: string) =>
    list<DomainDNSRecord>(`${o(org)}/services/${id(service)}/domain-dns-targets${environment ? `?environment=${encodeURIComponent(environment)}` : ''}`),
  recheckDomainDNS: (org: string, service: string, domain: string) =>
    request<Domain>(`${o(org)}/services/${id(service)}/domains/${id(domain)}/dns-check`, { method: 'POST' }),
  setDomainDNSAuto: (org: string, service: string, domain: string, enabled: boolean) =>
    request<Domain>(`${o(org)}/services/${id(service)}/domains/${id(domain)}/dns-auto`, { method: 'POST', body: { enabled } }),
  domains: (org: string, service: string, environment?: string) =>
    list<Domain>(`${o(org)}/services/${id(service)}/domains`, { environment }),
  addDomain: (org: string, service: string, body: { environment_id: string; hostname: string }) =>
    request<Domain>(`${o(org)}/services/${id(service)}/domains`, { method: 'POST', body }),
  deleteDomain: (org: string, domain: string) =>
    request<void>(`${o(org)}/domains/${id(domain)}`, { method: 'DELETE' }),

  staticFiles: (org: string, deployment: string) =>
    request<StaticManifest>(`${o(org)}/deployments/${id(deployment)}/static-files`),
  staticFile: (org: string, deployment: string, path: string, signal?: AbortSignal) =>
    request<Blob>(`${o(org)}/deployments/${id(deployment)}/static-files/${path.split('/').map(id).join('/')}`, { blob: true, signal }),
  patchStatic: (org: string, service: string, body: {
    environment_id: string; base_deployment_id: string; message?: string
    upsert: { path: string; content: string }[]; delete: string[]
  }) => request<ArtifactPublish>(`${o(org)}/services/${id(service)}/static-files`, { method: 'PATCH', body: { ...body, source: 'web' } }),
  staticDiff: (org: string, service: string, from: string, to: string) =>
    request<ArtifactDiff>(`${o(org)}/services/${id(service)}/static-diff`, { query: { from, to } }),
  publishSandbox: (org: string, project: string | undefined, sandbox: string, body: {
    path: string; project_id: string; service_id?: string; name?: string; message?: string; auto_viewer?: boolean; directory_listing?: boolean
  }) => request<ArtifactPublish>(`${o(org)}${project ? `/projects/${id(project)}` : ''}/sandboxes/${id(sandbox)}/publish-static`, { method: 'POST', body }),
  uploadStatic: (
    org: string, service: string, file: File,
    options: { environment_id: string; message?: string; base_deployment_id: string; strip_root: 'auto' | false; promote_single_html?: boolean },
    onUploadProgress: NonNullable<RequestOptions['onUploadProgress']>,
  ) =>
    request<Deployment & {url: string; unchanged?: boolean}>(`${o(org)}/services/${id(service)}/static-upload`, {
      method: 'POST', rawBody: file, query: { promote_single_html: true, ...options, source: 'web', filename: file.name }, onUploadProgress,
    }),

  // Deployments
  /** `override_reason` (owners): release past a freeze or the approvals. */
  deploy: (org: string, service: string, body: { environment_id: string; ref?: string; mode?: 'rebuild' | 'redeploy'; override_reason?: string }) =>
    request<Deployment>(`${o(org)}/services/${id(service)}/deployments`, { method: 'POST', body }),
  rollback: (org: string, deployment: string, body?: { override_reason?: string }) =>
    request<Deployment>(`${o(org)}/deployments/${id(deployment)}/rollback`, { method: 'POST', body }),
  /** Applies a fixed replica count to production now, without a deployment of code. */
  scaleService: (org: string, service: string, replicas: number) =>
    request<Deployment>(`${o(org)}/services/${id(service)}/scale`, { method: 'POST', body: { replicas } }),
  scaleEvents: (org: string, service: string, limit = 50) =>
    list<ScaleEvent>(`${o(org)}/services/${id(service)}/scale-events`, { limit }),
  // Release controls
  orgReleasePolicy: (org: string) => request<OrgReleasePolicyView>(`${o(org)}/release-policy`),
  putOrgReleasePolicy: (org: string, body: ReleasePolicyBody) => request<OrgReleasePolicyView>(`${o(org)}/release-policy`, { method: 'PUT', body }),
  deleteOrgReleasePolicy: (org: string) => request<void>(`${o(org)}/release-policy`, { method: 'DELETE' }),
  projectReleasePolicy: (org: string, project: string) => request<ProjectReleasePolicyView>(`${o(org)}/projects/${id(project)}/release-policy`),
  putProjectReleasePolicy: (org: string, project: string, body: ReleasePolicyBody) =>
    request<ProjectReleasePolicyView>(`${o(org)}/projects/${id(project)}/release-policy`, { method: 'PUT', body }),
  deleteProjectReleasePolicy: (org: string, project: string) => request<void>(`${o(org)}/projects/${id(project)}/release-policy`, { method: 'DELETE' }),
  deploymentApprovals: (org: string, deployment: string) => request<ApprovalsView>(`${o(org)}/deployments/${id(deployment)}/approvals`),
  approveDeployment: (org: string, deployment: string, comment?: string) =>
    request<Deployment>(`${o(org)}/deployments/${id(deployment)}/approve`, { method: 'POST', body: { comment } }),
  rejectDeployment: (org: string, deployment: string, comment?: string) =>
    request<Deployment>(`${o(org)}/deployments/${id(deployment)}/reject`, { method: 'POST', body: { comment } }),
  pendingApprovals: (org: string) => list<Deployment>(`${o(org)}/approvals`),
  cancelDeployment: (org: string, deployment: string) =>
    request<Deployment>(`${o(org)}/deployments/${id(deployment)}/cancel`, { method: 'POST' }),
  deployments: (org: string, service: string, environment?: string, limit?: number) =>
    list<Deployment>(`${o(org)}/services/${id(service)}/deployments`, { environment, limit }),
  /** One page of a service's deployments, newest first; `next` is the cursor for `before`. */
  deploymentPage: (
    org: string,
    service: string,
    f: { environment?: string; status?: readonly DeployStatus[]; before?: string; limit?: number },
  ) =>
    list<Deployment>(`${o(org)}/services/${id(service)}/deployments`, {
      environment: f.environment,
      status: f.status?.length ? f.status.join(',') : undefined,
      before: f.before,
      limit: f.limit,
    }),
  deployment: (org: string, deployment: string) =>
    request<DeploymentDetail>(`${o(org)}/deployments/${id(deployment)}`),
  buildLog: (org: string, deployment: string) =>
    request<string>(`${o(org)}/deployments/${id(deployment)}/build-log`, { text: true }),

  // Metrics
  httpMetrics: (org: string, service: string, environment: string, since: string) =>
    request<HTTPMetrics>(`${o(org)}/services/${id(service)}/http-metrics`, { query: { environment, since } }),
  edgeTraffic: (org: string, service: string, params?: { environment?: string; range?: EdgeTrafficRange; tz_offset?: number }) =>
    request<EdgeTrafficReport>(`${o(org)}/services/${id(service)}/edge-traffic`, { query: params }),
  edgeRedirects: (org: string, service: string) =>
    request<{ redirects: EdgeRedirect[] }>(`${o(org)}/services/${id(service)}/redirects`),
  upsertEdgeRedirect: (org: string, service: string, body: { source_path: string; target_url: string; status_code?: number }) =>
    request<EdgeRedirect>(`${o(org)}/services/${id(service)}/redirects`, { method: 'POST', body }),
  deleteEdgeRedirect: (org: string, service: string, redirect: string) =>
    request<void>(`${o(org)}/services/${id(service)}/redirects/${id(redirect)}`, { method: 'DELETE' }),
  metrics: (org: string, service: string, environment?: string, since?: string) =>
    request<ServiceMetricsResponse>(`${o(org)}/services/${id(service)}/metrics`, { query: { environment, since } }).then((r) => ({
      items: r.items ?? [],
      next: r.next ?? '',
      replicas: r.replicas ?? [],
      scale_events: r.scale_events ?? [],
      series: r.series ?? [],
      resolution_seconds: r.resolution_seconds,
      tier: r.tier,
    })),

  // Nodes (platform admin)
  nodes: () => list<BerthNode>('/nodes'),
  nodeResources: () => request<NodeResourceList>('/nodes/resources'),
  nodeMetrics: (node: string, since?: string) =>
    request<{ points: NodeMemory[]; resolution_seconds?: number; tier?: string }>(`/nodes/${id(node)}/metrics`, { query: { since } }),
  createJoinToken: (ingress: boolean) =>
    request<JoinTokenResult>('/nodes/join-tokens', { method: 'POST', body: { ingress } }),
  deleteNode: (node: string) => request<void>(`/nodes/${id(node)}`, { method: 'DELETE' }),
  setNodePublicAddress: (node: string, publicAddress: string) =>
    request<BerthNode>(`/nodes/${id(node)}`, { method: 'PATCH', body: { public_address: publicAddress } }),
  patchNode: (node: string, body: NodePatch) => request<BerthNode>(`/nodes/${id(node)}`, { method: 'PATCH', body }),
  drainNode: (node: string) => request<DrainResult>(`/nodes/${id(node)}/drain`, { method: 'POST' }),
  panelEndpoints: () => request<PanelEndpoints>('/nodes/panel-endpoints'),
  putPanelEndpoints: (endpoints: string[], retired?: string[]) =>
    request<PanelEndpoints>('/nodes/panel-endpoints', { method: 'PUT', body: retired === undefined ? { endpoints } : { endpoints, retired } }),
  panelBackends: () => request<PanelBackends>('/nodes/panel-backends'),
  panelMove: () => request<PanelMoveStatus>('/nodes/panel-move'),
  /** Prepares the move; the destination node's agent then sets the node up by itself. */
  startPanelMove: (nodeId: string) => request<{ move: PanelMove }>('/nodes/panel-move', { method: 'POST', body: { node_id: nodeId } }),
  /** Retires this panel in favour of the standby on the destination. */
  switchPanelMove: (body: { confirm: string; force?: boolean }) => request<PanelMove>('/nodes/panel-move/switch', { method: 'POST', body }),
  cancelPanelMove: () => request<void>('/nodes/panel-move/cancel', { method: 'POST' }),
  completePanelMove: () => request<void>('/nodes/panel-move/complete', { method: 'POST' }),
  putPanelBackends: (backends: string[]) => request<PanelBackends>('/nodes/panel-backends', { method: 'PUT', body: { backends } }),
  /** Takes a node out of service; `confirm` must be the node's exact name. */
  offlineNode: (node: string, confirm: string) => request<BerthNode>(`/nodes/${id(node)}/offline`, { method: 'POST', body: { confirm } }),
  onlineNode: (node: string) => request<BerthNode>(`/nodes/${id(node)}/online`, { method: 'POST' }),

  // Updates (platform admin)
  updates: () => request<UpdateStatus>('/updates'),
  checkUpdates: () => request<UpdateStatus>('/updates/check', { method: 'POST' }),
  patchUpdateSettings: (body: UpdateSettingsInput) => request<UpdateStatus>('/updates/settings', { method: 'PATCH', body }),
  startUpgrade: (version: string, allowUnsigned: boolean) =>
    request<UpdateStatus>('/updates/upgrade', { method: 'POST', body: { version, allow_unsigned: allowUnsigned } }),
  updateAgents: (nodeIds?: string[]) =>
    request<UpdateStatus>('/updates/agents', { method: 'POST', body: nodeIds?.length ? { node_ids: nodeIds } : {} }),
  // Panel domain (platform admin)
  nodeCleanup: () => request<NodeCleanupState>('/platform/node-cleanup'),
  putNodeCleanup: (body: NodeCleanupSettings) => request<NodeCleanupState>('/platform/node-cleanup', { method: 'PUT', body }),
  runNodeCleanup: () => request<void>('/platform/node-cleanup/run', { method: 'POST' }),
  deleteNodeVolume: (node: string, name: string, confirm: string) => request<void>(`/platform/node-cleanup/nodes/${id(node)}/volumes/${id(name)}`, { method: 'DELETE', body: { confirm } }),
  systemStorage: (fresh = false) => request<SystemStorage>(`/platform/storage${fresh ? '?fresh=1' : ''}`),
  previewStorageCleanup: (body: StorageCleanupRequest) => request<StorageCleanupView>('/platform/storage/cleanup/preview', { method: 'POST', body }),
  storageCleanup: (body: StorageCleanupRequest) => request<StorageCleanupView>('/platform/storage/cleanup', { method: 'POST', body }),
  previewStorageVolume: (node: string, name: string) => request<StorageVolumeResult>(`/platform/storage/nodes/${id(node)}/volumes/${id(name)}/preview`, { method: 'POST', body: {} }),
  deleteStorageVolume: (node: string, name: string, confirm: string) => request<StorageVolumeResult>(`/platform/storage/nodes/${id(node)}/volumes/${id(name)}`, { method: 'DELETE', body: { confirm } }),
  panelDomain: () => request<PanelDomainState>('/platform/panel-domain'),
  platformDemo: () => request<DemoStatus>('/platform/demo'),
  updatePlatformDemo: (ttl_seconds: number) =>
    request<DemoStatus>('/platform/demo', { method: 'PUT', body: { ttl_seconds } }),
  initPlatformDemo: () => request<DemoStatus>('/platform/demo/init', { method: 'POST', body: {} }),
  cleanupPlatformDemo: () => request<DemoSweepReport>('/platform/demo/cleanup', { method: 'POST', body: {} }),
  platformFeatureFlags: () => list<PlatformFeatureFlag>('/platform/feature-flags'),
  createPlatformFeatureFlag: (body: PlatformFeatureFlagInput) =>
    request<PlatformFeatureFlag>('/platform/feature-flags', { method: 'POST', body }),
  platformFeatureFlag: (key: string) =>
    request<{ flag: PlatformFeatureFlag; orgs: OrgFeatureFlagWithOrg[] }>(`/platform/feature-flags/${id(key)}`),
  updatePlatformFeatureFlag: (key: string, body: PlatformFeatureFlagInput) =>
    request<PlatformFeatureFlag>(`/platform/feature-flags/${id(key)}`, { method: 'PUT', body }),
  deletePlatformFeatureFlag: (key: string) =>
    request<void>(`/platform/feature-flags/${id(key)}`, { method: 'DELETE' }),
  setPlatformFeatureFlagInternalAccess: (key: string, enabled: boolean) =>
    request<PlatformFeatureFlag>(`/platform/feature-flags/${id(key)}/internal-access`, { method: 'PUT', body: { enabled } }),
  platformFeatureFlagOrgs: (key: string, limit = 100, offset = 0) =>
    list<OrgFeatureFlagWithOrg>(`/platform/feature-flags/${id(key)}/orgs`, { limit, offset }),
  evaluatePlatformFeatureFlag: (key: string, body: { org_id: string; internal?: boolean; attributes?: Record<string, string> }) =>
    request<FlagEvalResult>(`/platform/feature-flags/${id(key)}/evaluate`, { method: 'POST', body }),
  platformOrgFeatureFlags: (org: string) =>
    request<OrgPlatformFlagsView>(`/platform/orgs/${id(org)}/feature-flags`),
  updatePlatformOrgFeatureFlags: (org: string, body: { flags?: OrgFlagAssignment[]; feature_flags?: string[] }) =>
    request<OrgPlatformFlagsView>(`/platform/orgs/${id(org)}/feature-flags`, { method: 'PUT', body }),
  platformStaticStorage: () => request<StaticStorageConfigView>('/platform/static-storage'),
  putPlatformStaticStorage: (body: StaticStorageConfigInput) =>
    request<StaticStorageConfigView>('/platform/static-storage', { method: 'PUT', body }),
  putPanelDomain: (body: PanelDomainInput) => request<PanelDomainState>('/platform/panel-domain', { method: 'PUT', body }),
  deletePanelDomain: () => request<void>('/platform/panel-domain', { method: 'DELETE' }),
  switchPanelDomain: () => request<PanelDomainState>('/platform/panel-domain/switch', { method: 'POST' }),
  checkPanelDomainDns: async (domain: string): Promise<PanelDnsCheck> => {
    const r = await request<PanelDnsCheck>('/platform/panel-domain/dns-check', { method: 'POST', body: { domain } })
    return { ...r, resolved: r.resolved ?? [], expected: r.expected ?? [] }
  },
  publicPorts: (org: string, svc: string) => request<ServicePublicPortsResponse>(`${o(org)}/services/${id(svc)}/public-ports`),
  putPublicPorts: (org: string, svc: string, ports: PublicPortInput[]) =>
    request<ServicePublicPortsResponse>(`${o(org)}/services/${id(svc)}/public-ports`, { method: 'PUT', body: { ports } }),
  platformPublicPorts: () => request<PlatformPublicPortsSettings>('/platform/public-ports'),
  putPlatformPublicPorts: (body: { allowed_custom_public_ports: string; default_udp_rate_limit_pps: number }) =>
    request<PlatformPublicPortsSettings>('/platform/public-ports', { method: 'PUT', body }),
  platformSandboxSettings: () => request<SandboxPlatformSettings>('/platform/sandboxes/settings'),
  putPlatformSandboxSettings: (body: SandboxPlatformSettings) =>
    request<SandboxPlatformSettings>('/platform/sandboxes/settings', { method: 'PUT', body }),
  platformTelemetry: () => request<TelemetryPlatformView>('/platform/telemetry'),
  putPlatformTelemetry: (body: TelemetryPlatformPutInput) =>
    request<TelemetryPlatformView>('/platform/telemetry', { method: 'PUT', body }),
  installPlatformDuckDB: () =>
    request<DuckDBBinaryStatus>('/platform/telemetry/duckdb/install', { method: 'POST' }),
  orgTelemetryArchives: (org: string, dataset?: ColdArchiveDataset) =>
    request<{ items: ColdArchivePartition[] }>(`${o(org)}/telemetry/archives`, { query: dataset ? { dataset } : undefined }),
  lookupOrgTelemetryArchive: (
    org: string,
    body: { dataset: ColdArchiveDataset; day_utc: string; trace_id?: string; request_id?: string },
  ) => request<{ dataset: string; day_utc: string; items: Record<string, unknown>[] }>(`${o(org)}/telemetry/archives/export`, { method: 'POST', body }),
  downloadOrgTelemetryArchive: (
    org: string,
    body: { dataset: ColdArchiveDataset; day_utc: string; part?: string },
  ) => request<Blob>(`${o(org)}/telemetry/archives/export`, { method: 'POST', body, blob: true }),
  queryOrgTelemetry: (org: string, body: DuckQueryRequest) =>
    request<DuckQueryResult>(`${o(org)}/telemetry/query`, { method: 'POST', body }),
  compactOrgTelemetry: (org: string) =>
    request<ColdArchiveCompactionReport>(`${o(org)}/telemetry/compact`, { method: 'POST' }),

  // Platform Cloud Compute (providers, pools, elastic machines, kill switch)
  cloudProviders: async (): Promise<CloudProvider[]> => {
    const r = await request<{ providers?: CloudProvider[] }>('/platform/cloud-providers')
    return r?.providers ?? []
  },
  createCloudProvider: (body: CloudProviderInput) =>
    request<CloudProvider>('/platform/cloud-providers', { method: 'POST', body }),
  updateCloudProvider: (provider: string, body: CloudProviderPatch) =>
    request<CloudProvider>(`/platform/cloud-providers/${id(provider)}`, { method: 'PATCH', body }),
  deleteCloudProvider: (provider: string) =>
    request<void>(`/platform/cloud-providers/${id(provider)}`, { method: 'DELETE' }),
  validateCloudProvider: (provider: string) =>
    request<{ ok: boolean }>(`/platform/cloud-providers/${id(provider)}/validate`, { method: 'POST' }),
  cloudProviderRegions: async (provider: string): Promise<CloudRegionOption[]> => {
    const r = await request<{ regions?: CloudRegionOption[] }>(`/platform/cloud-providers/${id(provider)}/regions`)
    return r?.regions ?? []
  },
  cloudProviderInstanceTypes: async (provider: string, region?: string): Promise<CloudInstanceTypeOption[]> => {
    const r = await request<{ instance_types?: CloudInstanceTypeOption[] }>(
      `/platform/cloud-providers/${id(provider)}/instance-types`,
      { query: { region: region || undefined } },
    )
    return r?.instance_types ?? []
  },
  machinePools: async (): Promise<MachinePool[]> => {
    const r = await request<{ pools?: MachinePool[] }>('/platform/machine-pools')
    return r?.pools ?? []
  },
  createMachinePool: (body: MachinePoolInput) =>
    request<MachinePool>('/platform/machine-pools', { method: 'POST', body }),
  updateMachinePool: (pool: string, body: Partial<MachinePoolInput>) =>
    request<MachinePool>(`/platform/machine-pools/${id(pool)}`, { method: 'PATCH', body }),
  deleteMachinePool: (pool: string) =>
    request<void>(`/platform/machine-pools/${id(pool)}`, { method: 'DELETE' }),
  machines: async (opts: { pool_id?: string; include_deleted?: boolean } = {}): Promise<MachineInstance[]> => {
    const r = await request<{ machines?: MachineInstance[] }>('/platform/machines', {
      query: { pool_id: opts.pool_id || undefined, include_deleted: opts.include_deleted ? 'true' : undefined },
    })
    return r?.machines ?? []
  },
  provisionMachine: (poolId: string) =>
    request<MachineInstance>('/platform/machines', { method: 'POST', body: { pool_id: poolId } }),
  drainMachine: (machine: string) =>
    request<{ ok: boolean }>(`/platform/machines/${id(machine)}/drain`, { method: 'POST' }),
  deleteMachine: (machine: string) =>
    request<void>(`/platform/machines/${id(machine)}`, { method: 'DELETE' }),
  cloudKillSwitch: () => request<CloudKillSwitch>('/platform/machines/kill-switch'),
  putCloudKillSwitch: (body: { paused: boolean; reason?: string; terminate_all?: boolean }) =>
    request<{ kill_switch: CloudKillSwitch; terminated_machines: number }>('/platform/machines/kill-switch', { method: 'PUT', body }),

  // Org GitHub Actions Runners
  runnerProfiles: async (org: string): Promise<RunnerProfile[]> => {
    const r = await request<{ profiles?: RunnerProfile[] }>(`${o(org)}/runner-profiles`)
    return r?.profiles ?? []
  },
  createRunnerProfile: (org: string, body: RunnerProfileInput) =>
    request<RunnerProfile>(`${o(org)}/runner-profiles`, { method: 'POST', body }),
  updateRunnerProfile: (org: string, profile: string, body: Partial<RunnerProfileInput>) =>
    request<RunnerProfile>(`${o(org)}/runner-profiles/${id(profile)}`, { method: 'PATCH', body }),
  deleteRunnerProfile: (org: string, profile: string) =>
    request<void>(`${o(org)}/runner-profiles/${id(profile)}`, { method: 'DELETE' }),
  runnerJobs: async (org: string, opts: { status?: RunnerJobStatus | ''; limit?: number } = {}): Promise<RunnerJob[]> => {
    const r = await request<{ jobs?: RunnerJob[] }>(`${o(org)}/runner-jobs`, {
      query: { status: opts.status || undefined, limit: opts.limit || undefined },
    })
    return r?.jobs ?? []
  },
  cancelRunnerJob: (org: string, job: string) =>
    request<{ ok: boolean }>(`${o(org)}/runner-jobs/${id(job)}/cancel`, { method: 'POST' }),

  // Isolated Sandboxes (org-scoped)
  sandboxTemplates: async (org: string): Promise<SandboxTemplatesResponse> => {
    const r = await request<SandboxTemplatesResponse>(`${o(org)}/sandboxes/templates`)
    return {
      items: r?.items ?? [],
      custom_templates: r?.custom_templates ?? [],
      next: typeof r?.next === 'string' ? r.next : '',
      defaults: r?.defaults,
    }
  },
  createSandboxTemplate: (org: string, body: CustomSandboxTemplateInput, signal?: AbortSignal) =>
    request<CustomSandboxTemplate>(`${o(org)}/sandboxes/templates`, { method: 'POST', body, signal }),
  updateSandboxTemplate: (org: string, template: string, body: CustomSandboxTemplateUpdate, signal?: AbortSignal) =>
    request<CustomSandboxTemplate>(`${o(org)}/sandboxes/templates/${id(template)}`, { method: 'PATCH', body, signal }),
  deleteSandboxTemplate: (org: string, template: string) =>
    request<void>(`${o(org)}/sandboxes/templates/${id(template)}`, { method: 'DELETE' }),
  sandboxes: (org: string, opts: { status?: SandboxStatus | ''; node_id?: string; limit?: number } = {}) =>
    list<Sandbox>(`${o(org)}/sandboxes`, {
      status: opts.status || undefined,
      node_id: opts.node_id || undefined,
      limit: opts.limit,
    }),
  createSandbox: (org: string, body: SandboxCreateInput, signal?: AbortSignal) =>
    request<Sandbox>(`${o(org)}/sandboxes`, { method: 'POST', body, signal }),
  sandbox: (org: string, sandbox: string) =>
    request<Sandbox>(`${o(org)}/sandboxes/${id(sandbox)}`),
  sandboxStats: (org: string, sandbox: string) =>
    request<SandboxStats>(`${o(org)}/sandboxes/${id(sandbox)}/stats`),
  execSandbox: (org: string, sandbox: string, body: SandboxExecInput, signal?: AbortSignal) =>
    request<SandboxExecResult>(`${o(org)}/sandboxes/${id(sandbox)}/exec`, { method: 'POST', body, signal }),
  listSandboxFiles: async (org: string, sandbox: string, path: string, depth = 1): Promise<SandboxFileListResponse> => {
    const r = await request<SandboxFileListResponse>(`${o(org)}/sandboxes/${id(sandbox)}/files`, {
      query: { path, list: 1, depth },
    })
    return { path: r?.path ?? path, entries: r?.entries ?? [], truncated: !!r?.truncated }
  },
  readSandboxFile: (
    org: string,
    sandbox: string,
    path: string,
    encoding: 'utf8' | 'base64' = 'utf8',
    signal?: AbortSignal,
  ) =>
    request<SandboxFileReadResponse>(`${o(org)}/sandboxes/${id(sandbox)}/files`, {
      query: { path, encoding },
      signal,
    }),
  writeSandboxFile: (org: string, sandbox: string, body: SandboxFileWriteInput) =>
    request<SandboxFileWriteResponse>(`${o(org)}/sandboxes/${id(sandbox)}/files`, { method: 'PUT', body }),
  deleteSandboxFile: (org: string, sandbox: string, path: string) =>
    request<void>(`${o(org)}/sandboxes/${id(sandbox)}/files`, { method: 'DELETE', query: { path } }),
  setSandboxTimeout: (org: string, sandbox: string, idle_timeout_seconds: number) =>
    request<Sandbox>(`${o(org)}/sandboxes/${id(sandbox)}/timeout`, { method: 'PATCH', body: { idle_timeout_seconds } }),
  killSandbox: (org: string, sandbox: string, reason?: string) =>
    request<Sandbox>(`${o(org)}/sandboxes/${id(sandbox)}/kill`, {
      method: 'POST',
      ...(reason ? { body: { reason } } : {}),
    }),
  deleteSandbox: (org: string, sandbox: string) =>
    request<void>(`${o(org)}/sandboxes/${id(sandbox)}`, { method: 'DELETE' }),
  exposeSandboxPort: (org: string, sandbox: string, body: SandboxExposePortInput, signal?: AbortSignal) =>
    request<SandboxExposePortResponse>(`${o(org)}/sandboxes/${id(sandbox)}/ports`, { method: 'POST', body, signal }),
  unexposeSandboxPort: (org: string, sandbox: string, port: number) =>
    request<void>(`${o(org)}/sandboxes/${id(sandbox)}/ports/${port}`, { method: 'DELETE' }),
  sandboxSnapshots: (org: string) => list<SandboxSnapshot>(`${o(org)}/sandboxes/snapshots`),
  createSandboxSnapshot: (org: string, sandbox: string, name: string) =>
    request<SandboxSnapshot>(`${o(org)}/sandboxes/${id(sandbox)}/snapshots`, { method: 'POST', body: { name } }),
  deleteSandboxSnapshot: (org: string, snapshot: string) =>
    request<void>(`${o(org)}/sandboxes/snapshots/${id(snapshot)}`, { method: 'DELETE' }),
  stopSandbox: (org: string, sandbox: string) =>
    request<Sandbox>(`${o(org)}/sandboxes/${id(sandbox)}/stop`, { method: 'POST', body: {} }),
  startSandbox: (org: string, sandbox: string) =>
    request<Sandbox>(`${o(org)}/sandboxes/${id(sandbox)}/start`, { method: 'POST', body: {} }),
  pauseSandbox: (org: string, sandbox: string, body: { archive_to_s3?: boolean; fallback?: 'stop' } = {}) =>
    request<Sandbox>(`${o(org)}/sandboxes/${id(sandbox)}/pause`, { method: 'POST', body }),
  resumeSandbox: (org: string, sandbox: string, body: { fallback?: 'cold_start' } = {}) =>
    request<SandboxResumeResponse>(`${o(org)}/sandboxes/${id(sandbox)}/resume`, { method: 'POST', body }),
  forkSandbox: (org: string, sandbox: string, body: { name?: string } = {}) =>
    request<Sandbox>(`${o(org)}/sandboxes/${id(sandbox)}/fork`, { method: 'POST', body }),
  issueSandboxToken: (org: string, sandbox: string, body: SandboxTokenIssueInput = {}, signal?: AbortSignal) =>
    request<SandboxTokenIssueResponse>(`${o(org)}/sandboxes/${id(sandbox)}/tokens`, { method: 'POST', body, signal }),
  revokeSandboxTokens: (org: string, sandbox: string, body: { jti?: string; all?: boolean } = { all: true }) =>
    request<{ epoch: number }>(`${o(org)}/sandboxes/${id(sandbox)}/tokens/revoke`, { method: 'POST', body }),
  sandboxProcesses: (org: string, sandbox: string) =>
    list<SandboxProcess>(`${o(org)}/sandboxes/${id(sandbox)}/processes`),
  startSandboxProcess: (org: string, sandbox: string, body: SandboxProcessStartInput) =>
    request<SandboxProcess>(`${o(org)}/sandboxes/${id(sandbox)}/processes`, { method: 'POST', body }),
  sandboxProcessLogs: (org: string, sandbox: string, proc: string, tail_bytes = 65536, signal?: AbortSignal) =>
    request<{ logs: string }>(`${o(org)}/sandboxes/${id(sandbox)}/processes/${id(proc)}/logs`, { query: { tail_bytes }, signal }),
  killSandboxProcess: (org: string, sandbox: string, proc: string) =>
    request<void>(`${o(org)}/sandboxes/${id(sandbox)}/processes/${id(proc)}`, { method: 'DELETE' }),
  sandboxUsage: (org: string, query: SandboxUsageQuery = {}) =>
    request<SandboxUsageResponse>(`${o(org)}/sandboxes/usage`, { query: query as Record<string, string | undefined> }),
  sandboxUsageExportUrl: (org: string, format: 'csv' | 'ndjson', query: SandboxUsageQuery = {}) => {
    const p = new URLSearchParams({ format })
    if (query.from) p.set('from', query.from)
    if (query.to) p.set('to', query.to)
    if (query.project_id) p.set('project_id', query.project_id)
    if (query.external_user_id) p.set('external_user_id', query.external_user_id)
    if (query.template) p.set('template', query.template)
    return `/api/v1${o(org)}/sandboxes/usage/export?${p.toString()}`
  },

  // GitHub App
  githubApp: () => request<GitHubApp>('/github/app'),
  /** The app's install page on GitHub, with a single-use state for this org and session. */
  connectGitHub: (org: string, returnTo?: string) =>
    request<{ url: string }>(`${o(org)}/github/connect`, { method: 'POST', body: returnTo ? { return_to: returnTo } : {} }),
  githubRepos: (org: string) => list<GitHubRepo>(`${o(org)}/github/repos`),
  githubInstallations: (org: string) => list<GitHubInstallationView>(`${o(org)}/github/installations`),
  unlinkInstallation: (org: string, id: number) =>
    request<void>(`${o(org)}/github/installations/${id}`, { method: 'DELETE' }),
  githubAppSettings: () => request<GitHubAppStatus>('/platform/github-app'),
  startGitHubManifest: (body: GitHubManifestInput) =>
    request<GitHubManifestStart>('/platform/github-app/manifest', { method: 'POST', body }),
  updateGitHubAppURLs: (confirmManual: boolean) =>
    request<GitHubAppStatus>('/platform/github-app/urls', { method: 'POST', body: { confirm_manual: confirmManual } }),
  deleteGitHubApp: () => request<void>('/platform/github-app', { method: 'DELETE' }),

  // GitLab / Gitea connections
  gitConnections: async (org: string) => (await request<{ connections: GitConnection[] }>(`${o(org)}/git/connections`)).connections ?? [],
  createGitConnection: (org: string, body: GitConnectionInput) =>
    request<GitConnection>(`${o(org)}/git/connections`, { method: 'POST', body }),
  updateGitConnection: (org: string, connection: string, body: { name?: string; token?: string }) =>
    request<GitConnection>(`${o(org)}/git/connections/${id(connection)}`, { method: 'PATCH', body }),
  deleteGitConnection: (org: string, connection: string) =>
    request<void>(`${o(org)}/git/connections/${id(connection)}`, { method: 'DELETE' }),
  gitRepos: async (org: string, connection: string) =>
    (await request<{ repos: GitRepo[] }>(`${o(org)}/git/connections/${id(connection)}/repos`)).repos ?? [],
  gitTrustedHosts: async () => (await request<{ hosts: string[] }>('/platform/git-trusted-hosts')).hosts ?? [],
  putGitTrustedHosts: async (hosts: string[]) =>
    (await request<{ hosts: string[] }>('/platform/git-trusted-hosts', { method: 'PUT', body: { hosts } })).hosts ?? [],

  // Templates and compose (dry_run: plan without writing)
  publicTemplates: () => list<Template>('/public/templates'),
  templates: () => list<Template>('/templates'),
  installTemplate: (
    org: string,
    project: string,
    template: string,
    variables: Record<string, string>,
    dryRun: boolean,
    databases?: Record<string, TemplateDatabaseChoice>,
    registryCredentials?: Record<string, string>,
  ) =>
    request<ImportResult>(`${o(org)}/projects/${id(project)}/templates/${id(template)}`, {
      method: 'POST',
      body: { variables, databases, registry_credentials: registryCredentials },
      query: { dry_run: dryRun ? 1 : undefined },
    }),
  importCompose: (org: string, project: string, body: { compose_yaml: string; repo_url?: string; branch?: string }, dryRun: boolean) =>
    request<ImportResult>(`${o(org)}/projects/${id(project)}/compose`, {
      method: 'POST',
      body,
      query: { dry_run: dryRun ? 1 : undefined },
    }),

  // Databases
  createDatabase: (
    org: string,
    project: string,
    body: {
      name: string; kind: DatabaseKind; version?: string; link_to?: string[]; backup_hour?: number; backup_schedule?: BackupSchedule; memory_mb?: number; replicas?: number
      /** A custom image built on the version's official image, optionally pulled with an org registry credential. */
      image?: string; registry_credential_id?: string; volume_size_gb?: number
    },
  ) =>
    request<DatabaseView>(`${o(org)}/projects/${id(project)}/services`, {
      method: 'POST',
      body: {
        name: body.name,
        source: {
          type: 'database', database_kind: body.kind, database_version: body.version || undefined,
          ...(body.image ? { database_custom_image: true, image: body.image, registry_credential_id: body.registry_credential_id || undefined } : {}),
        },
        volume_size_gb: body.volume_size_gb || undefined,
        ...(body.memory_mb ? { resources: { memory_mb: body.memory_mb } } : {}),
        link_to: body.link_to,
        backup_hour: body.backup_schedule ? undefined : body.backup_hour,
        backup_schedule: body.backup_schedule,
        replicas: body.replicas,
      },
    }),
  databaseCatalog: () => request<DatabaseCatalog>('/database-catalog'),
  databaseStorage: (org: string, service: string, environment?: string) =>
    request<DatabaseStorage>(`${o(org)}/services/${id(service)}/storage`, { query: { environment } }),
  setDatabaseVolumeSize: (org: string, service: string, sizeGB: number, environment?: string) =>
    request<DatabaseStorage>(`${o(org)}/services/${id(service)}/storage`, { method: 'PUT', body: { size_gb: sizeGB }, query: { environment } }),
  links: (org: string, service: string) => request<DatabaseView>(`${o(org)}/services/${id(service)}/links`),
  addLink: (org: string, service: string, target: string) =>
    request<DatabaseView>(`${o(org)}/services/${id(service)}/links`, { method: 'POST', body: { service_id: target } }),
  deleteLink: (org: string, service: string, target: string) =>
    request<void>(`${o(org)}/services/${id(service)}/links/${id(target)}`, { method: 'DELETE' }),
  putOrgShare: (org: string, service: string, shared: boolean) =>
    request<DatabaseView>(`${o(org)}/services/${id(service)}/org-share`, { method: 'PUT', body: { shared } }),
  sharedDatabases: (org: string, project?: string) => request<SharedDatabase[]>(`${o(org)}/shared-databases`, { query: { project } }),
  projectDependencies: (org: string, project: string, environmentId?: string) =>
    request<ProjectDependenciesView>(`${o(org)}/projects/${id(project)}/dependencies`, {
      query: environmentId ? { environment_id: environmentId } : undefined,
    }),
  addProjectDependency: (org: string, project: string, body: AddServiceDependencyInput) =>
    request<ServiceDependency>(`${o(org)}/projects/${id(project)}/dependencies`, { method: 'POST', body }),
  deleteProjectDependency: (org: string, project: string, sourceServiceId: string, targetServiceId: string) =>
    request<void>(`${o(org)}/projects/${id(project)}/dependencies/${id(sourceServiceId)}/${id(targetServiceId)}`, { method: 'DELETE' }),
  putPreviewDatabase: (org: string, service: string, mode: PreviewDatabaseMode) =>
    request<PreviewModeChange>(`${o(org)}/services/${id(service)}/preview-database`, { method: 'PUT', body: { mode } }),
  connection: async (org: string, service: string, environment?: string) =>
    normConnection(await request<DatabaseConnection>(`${o(org)}/services/${id(service)}/connection`, { query: { environment } })),
  /** Decrypts the database's credentials (audited, rate limited). Never cache the result. */
  revealCredentials: (org: string, service: string, environment?: string) =>
    request<DatabaseCredentials>(`${o(org)}/services/${id(service)}/connection/reveal`, { method: 'POST', query: { environment } }),
  putExternalAccess: async (org: string, service: string, body: ExternalAccessInput & { tls_issuer?: 'self_signed' | 'platform' }) => {
    const r = await request<ExternalAccessResult>(`${o(org)}/services/${id(service)}/external-access`, { method: 'PUT', body })
    return { ...r, connection: normConnection(r.connection), warnings: r.warnings ?? [] }
  },
  /** The database server's CA certificate (PEM). Public material, but still not worth caching across services. */
  externalCaCertificate: (org: string, service: string) =>
    request<string>(`${o(org)}/services/${id(service)}/external-access/ca.pem`, { text: true }),
  /** Check DNS resolution for platform-issued external access certificate. */
  checkExternalAccessDNS: (org: string, service: string) =>
    request<{ host: string; expected: string[]; actual: string[]; ok: boolean }>(`${o(org)}/services/${id(service)}/external-access/dns-check`, { method: 'POST' }),

  // Point-in-time recovery (PostgreSQL only; other kinds answer 422 pitr_unsupported).
  // GET/DELETE/base-backups take the environment as `?environment=`, PUT/restore in the body.
  pitr: (org: string, service: string, environment?: string) =>
    request<PitrView>(`${o(org)}/services/${id(service)}/pitr`, { query: { environment } }),
  enablePitr: (org: string, service: string, windowDays: number, environment?: string) =>
    request<PitrView>(`${o(org)}/services/${id(service)}/pitr`, { method: 'PUT', body: { window_days: windowDays, environment_id: environment } }),
  disablePitr: (org: string, service: string, environment?: string) =>
    request<PitrView>(`${o(org)}/services/${id(service)}/pitr`, { method: 'DELETE', query: { environment } }),
  pitrBaseBackup: (org: string, service: string, environment?: string) =>
    request<PitrBase>(`${o(org)}/services/${id(service)}/pitr/base-backups`, { method: 'POST', query: { environment } }),
  pitrRestore: (org: string, service: string, body: { target_time: string; name?: string }, environment?: string) =>
    request<PitrRestore>(`${o(org)}/services/${id(service)}/pitr/restore`, { method: 'POST', body: { ...body, environment_id: environment } }),
  pitrRestoreStatus: (org: string, service: string, restore: string) =>
    request<PitrRestore>(`${o(org)}/services/${id(service)}/pitr/restores/${id(restore)}`),

  // Backups
  backups: (org: string, service: string) => list<Backup>(`${o(org)}/services/${id(service)}/backups`, { limit: 50 }),
  runBackup: (org: string, service: string, environment?: string) =>
    request<Backup>(`${o(org)}/services/${id(service)}/backups`, { method: 'POST', body: environment ? { environment_id: environment } : {} }),
  putBackupSchedule: (org: string, service: string, schedule: BackupSchedule) =>
    request<{ service_id: string; hour: number; schedule: BackupScheduleView }>(`${o(org)}/services/${id(service)}/backup-schedule`, { method: 'PUT', body: schedule }),
  /** Validates a schedule and lists its next runs; nothing is saved. */
  previewBackupSchedule: (org: string, schedule: BackupSchedule) =>
    request<BackupScheduleView>(`${o(org)}/backup-schedule/preview`, { method: 'POST', body: schedule }),
  /** null when the org has none (404). */
  projectBackupSettings: (org: string, project: string) =>
    request<{ target_configured: boolean }>(`${o(org)}/projects/${id(project)}/backup-settings`),
  backupTarget: async (org: string): Promise<BackupTarget | null> => {
    try {
      return await request<BackupTarget>(`${o(org)}/backup-target`)
    } catch (e) {
      // The same route can also return 404 for a missing or inaccessible organization.
      if (e instanceof ApiError && e.status === 404 && e.envelope && e.code === 'not_found' && e.message === 'backup target not found') return null
      throw e
    }
  },
  putBackupTarget: (org: string, body: BackupTargetInput) =>
    request<BackupTarget>(`${o(org)}/backup-target`, { method: 'PUT', body }),
  setBackupEncryption: (org: string, passphrase: string) =>
    request<BackupTarget>(`${o(org)}/backup-target/encryption`, { method: 'POST', body: { passphrase } }),
  deleteBackupTarget: (org: string) => request<void>(`${o(org)}/backup-target`, { method: 'DELETE' }),
  serviceBackupSettings: (org: string, service: string, environment?: string) =>
    request<ServiceBackupSettings>(`${o(org)}/services/${id(service)}/backup-settings`, { query: environment ? { environment } : undefined }),
  putServiceBackupSettings: (org: string, service: string, body: ServiceBackupSettingsInput, environment?: string) =>
    request<ServiceBackupSettings>(`${o(org)}/services/${id(service)}/backup-settings`, { method: 'PUT', body, query: environment ? { environment } : undefined }),
  restoreBackup: (org: string, service: string, backup: string, body: BackupRestoreInput) =>
    request<BackupRestore>(`${o(org)}/services/${id(service)}/backups/${id(backup)}/restore`, { method: 'POST', body }),
  backupRestores: (org: string, service: string, backup: string) =>
    list<BackupRestore>(`${o(org)}/services/${id(service)}/backups/${id(backup)}/restores`, { limit: 50 }),
  backupRestoreStatus: (org: string, service: string, backup: string, restore: string) =>
    request<BackupRestore>(`${o(org)}/services/${id(service)}/backups/${id(backup)}/restores/${id(restore)}`),
  prepareBackupDownload: (org: string, service: string, backup: string, body: BackupDownloadInput) =>
    request<BackupDownloadResponse>(`${o(org)}/services/${id(service)}/backups/${id(backup)}/download`, { method: 'POST', body }),

  // Notifications
  logRetention: (org: string, service: string, environment: string) => request<LogRetention>(`${o(org)}/services/${id(service)}/logs/retention`, { query: { environment } }),
  searchLogs: <T extends RuntimeLogHit | BuildLogHit = RuntimeLogHit>(org: string, service: string, query: Record<string, string | number | undefined>, signal?: AbortSignal) =>
    request<LogSearchPage<T>>(`${o(org)}/services/${id(service)}/logs/search`, { query, signal }).then((p) => ({ ...p, items: p.items ?? [], next: p.next ?? '' })),
  logContext: (org: string, service: string, query: { environment: string; id: number; before: number; after: number }) =>
    request<LogContext>(`${o(org)}/services/${id(service)}/logs/context`, { query }).then((c) => ({ ...c, items: c.items ?? [] })),
  logDrains: (org: string) => list<LogDrain>(`${o(org)}/log-drains`),
  createLogDrain: (org: string, body: LogDrainInput) => request<LogDrain>(`${o(org)}/log-drains`, { method: 'POST', body }),
  updateLogDrain: (org: string, drain: string, body: LogDrainInput) => request<LogDrain>(`${o(org)}/log-drains/${id(drain)}`, { method: 'PUT', body }),
  deleteLogDrain: (org: string, drain: string) => request<void>(`${o(org)}/log-drains/${id(drain)}`, { method: 'DELETE' }),
  testLogDrain: (org: string, drain: string) => request<LogDrainTestResult>(`${o(org)}/log-drains/${id(drain)}/test`, { method: 'POST' }),
  notifications: (org: string) => request<NotificationSettings>(`${o(org)}/notifications`),
  putNotifications: (org: string, body: { language?: string; items: ChannelInput[] }) =>
    request<NotificationSettings>(`${o(org)}/notifications`, { method: 'PUT', body }),
  testNotification: (org: string, channel: string, body: NotifyTestInput) =>
    request<NotifyTestResult>(`${o(org)}/notifications/${id(channel)}/test`, { method: 'POST', body }),

  // Alerts and uptime monitors
  alertKinds: (org: string) => request<{ items: AlertKindInfo[] }>(`${o(org)}/alerts/kinds`).then((r) => r.items ?? []),
  alertRules: (org: string) => list<AlertRule>(`${o(org)}/alerts/rules`),
  createAlertRule: (org: string, body: AlertRuleInput) => request<AlertRule>(`${o(org)}/alerts/rules`, { method: 'POST', body }),
  updateAlertRule: (org: string, rule: string, body: AlertRuleParams) =>
    request<AlertRule>(`${o(org)}/alerts/rules/${id(rule)}`, { method: 'PATCH', body }),
  deleteAlertRule: (org: string, rule: string) => request<void>(`${o(org)}/alerts/rules/${id(rule)}`, { method: 'DELETE' }),
  alertIncidents: (org: string, opts: { state?: IncidentState; before?: string; limit?: number } = {}) =>
    list<AlertIncident>(`${o(org)}/alerts/incidents`, { state: opts.state, before: opts.before, limit: opts.limit }),
  // evidence_at is what the list showed: events counted since then stay unacknowledged.
  acknowledgeAlertIncident: (org: string, incident: string, body: { evidence_at?: string }) =>
    request<AlertIncident>(`${o(org)}/alerts/incidents/${id(incident)}/acknowledge`, { method: 'POST', body }),
  alertSilences: (org: string) => list<AlertSilence>(`${o(org)}/alert-silences`),
  createAlertSilence: (org: string, body: AlertSilenceInput) => request<AlertSilence>(`${o(org)}/alert-silences`, { method: 'POST', body }),
  updateAlertSilence: (org: string, silence: string, body: AlertSilenceInput) =>
    request<AlertSilence>(`${o(org)}/alert-silences/${id(silence)}`, { method: 'PATCH', body }),
  deleteAlertSilence: (org: string, silence: string) => request<void>(`${o(org)}/alert-silences/${id(silence)}`, { method: 'DELETE' }),
  monitors: (org: string) => list<UptimeMonitor>(`${o(org)}/uptime/monitors`),
  monitor: (org: string, monitor: string) => request<UptimeMonitor>(`${o(org)}/uptime/monitors/${id(monitor)}`),
  createMonitor: (org: string, body: MonitorInput) => request<UptimeMonitor>(`${o(org)}/uptime/monitors`, { method: 'POST', body }),
  updateMonitor: (org: string, monitor: string, body: MonitorInput) =>
    request<UptimeMonitor>(`${o(org)}/uptime/monitors/${id(monitor)}`, { method: 'PATCH', body }),
  deleteMonitor: (org: string, monitor: string) => request<void>(`${o(org)}/uptime/monitors/${id(monitor)}`, { method: 'DELETE' }),
  serviceMonitors: (org: string, service: string, environment?: string) =>
    list<UptimeMonitor>(`${o(org)}/services/${id(service)}/uptime`, { environment }),

  // CI/CD machine tokens (owner)
  machineTokens: (org: string) => list<MachineToken>(`${o(org)}/machine-tokens`),
  createMachineToken: (org: string, body: MachineTokenCreateInput) =>
    request<MachineTokenCreated>(`${o(org)}/machine-tokens`, { method: 'POST', body }),
  revokeMachineToken: (org: string, token: string) =>
    request<void>(`${o(org)}/machine-tokens/${id(token)}`, { method: 'DELETE' }),

  // Service deploy hooks
  deployHooks: (org: string, service: string) => list<DeployHook>(`${o(org)}/services/${id(service)}/deploy-hooks`),
  createDeployHook: (org: string, service: string, body: DeployHookCreateInput) =>
    request<DeployHookCreated>(`${o(org)}/services/${id(service)}/deploy-hooks`, { method: 'POST', body }),
  deleteDeployHook: (org: string, service: string, hook: string) =>
    request<void>(`${o(org)}/services/${id(service)}/deploy-hooks/${id(hook)}`, { method: 'DELETE' }),

  // Public status pages (org CRUD + public unauthenticated read)
  statusPages: (org: string) => list<StatusPage>(`${o(org)}/status-pages`),
  statusPage: (org: string, page: string) => request<StatusPageDetail>(`${o(org)}/status-pages/${id(page)}`),
  createStatusPage: (org: string, body: StatusPageInput) =>
    request<StatusPageDetail>(`${o(org)}/status-pages`, { method: 'POST', body }),
  updateStatusPage: (org: string, page: string, body: StatusPageInput) =>
    request<StatusPageDetail>(`${o(org)}/status-pages/${id(page)}`, { method: 'PATCH', body }),
  deleteStatusPage: (org: string, page: string) =>
    request<void>(`${o(org)}/status-pages/${id(page)}`, { method: 'DELETE' }),
  replaceStatusPageItems: (org: string, page: string, items: StatusPageItemInput[]) =>
    request<List<StatusPageItem>>(`${o(org)}/status-pages/${id(page)}/items`, { method: 'PUT', body: { items } }),
  createStatusIncident: (org: string, page: string, body: StatusIncidentInput) =>
    request<StatusIncident>(`${o(org)}/status-pages/${id(page)}/incidents`, { method: 'POST', body }),
  updateStatusIncident: (org: string, page: string, incident: string, body: StatusIncidentInput) =>
    request<StatusIncident>(`${o(org)}/status-pages/${id(page)}/incidents/${id(incident)}`, { method: 'PATCH', body }),
  deleteStatusIncident: (org: string, page: string, incident: string) =>
    request<void>(`${o(org)}/status-pages/${id(page)}/incidents/${id(incident)}`, { method: 'DELETE' }),
  addStatusIncidentUpdate: (org: string, page: string, incident: string, body: { status: StatusIncidentState; message: string }) =>
    request<StatusIncident>(`${o(org)}/status-pages/${id(page)}/incidents/${id(incident)}/updates`, { method: 'POST', body }),
  publicStatusPage: (slug: string) => request<PublicStatusPage>(`/public/status/${id(slug)}`),
}

// ---------- Server-sent events ----------

export interface Stream {
  close(): void
}

export interface StreamHandlers {
  /** Event name → handler with parsed JSON data (or the raw string when it is not JSON). */
  on: Record<string, (data: unknown) => void>
  /** Fires on every (re)connect. */
  onOpen?: () => void
  /** The connection dropped; we reconnect by ourselves with a growing delay. */
  onError?: () => void
  /**
   * The server refused the stream (401/403/404/422/501/503). Nothing reconnects after this:
   * the caller shows the reason and opens a new stream when the user asks to retry.
   */
  onFail?: (err: ApiError) => void
}

type EventSourceCtor = new (url: string, init?: EventSourceInit) => EventSource
let mockES: Promise<EventSourceCtor> | null = null

function parse(data: string): unknown {
  try {
    return JSON.parse(data, reviver)
  } catch {
    return data
  }
}

const FATAL_STATUS = new Set([401, 403, 404, 422, 501, 503])
const RETRY_MIN_MS = 1_000
const RETRY_MAX_MS = 30_000

/**
 * Asks the endpoint once with fetch why the EventSource failed (EventSource never exposes the
 * HTTP status). Returns the error when retrying cannot help, else null.
 */
async function probeStream(url: string): Promise<ApiError | null> {
  const ctrl = new AbortController()
  try {
    const doFetch = await transport()
    const res = await doFetch(url, {
      method: 'GET',
      headers: { Accept: 'text/event-stream' },
      credentials: 'same-origin',
      signal: ctrl.signal,
    })
    if (res.ok) return null
    const err = await toApiError(res)
    return FATAL_STATUS.has(res.status) ? err : null
  } catch {
    return null // network trouble: worth retrying
  } finally {
    ctrl.abort()
  }
}

/**
 * Opens an SSE endpoint under /api/v1. Cookies ride along (same origin).
 *
 * EventSource's built-in retry is replaced by our own: on an error the source is closed, the
 * endpoint is probed once, and then either `onFail` (the server said no, e.g. 503 when log
 * streaming is not configured) or a reconnect after 1 s, 2 s, 4 s … 30 s. The browser's loop
 * would otherwise hit a failing endpoint every few seconds for as long as the page is open.
 */
export function openStream(path: string, query: Query | (() => Query) | undefined, h: StreamHandlers): Stream {
  let es: EventSource | null = null
  let closed = false
  let timer: ReturnType<typeof setTimeout> | undefined
  let attempt = 0
  // A function query is read again on every (re)connect, e.g. to resume logs where they stopped.
  const urlNow = () => API_BASE + withQuery(path, typeof query === 'function' ? query() : query)
  const ctorP: Promise<EventSourceCtor> = MOCK
    ? (mockES ??= import('../mock/server').then((m) => m.MockEventSource as unknown as EventSourceCtor))
    : Promise.resolve(EventSource)

  const connect = (Ctor: EventSourceCtor) => {
    if (closed) return
    const url = urlNow()
    const src = new Ctor(url, { withCredentials: true })
    es = src
    src.onopen = () => {
      attempt = 0
      h.onOpen?.()
    }
    src.onerror = () => {
      src.close()
      if (es === src) es = null
      if (closed) return
      h.onError?.()
      void probeStream(url).then((err) => {
        if (closed) return
        if (err) {
          closed = true
          h.onFail?.(err)
          return
        }
        const delay = Math.min(RETRY_MAX_MS, RETRY_MIN_MS * 2 ** attempt++)
        timer = setTimeout(() => connect(Ctor), delay)
      })
    }
    for (const [name, fn] of Object.entries(h.on)) {
      src.addEventListener(name, (ev) => fn(parse((ev as MessageEvent<string>).data)))
    }
  }
  void ctorP.then(connect)
  return {
    close() {
      closed = true
      clearTimeout(timer)
      es?.close()
    },
  }
}

export interface DeploymentStreamHandlers {
  onStatus?: (s: { status: DeployStatus; error?: string }) => void
  onEvent?: (e: DeployEvent) => void
  onBuildLog?: (chunk: string) => void
  onOpen?: () => void
  onError?: () => void
  onFail?: (err: ApiError) => void
}

/**
 * GET /deployments/{id}/stream (docs/API.md "Deployment stream"):
 * - `status` `{status, error?}` first, then on every transition; we close on a terminal one.
 * - `build_log` `{chunk}`: right after connecting, one chunk with the stored log so far (a
 *   replay from the start), then live chunks. `onOpen` fires on every (re)connect before the
 *   replay, so callers reset their log text there.
 * - `event` a DeployEvent.
 */
export function streamDeployment(org: string, deployment: string, h: DeploymentStreamHandlers): Stream {
  let s: Stream | null = null
  s = openStream(`${o(org)}/deployments/${id(deployment)}/stream`, undefined, {
    onOpen: h.onOpen,
    onError: h.onError,
    onFail: h.onFail,
    on: {
      status: (d) => {
        const v = d as { status?: DeployStatus; error?: string } | null
        if (!v || typeof v.status !== 'string') return
        h.onStatus?.({ status: v.status, error: v.error })
        if (TERMINAL.has(v.status)) s?.close()
      },
      event: (d) => {
        const v = d as DeployEvent | null
        if (v && typeof v.message === 'string') h.onEvent?.(v)
      },
      build_log: (d) => {
        const v = d as { chunk?: unknown } | null
        if (v && typeof v.chunk === 'string') h.onBuildLog?.(v.chunk)
      },
    },
  })
  return s
}

const TERMINAL = new Set<DeployStatus>(['live', 'failed', 'rolled_back', 'superseded', 'cancelled'])

/**
 * GET /services/{id}/logs. `since` is asked on every (re)connect: return the time of the last
 * line already shown (RFC 3339, as the server sent it) so a reconnect does not replay the tail.
 */
export function streamLogs(
  org: string,
  service: string,
  q: { environment: string; tail?: number; instance?: string; since?: () => string | undefined },
  h: { onLine: (l: LogLine) => void; onOpen?: () => void; onError?: () => void; onFail?: (err: ApiError) => void },
): Stream {
  return openStream(
    `${o(org)}/services/${id(service)}/logs`,
    () => ({ environment: q.environment, tail: q.tail ?? 200, follow: 1, instance: q.instance, since: q.since?.() }),
    { onOpen: h.onOpen, onError: h.onError, onFail: h.onFail, on: { log: (d) => h.onLine(d as LogLine) } },
  )
}

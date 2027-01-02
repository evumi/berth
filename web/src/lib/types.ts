// JSON shapes from internal/core/types.go and docs/API.md. Keep field names identical.
import type { PlatformCertState } from './platform-cert'

export type Role = 'owner' | 'eng' | 'qa' | 'viewer' | 'member'
export type StandardRole = 'owner' | 'eng' | 'qa' | 'viewer'
export type ProjectRole = 'admin' | 'eng' | 'qa' | 'viewer'
export type AccessScope = 'all_projects' | 'selected_projects'

export interface ProjectGrant {
  project_id: string
  role: ProjectRole
}

export function normalizeRole(r: Role | string | undefined): StandardRole {
  if (r === 'owner' || r === 'eng' || r === 'qa' || r === 'viewer') return r
  if (r === 'member') return 'eng'
  return 'viewer'
}

export interface User {
  id: string
  email: string
  name: string
  created_at: string
}

export interface Org {
  id: string
  slug: string
  name: string
  created_at: string
  max_services: number
  max_static_sites?: number
  max_memory_mb: number
  max_cpu_milli: number
  max_previews: number
  /** Static site storage quota in MiB (0 = platform default 1024 MiB). */
  max_static_mb?: number
  max_public_ports: number
  max_sandboxes: number
  max_sandbox_cpu_milli: number
  max_sandbox_memory_mb: number
  /** Members (not only owners) may open a terminal into running containers. Viewers never can. */
  terminal_for_members: boolean
}

export type QuotaLimits = Pick<
  Org,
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
>

export interface ResourceAmounts {
  cpu_milli: number
  memory_mb: number
}

export interface NullableResources {
  cpu_milli: number | null
  memory_mb: number | null
}

export interface ClusterCapacity {
  hardware: ResourceAmounts
  reserved: ResourceAmounts
  allocatable: ResourceAmounts
  eligible_nodes: number
  unknown_nodes: number
  /** In-service workers' allocatable capacity, connected or not: the inherited team budget. Absent on older panels. */
  planning?: ResourceAmounts
  planning_nodes?: number
  /** Measured memory of the eligible workers; null when one has not reported, or for a team member who is no platform admin. */
  memory_used_mb?: number | null
  memory_free_mb?: number | null
  reserve_percent: number
}

export interface OrgQuota {
  cpu_accounting: 'requests' | 'limits'
  limits: QuotaLimits
  defaults: QuotaLimits
  usage: ResourceAmounts & {
    services: number
    static_sites?: number
    previews: number
    cpu_request_milli: number
    /** Absent on panels that count memory limits. */
    memory_request_mb?: number
    static_bytes?: number
    public_ports?: number
    sandboxes?: number
    sandbox_cpu_milli?: number
    sandbox_memory_mb?: number
  }
  capacity: ClusterCapacity & { at: string }
  /** What the team's running instances use now; partial while reported < instances. */
  memory_use?: { used_mb: number; instances: number; reported: number }
}

export interface NodeResources {
  cpu_limit_milli: number | null
  id: string
  name: string
  status: NodeStatus
  worker: boolean
  ingress: boolean
  schedulable: boolean
  reason: '' | 'offline' | 'pending' | 'not_worker' | 'excluded' | 'unknown_capacity'
  hardware: NullableResources
  reserved: NullableResources
  allocatable: NullableResources
  allocated: NullableResources
  available: NullableResources
  last_seen: string | null
  capacity_reported_at: string | null
  /** Data disk in MiB from the last heartbeat; null when not reported (offline node, older agent, older panel). */
  disk_total_mb?: number | null
  disk_free_mb?: number | null
  memory_used_mb?: number | null
  memory_free_mb?: number | null
}

export interface NodeResourceList {
  at: string
  summary: ClusterCapacity & { allocated: NullableResources; available: NullableResources; cpu_limit_milli: number | null }
  items: NodeResources[]
  next: string
}

export interface OrgMembership {
  org: Org
  role: Role
  access_scope?: AccessScope
  project_roles?: Record<string, ProjectRole>
  feature_flags?: string[]
}

export interface Me {
  user: User
  orgs: OrgMembership[]
  platform_admin: boolean
  /** Platform OpenTelemetry plugin enabled state (visible to all signed-in org members). */
  otel_plugin_enabled?: boolean
  /** Platform base domain for generated hostnames; empty means `<…>.<public_ip>.sslip.io`. */
  base_domain: string
  public_ip: string
  /** Single-VM public demo mode flags (present when berth-panel runs with --demo-mode). */
  demo_mode?: boolean
  demo_user?: boolean
  demo_org_id?: string
  demo_ttl_seconds?: number
}

export interface Member {
  user: User
  role: Role
  access_scope?: AccessScope
  project_grants?: ProjectGrant[]
}

export interface ProjectMember {
  user: User
  role: ProjectRole
  org_role: Role
  access_scope: AccessScope
  effective_role: ProjectRole | Role
  created_by?: string
  updated_at?: string
}

export interface ChatIdentity {
  id: string
  user_id?: string
  provider: 'telegram' | 'slack' | 'feishu'
  workspace_id?: string
  external_user_id: string
  display_name?: string
  created_at: string
}

export interface ChatIdentityPairing {
  provider: 'telegram' | 'slack' | 'feishu'
  code: string
  expires_at: string
}

export interface Project {
  id: string
  org_id: string
  slug: string
  name: string
  created_at: string
  previews_enabled: boolean
  preview_idle_hours: number
  /** Production variable keys copied into each new preview (values never leave the server). */
  preview_copy_keys?: string[]
  /** Deployment protection: protected environments need a Berth login of an org member (or a share link). */
  protection?: ProjectProtection
  /** The floating preview toolbar injected into HTML pages. */
  toolbar?: ProjectToolbar
  /** Demo mode: read-only showcase project exempt from automatic TTL cleanup. */
  demo_protected?: boolean
}

export interface ProjectProtection {
  previews: boolean
  production: boolean
  /** Pass the signed-in user's email to the app as X-Berth-User. */
  forward_user: boolean
}

export interface ProjectToolbar {
  previews: boolean
  production: boolean
}

/** A link that opens a protected environment without a Berth account, until it expires. */
export interface ShareLink {
  id: string
  org_id: string
  environment_id: string
  host: string
  created_by: string
  created_by_email: string
  created_at: string
  expires_at: string
  revoked_at?: string | null
}

export type EnvKind = 'production' | 'preview'
export type EnvStatus = 'active' | 'sleeping' | 'pending_approval' | 'archiving' | 'archived' | 'deleted'

export interface Environment {
  dns_code?: string
  capability_scope?: boolean
  id: string
  org_id: string
  project_id: string
  kind: EnvKind
  name: string
  status: EnvStatus
  pr_number?: number
  branch?: string
  head_sha?: string
  from_fork?: boolean
  last_active?: string
  created_at: string
  /** Previews: https:// + the first generated hostname (GET /projects/{p}/environments). */
  url?: string
}

export type SourceType = 'static' | 'git' | 'image' | 'compose' | 'database' | 'worker'
export type Strategy = 'bluegreen' | 'rolling' | 'canary' | 'recreate'

export interface Source {
  type: SourceType
  repo_url?: string
  branch?: string
  subdir?: string
  dockerfile_path?: string
  github_repo_id?: number
  /** GitLab / Gitea: the org's Git connection and the repository's id on that instance. */
  git_connection_id?: string
  git_repo_id?: number
  image?: string
  registry_credential_id?: string
  database_kind?: string
  database_version?: string
  database_pool_mode?: 'transaction' | 'session'
  /** image is the user's own image built on database_version's official one. */
  database_custom_image?: boolean
  compose_file?: string
  compose_service?: string
}

/** What the service serves (docs/API.md "kind"). Not a Worker (source.type worker). */
export type ServiceKind = 'http' | 'grpc' | 'background' | 'static'

export type StaticStorageBackend = 'local' | 'internal_s3' | 'external_s3'

export interface StaticRedirect {
  from: string
  to: string
  status?: number
  force?: boolean
}

export interface StaticHeader {
  path: string
  headers: Record<string, string>
}

export type ArtifactKind = 'site' | 'doc' | 'slides' | 'data' | 'diagram' | 'gallery'

export interface StaticProxyRoute {
  prefix: string
  service_id: string
  strip_prefix?: boolean
}

export interface ArtifactDiffFile {
  path: string
  before_size?: number
  after_size?: number
  before_sha256?: string
  after_sha256?: string
  text: boolean
}

export type ArtifactDiff = Record<'added' | 'removed' | 'modified' | 'unchanged', ArtifactDiffFile[]>
export type ArtifactPublish = Deployment & { deployment_id: string; url?: string; unchanged?: boolean }

export interface ArtifactTraffic {
  requests: number
  visitors: number
  bytes: number
  status_2xx: number
  status_4xx: number
  status_5xx: number
  sparkline: number[]
}

export interface ArtifactItem extends ServiceWithStatus {
  traffic: ArtifactTraffic
  evumi: { tracked: boolean; bound: boolean; collecting: boolean }
}

export interface ArtifactList {
  items: ArtifactItem[]
  evumi_available: boolean
}

export interface StaticConfig {
  auto_evumi?: boolean | null
  artifact_kind?: ArtifactKind | ''
  title?: string
  description?: string
  tags?: string[]
  proxy_routes?: StaticProxyRoute[]
  state_enabled?: boolean
  state_public_write?: boolean
  /** Relative publish dir; empty string or omitted defers to berth.json or defaults to 'dist'. */
  output_dir?: string
  build_command?: string[]
  spa_fallback: boolean
  clean_urls: boolean
  not_found_page: string
  directory_listing?: boolean
  auto_viewer?: boolean
  expires_at?: string | null
  redirects?: StaticRedirect[]
  headers?: StaticHeader[]
  /** Optional per-service override: '' inherits org/platform default. */
  storage_backend?: StaticStorageBackend | ''
  /** internal_s3 bucket name inside the service's project (defaults to 'static-sites'). */
  storage_bucket?: string
  /** Request-only flag: auto-enable project VaultS3 & create/bind bucket on save. */
  auto_enable_storage?: boolean
}

export interface StaticManifest {
  deployment_id: string
  sha256: string
  size_bytes: number
  file_count: number
  raw_bytes: number
  backend: StaticStorageBackend
  files: {
    path: string
    content_type: string
    size: number
    br_size?: number
    gz_size?: number
    sha256: string
    etag: string
    immutable?: boolean
  }[]
  redirects?: StaticRedirect[]
  headers?: StaticHeader[]
}

export interface StaticStoragePrepareResult {
  storage_status?: string
  storage_enabled?: boolean
  bucket?: string
  bucket_bound?: boolean
  auto_enabled?: boolean
  bucket_created?: boolean
  storage_error?: string
}

export interface StaticStorageConfigView {
  backend: StaticStorageBackend
  org_id?: string
  project_id?: string
  bucket?: string
  endpoint?: string
  region?: string
  prefix?: string
  access_key?: string
  secret_last4?: string
  has_secret?: boolean
  retain_count: number
  updated_by?: string
  updated_at?: string
  overridden?: boolean
  inherited?: boolean
  prepare?: StaticStoragePrepareResult
}

export interface StaticStorageConfigInput {
  backend: StaticStorageBackend
  org_id?: string
  project_id?: string
  bucket?: string
  endpoint?: string
  region?: string
  prefix?: string
  access_key?: string
  secret_key?: string
  retain_count?: number
  auto_enable_storage?: boolean
}

export interface HealthCheck {
  path?: string
  /** grpc: the grpc.health.v1 service name ("" checks the whole server). */
  grpc_service?: string
  /** background: liveness argv Docker runs in the container (exec form, no shell). */
  command?: string[]
  interval_seconds: number
  timeout_seconds: number
  healthy_threshold: number
  start_timeout_seconds: number
}

export type MemoryPriority = 'low' | 'normal' | 'high'

export interface Resources {
  cpu_milli: number
  cpu_request_milli?: number
  memory_mb: number
  /** 0 or absent: the whole limit. */
  memory_request_mb?: number
  memory_priority?: MemoryPriority | ''
}

export interface Volume {
  name: string
  mount_path: string
  /** Database volumes: size threshold in GB, compared with usage, never enforced. */
  size_gb?: number
  /** Id of the sibling service that owns this volume; this entry mounts the owner's volume `name`. */
  from_service?: string
}

/** Volumes the service owns; shared entries belong to the owner, so deleting or backing up this service leaves them alone. */
export function ownVolumes(svc: { volumes?: Volume[] }): Volume[] {
  return (svc.volumes ?? []).filter((v) => !v.from_service)
}

/** Display name of the service that owns a shared volume entry; the id when it is not in the list. */
export function sharedVolumeOwnerName(v: Volume, services: readonly { id: string; name: string }[]): string | undefined {
  if (!v.from_service) return undefined
  return services.find((s) => s.id === v.from_service)?.name ?? v.from_service
}

export interface Build {
  executor: 'berth' | 'github_actions'
  actions?: {
    trigger: 'dispatch' | 'external'
    workflow: string
    runs_on: { labels?: string[]; group?: string }
    image_repository: string
    registry_credential_id?: string
    timeout_minutes: number
    allow_fork_on_self_hosted?: boolean
  }
}
export interface RegistryCredential {
  id: string; org_id: string; name: string; server: string; username: string
  password_last4: string; created_at: string; updated_at: string; created_by?: string
}
export interface RegistryCredentialInput { name: string; server: string; username: string; password?: string }
/** POST /orgs/{org}/registry/check: whether an image pulls anonymously and whether the org has a credential for its host. */
export interface RegistryCheck {
  host: string
  /** true: pulls without credentials; false: the registry asked for them; 'unknown': could not tell (see reason). */
  public: boolean | 'unknown'
  has_credential: boolean
  reason?: 'blocked_address' | 'unreachable' | 'timeout' | 'not_found' | 'unsupported'
}
export interface AnalyticsProvider {
  id: string; kind: 'managed' | 'external'; name: string; app_url: string
  status: 'active' | 'unverified' | 'deregistered' | 'unreachable'
  last_seen_at?: string
}
export interface AnalyticsConnection {
  id: string; provider_id: string; provider_name: string; team_name: string; site_count: number
  status: 'active' | 'reauth_required' | 'revoked'; granted_by: string; created_at?: string
}
export interface BuildIntegration {
  actions_write: boolean
  deployments_write: boolean
  workflow_exists: boolean
  default_branch: string
  installation_url: string
  workflow_run: boolean | null
  reusable_workflows: string[]
  workflow_parse_error: string
  enabled: boolean
  trusted: boolean
  build_secret_keys: string[]
}
export interface ProductionState {
  mode: 'auto' | 'manual'; branch: string; head?: { sha: string }; live_sha?: string; pending_sha?: string
}
export interface RemoteBuild {
  id: string; status: string; workflow: string; source_sha: string; built_sha?: string
  run_id?: number; run_attempt?: number; run_url?: string; runner_environment?: string
  image_repository: string; image_digest?: string; error?: string
}

export type OTelMode = 'auto' | 'on' | 'off'
export type OTelSignal = 'traces' | 'metrics' | 'logs'
export type OTelProtocol = 'http/protobuf' | 'grpc'

export interface ServiceOTel {
  mode: OTelMode
  service_name?: string
  protocol?: OTelProtocol
  traces_sampler_ratio?: number
  slow_threshold_ms?: number
  store_normal_ratio?: number
  signals?: OTelSignal[]
  include_previews?: boolean
  edge_tracing?: boolean
  browser_rum?: boolean
  browser_allowed_origins?: string[]
  sampling_script?: string
  alert_script?: string
  error_group_script?: string
}

export interface Service {
  build?: Build
  production_deploy?: 'auto' | 'manual'
  owner_service_id?: string
  id: string
  org_id: string
  project_id: string
  slug: string
  name: string
  source: Source
  /** Absent from an older panel: http. */
  kind?: ServiceKind
  port: number
  public: boolean
  replicas: number
  strategy: Strategy
  canary_percent?: number
  health: HealthCheck
  resources: Resources
  drain_seconds: number
  stop_grace_seconds: number
  command?: string[]
  /** Container run-as user (`uid[:gid]` or `name[:group]`); empty runs the image's USER. */
  user?: string
  /** Replaces the image’s entrypoint; the start command is then its arguments. Empty: the image’s. */
  entrypoint?: string[]
  stateful: boolean
  volumes?: Volume[]
  /** Two copies may mount the volumes at once during a deploy (zero downtime). Never for databases. */
  volume_overlap?: boolean
  /** Embedded DuckDB database the service opens (one writer: stateful, 1 replica). */
  duckdb?: DuckDB | null
  /** Static site settings (kind === 'static'). */
  static?: StaticConfig | null
  /** Every instance gets its own address, set in BERTH_INSTANCE_HOST (lease writers reach peers). */
  instance_addressing?: boolean
  /** Set when an integration manages the service ("evumi"). */
  integration?: 'evumi'
  /** The project's D2 database (libSQL): it can run a primary plus replicas. */
  d2?: boolean
  /** Ordered allow-list of node regions (first preferred); [] is Auto. Responses always carry it. */
  deployment_regions: string[]
  /** Absent: a fixed replica count. Set: `replicas` is the count the autoscaler chose. */
  autoscale?: Autoscale | null
  /** Stateless public HTTP idle scale-to-zero configuration. */
  scale_to_zero?: ScaleToZero | null
  /** True while production containers are scaled to zero by Scale-to-Zero. */
  sleeping?: boolean
  sleeping_at?: string
  last_active_at?: string
  /** A member stopped the service everywhere; nothing deploys or starts it until it is resumed. */
  paused?: boolean
  paused_at?: string
  /** Service-level OpenTelemetry configuration; null resets to default auto mode. */
  otel?: ServiceOTel | null
  created_at: string
}

export interface ScaleToZero {
  enabled: boolean
  idle_minutes?: number
  wake_timeout_seconds?: number
}

/** Result of waking a sleeping Scale-to-Zero service (POST /services/{service}/wake). */
export interface ServiceWakeResult {
  service: Service
  deployment?: Deployment
}

/** What a pause stopped (POST /services/{service}/pause). */
export interface ServicePauseResult {
  service: Service
  containers_stopped: number
  containers_queued: number
  deployments_cancelled: number
}

/** The service and the deployments queued to start it again (POST /services/{service}/resume). */
export interface ServiceResumeResult {
  service: Service
  deployments: Deployment[]
  /** Environments whose restart could not be queued: resumed, but still stopped there. */
  not_started: { environment_id: string; name: string }[]
}

/** Automatic replica scaling (docs: autoscaling). At least one target is set. */
export interface Autoscale {
  min: number
  max: number
  cpu_percent?: number
  memory_percent?: number
  qps_per_replica?: number
  p95_latency_ms?: number
  in_flight_per_replica?: number
}

export interface ReplicaPoint {
  at: string
  replicas: number
}

/** One change of a service's replica count, by a member or the autoscaler. */
export interface ScaleEvent {
  id: string
  service_id: string
  environment_id: string
  deployment_id?: string
  from: number
  to: number
  /** A user id, or "autoscale". */
  actor: string
  reason: string
  /** The autoscaler wanted `to` but could not; `reason` says why. */
  blocked?: boolean
  at: string
}

// ---------- Deployment regions (API.md "Deployment regions") ----------

/** GET /orgs/{org}/regions: a node region and how many schedulable workers it has now. */
export interface RegionOption {
  region: string
  workers: number
  available: boolean
  /** Distinct container engines of the region's nodes ("docker", "podman"); absent on panels that do not report them. */
  engines?: string[]
}

export type PlacementRequirement = 'none' | 'redeploy' | 'replication' | 'data_migration_required'
export type PlacementConflictKind = 'volume' | 'external_access' | 'database_members'

/** Why a region list would leave node-local data outside it (409 `data_migration_required`). */
export interface PlacementConflict {
  environment_id: string
  environment_name: string
  kind: PlacementConflictKind | (string & {})
  node_name: string
  region: string
  message: string
}

export type PlacementWarningCode = 'replicas_below_regions' | 'volume_single_region' | 'region_unschedulable' | 'replication_member_limit'

export interface PlacementWarning {
  code: PlacementWarningCode | (string & {})
  message: string
}

export interface PlacementRegion {
  /** '' for a node without a region. */
  region: string
  selected: boolean
  available: boolean
  /** Starting, healthy and draining instances (members and proxies included). */
  instances: number
  /** The region has schedulable workers, none of the live image's architecture (plan.image_arch). */
  arch_mismatch?: boolean
}

export interface PlacementInstance {
  id: string
  state: string
  node_name: string
  region: string
  in_selection: boolean
  /** Database members and proxies only. */
  member?: number
  role?: 'primary' | 'replica' | 'proxy' | (string & {})
}

/** A move of the panel itself to another node (platform admins). Zero times are unset. */
export interface PanelMove {
  id: string
  target_node_id: string
  target_node_name: string
  grpc_endpoint: string
  http_backend: string
  phase: 'prepared' | 'switching' | 'promoted'
  created_at: string
  switched_at: string
  promoted_at: string
  /** The Headscale container this move takes along to the destination; absent: Headscale is not moved. */
  headscale?: string
}

/** The destination's side of taking Headscale along: image (loading its image), ready, installing, running, failed. */
export interface PanelMoveHeadscale {
  state: string
  error?: string
}

export interface PanelMoveNode {
  id: string
  name: string
  connected: boolean
  knows_new_panel: boolean
  endpoints_supported: boolean
  epoch_supported: boolean
}

/** How far the copy of the panel's image registry is. Stage prep: before the switch; final: what was built until it. */
export interface PanelMoveRegistry {
  state: 'copying' | 'done' | 'failed'
  error?: string
  stage?: 'prep' | 'final'
  repositories: number
  tags: number
  blobs_copied: number
  bytes_copied: number
  tags_skipped: number
  /** Images the old registry could not serve whole ("repo:tag: why"): left behind, the copy went on. At most 50 are named. */
  images_left_behind?: string[]
  images_left_behind_count?: number
}

export interface PanelMoveStatus {
  move: PanelMove | null
  role?: 'source' | 'destination'
  nodes: PanelMoveNode[]
  standby?: string
  /** How far the destination node's own work is: config, standby, waiting, restore, active, failed. */
  target_step?: string
  target_error?: string
  /** The copy of the panel's image registry to the destination, as the destination reports it. */
  registry?: PanelMoveRegistry
  /** Headscale on the destination, when the move takes it along. */
  headscale?: PanelMoveHeadscale
  /** Set while a switch that did not happen left Headscale stopped on this machine and the panel is starting it again: the mesh has no control plane. */
  headscale_down?: string
  blockers: string[]
  warnings: string[]
}

/** One move of a service with volumes to another node (platform admins). Zero times ("0001-…") are unset. */
export interface ServiceMigration {
  id: string
  service_id: string
  environment_id: string
  from_node_id: string
  to_node_id: string
  state: 'moving' | 'done' | 'failed'
  phase: '' | 'stopping' | 'copying' | 'switched'
  reason: string
  volumes: string[]
  /** Bytes of the volumes' archives that reached the destination so far. No total is known before the copy ends. */
  copied_bytes?: number
  /** The service ran nothing when the move began (a sleeping preview): the move starts nothing. */
  dormant?: boolean
  /** The admin who asked for the move; '' when taking the source node offline made it. */
  created_by?: string
  created_at: string
  finished_at: string
  source_cleanup_at: string
  source_removed_at: string
}

export interface MigrationNode {
  id: string
  name: string
  region: string
  current: boolean
  eligible: boolean
  /** Why an otherwise usable worker is not eligible: 'arch_mismatch' (arch differs from the view's image_arch). */
  reason?: '' | 'arch_mismatch' | string
  /** The node's architecture (amd64, arm64); '' when its agent does not report one. */
  arch?: string
  /** Hostnames that would be served across regions once the service runs on this node, and the ingress nodes to point them to. */
  dns_cross_region?: string[]
  dns_recommended?: string[]
}

export interface ServiceMigrationsView {
  environment_id: string
  has_volumes: boolean
  volume_node_id: string
  /** Architecture of the image a move starts on the destination; '' when unknown. */
  image_arch?: string
  nodes: MigrationNode[]
  migrations: ServiceMigration[]
  retention_hours: number
}

export interface PlacementPlan {
  environment_id: string
  mode: 'auto' | 'selected'
  deployment_regions: string[]
  replicas: number
  /** Over all environments of the service. */
  requirement: PlacementRequirement
  /** Architecture of the environment's live image; '' when unknown. */
  image_arch?: string
  regions: PlacementRegion[]
  instances: PlacementInstance[]
  volume: { node_name: string; region: string; in_selection: boolean; /** Engine of the volume node; absent on panels that do not report it. */ container_engine?: string } | null
  conflicts: PlacementConflict[]
  warnings: PlacementWarning[]
  /** Hostnames whose DNS points to ingress nodes in another region than the service (warning dns_cross_region). */
  dns?: { host: string; points_to: string[]; recommended: string[] }[]
}

export type DuckDBStorage = 'local' | 'r2'

export interface DuckDBR2 {
  bucket: string
  /** Host[:port] without a scheme, e.g. ACCOUNT_ID.r2.cloudflarestorage.com. */
  endpoint: string
  region: string
  /** Each environment writes below `<prefix>/production` or `<prefix>/preview-<id>`. */
  prefix: string
}

export type DuckDBWriter = 'handoff-v1' | 'lease-v1'

/** Mount path, storage, bucket, endpoint and prefix are fixed once the service has deployed. */
export interface DuckDB {
  /** Writer protocol the image declares in its dev.berth.duckdb.writer label: close-before-open
   * on a volume (handoff-v1) or a writer lease with DuckDB in object storage (lease-v1, several
   * replicas). Absent: one writer at a time, deploys stop the old copy first. */
  writer?: DuckDBWriter
  mount_path: string
  storage: DuckDBStorage
  r2?: DuckDBR2
}

export interface IngressOutage {
  node_id: string
  node_name: string
  region: string
  host: string
  since: string
  /** Absent: the ingress still has no backend. */
  until?: string
  /** 503 pages answered. */
  responses: number
  backends: number
  reason: 'connect' | 'timeout' | 'status' | (string & {})
}

/** Per-environment summary on GET /projects/{p}/services (`environments[]`). */
export interface ServiceEnvStatus {
  environment_id: string
  /** Stable internal DNS name of this service in this deployment environment. */
  internal_hostname?: string
  name: string
  kind: EnvKind
  /** Latest deployment's status; absent when the service was never deployed there. */
  status?: DeployStatus
  /** The latest deployment is queued and held until someone approves it. */
  awaiting_approval?: boolean
  deployment_id?: string
  live_deployment_id?: string
  static_file_count?: number
  static_bundle_size?: number
  /** Current availability, independent of the last deployment outcome. */
  runtime_status?: 'unhealthy' | 'degraded'
  /** Present when the latest deployment failed; says nothing about whether the service is up. */
  last_failure?: { deployment_id: string; at: string; reason?: string }
  /** Ingress nodes that answered 503 for this environment although its containers are healthy. */
  ingress_outages?: IngressOutage[]
  /** When the latest deployment finished (or was created, while it runs). */
  updated_at?: string
  /** https URL: first custom domain, else the generated hostname. */
  url?: string
  /** Healthy instances of the live deployment; of a clustered database, its healthy members. */
  instances: number
}

export interface ServiceWithStatus extends Service {
  environments: ServiceEnvStatus[]
}

export type CreateServiceInput = Partial<
  Pick<
    Service,
    | 'build'
    | 'production_deploy'
    | 'name'
    | 'source'
    | 'kind'
    | 'port'
    | 'public'
    | 'replicas'
    | 'strategy'
    | 'canary_percent'
    | 'resources'
    | 'command'
    | 'user'
    | 'entrypoint'
    | 'volumes'
    | 'stateful'
    | 'volume_overlap'
    | 'duckdb'
    | 'static'
    | 'instance_addressing'
    | 'deployment_regions'
    | 'otel'
  >
> & {
  /** An object replaces the setting; null turns automatic scaling off. */
  autoscale?: Autoscale | null
  /** Stateless public HTTP idle scale-to-zero policy; null clears it. */
  scale_to_zero?: ScaleToZero | null
  name: string
  source: Source
  health?: Partial<HealthCheck>
  /** PATCH only: moving DuckDB to lease-v1 in object storage; the data is already in the bucket. */
  confirm_migrated?: boolean
}

export type DeployStatus =
  | 'dispatching'
  | 'waiting_runner'
  | 'artifact_ready'
  | 'queued'
  | 'building'
  | 'staging'
  | 'starting'
  | 'healthy'
  | 'switching'
  | 'live'
  | 'failed'
  | 'rolled_back'
  | 'superseded'
  | 'cancelled'

export const TERMINAL_STATUSES: readonly DeployStatus[] = [
  'live',
  'failed',
  'rolled_back',
  'superseded',
  'cancelled',
]

export const PIPELINE: readonly DeployStatus[] = [
  'queued',
  'building',
  'starting',
  'healthy',
  'switching',
  'live',
]

export function isTerminal(s: DeployStatus): boolean {
  return TERMINAL_STATUSES.includes(s)
}

export interface Deployment {
  id: string
  org_id: string
  project_id: string
  service_id: string
  environment_id: string
  status: DeployStatus
  trigger: 'manual' | 'push' | 'pr' | 'rollback' | 'config' | 'scale' | 'resume' | string
  /** Waiting for approvals (status stays `queued`). */
  awaiting_approval?: boolean
  awaiting_since?: string
  /** An owner released past the freeze or the approvals, with this reason. */
  override_reason?: string
  commit_sha?: string
  commit_message?: string
  image?: string
  rollback_of?: string
  error?: string
  created_by?: string
  created_at: string
  started_at?: string
  finished_at?: string
  /** Log retention deleted the build log and timeline; the row (and rollback) stay. */
  logs_pruned?: boolean
  /** Static site bundle metadata (kind === 'static'). */
  static_bundle_id?: string
  static_bundle_sha256?: string
  static_bundle_size?: number
  static_file_count?: number
  static_storage_backend?: StaticStorageBackend
}

// A snapshot can be published directly even when the service also has a Git source.
export function isDirectStatic(dep: Pick<Deployment, 'trigger' | 'rollback_of'>): boolean {
  return !!dep.rollback_of || ['static_upload', 'upload', 'mcp', 'cli', 'fork', 'sandbox', 'rollback'].includes(dep.trigger)
}

export interface DeployEvent {
  deployment_id: string
  at: string
  status?: DeployStatus
  message: string
}

export type InstanceState = 'starting' | 'healthy' | 'draining' | 'stopped' | 'failed'

export interface Instance {
  id: string
  org_id: string
  deployment_id: string
  service_id: string
  environment_id: string
  node_id: string
  container_id: string
  backend_addr: string
  state: InstanceState
  weight: number
  /** Why a healthy-state instance is failing right now (runtime probe, spent restarts, stopped outside Berth); absent when nothing is wrong. */
  health_reason?: string
  created_at: string
}

/** GET /services/{id}/instances: a running instance, for the terminal's instance picker. */
export interface ServiceInstance {
  id: string
  deployment_id: string
  node_id: string
  node_name: string
  node_online: boolean
  state: 'starting' | 'healthy' | 'draining'
  /** False when an instance with a backend has no routing weight (withdrawn from traffic); absent when nothing is routed to it. */
  routed?: boolean
  /** Why a healthy-state instance is failing right now; absent when nothing is wrong. */
  health_reason?: string
  created_at: string
  /** Clustered databases: the member ordinal. Absent for proxies. */
  member?: number
  role?: 'primary' | 'replica' | 'syncing' | 'proxy'
}

/** GET /orgs/{org}/instances/{instance}/diagnostics: the engine's read-only view of a running instance. */
export interface InstanceDiagnostics {
  collected_at: string
  /** The engine's state: running, restarting, exited, ... */
  state: string
  started_at?: string
  finished_at?: string
  restart_count: number
  /** Last exit; present once the container has exited at least once. */
  exit_code?: number
  exit_message?: string
  oom_killed: boolean
  engine_error?: string
  image: string
  image_id?: string
  repo_digests?: string[]
  /** Redacted; `command_omitted` is true when the agent could not load the values to redact. */
  entrypoint?: string[]
  command?: string[]
  command_omitted?: boolean
  /** runsc (gVisor), runc, crun or empty. */
  runtime?: string
  mounts: DiagnosticMount[]
  ports: DiagnosticPort[]
  memory_usage_bytes?: number
  /** 0: no memory limit. */
  memory_limit_bytes: number
  /** 1000 per core. */
  cpu_milli?: number
  process_titles?: string[]
  processes?: string[][]
  notes?: string[]
}

export interface DiagnosticMount {
  target: string
  kind: 'volume' | 'anonymous_volume' | 'tmpfs' | 'bind' | string
  name?: string
  read_only: boolean
  size_bytes?: number
}

export interface DiagnosticPort {
  container_port: number
  protocol: string
  /** 0 or absent: not published. */
  host_port?: number
}

export type DatabaseMemberRole = 'primary' | 'replica' | 'syncing'

/** GET /services/{id}/members: one clustered database member and its live state. */
export interface DatabaseMember {
  ordinal: number
  role: DatabaseMemberRole
  node_id: string
  node_name: string
  node_online: boolean
  instance_id?: string
  live: null | { role: string; ready: boolean; lag: number }
}

export interface DatabaseMembers {
  items: DatabaseMember[]
  lag_unit: 'bytes' | 'seconds' | ''
}

/** One member in a forced-promotion assessment (GET .../database/promotion). */
export interface PromotionMember {
  ordinal: number
  role: 'primary' | 'replica' | 'syncing'
  node_id: string
  node_name: string
  reachable: boolean
  reported_role?: string
  streaming: boolean
  position?: string
  /** Writes another reachable replica has and this one lacks (bytes of WAL or transactions). */
  behind: number
  promotable: boolean
  /** The phrase that promotes this member. */
  confirm?: string
  promotion_pending?: boolean
  note?: string
}

export interface PromotionAssessment {
  kind: 'postgres' | 'mysql'
  unit: 'bytes' | 'transactions'
  primary: number
  primary_node: string
  primary_node_name: string
  offline_since?: string
  grace_seconds: number
  eligible: boolean
  blockers: string[]
  members: PromotionMember[]
}

export interface PromotionOutcome {
  member: number
  from: number
  loss: number
  unit: 'bytes' | 'transactions'
  reseed: number[]
  warnings: string[]
}

export interface DeploymentDetail {
  build?: RemoteBuild | null
  deployment: Deployment
  events: DeployEvent[]
  instances: Instance[]
}

export interface Variable {
  id: string
  key: string
  last4: string
  service_id?: string
  build_time: boolean
  updated_at: string
  updated_by?: string
}

/** A config file a service brings (metadata only; the content never leaves the server). */
export interface ServiceFile {
  id: string
  environment_id: string
  service_id: string
  path: string
  mode: number
  uid: number
  gid: number
  size: number
  updated_at: string
  updated_by?: string
}

export interface ServiceFileInput {
  path: string
  content: string
  mode?: number
  uid?: number
  gid?: number
}

export interface CopyVariablesResult {
  items: Variable[]
  next: string
  copied: number
  missing: string[]
}

export interface VariableInput {
  key: string
  value: string
  service_id?: string
  build_time?: boolean
}

export type CertStatus = 'waiting_dns' | 'pending' | 'issuing' | 'deploying' | 'issued' | 'failed'

export interface Domain {
  storage_endpoint?: boolean
  storage_custom?: boolean
  storage_bucket?: string
  id: string
  org_id: string
  service_id: string
  environment_id: string
  hostname: string
  generated: boolean
  certificate?: { scope?: 'platform'|'project'; id: string; issuer: string; names: string[]; not_before: string; not_after: string; updated_at: string; wildcard: boolean }
  cert_status: CertStatus
  cert_error?: string
  retry_at?: string
  /** DNS and certificate status folded for display. Absent on storage endpoint domains. */
  state?: DomainState
  /** Custom domains only; absent until the first check on domains made before the field. */
  dns?: DomainDNS
  /** Custom domains only; absent when the API does not manage DNS records. */
  dns_auto?: DomainDNSAuto
  /** Generated domains under the base domain only: where the hostname resolves. */
  routing?: GeneratedRouting
  created_at: string
}

export interface GeneratedRouting {
  /** nearest: its own records list the ingress nodes near the service; wildcard: every ingress node. */
  mode: 'nearest' | 'wildcard'
  addresses?: string[]
  /** Resolves to ingress nodes in another region than every instance (served over the mesh). */
  cross_region: boolean
  remote_ingress?: string[]
  placement_dns: boolean
}

export type DomainState = 'verifying' | 'pending_dns' | 'invalid_configuration' | 'issuing_certificate' | 'certificate_active' | 'error'

export interface CheckHint {
  level: 'warn' | 'info'
  code: string
  message: string
}

export interface LogLine {
  instance_id: string
  at: string
  stderr: boolean
  line: string
}

export interface MetricPoint {
  at: string
  cpu_milli: number
  memory_mb: number
  net_rx_bytes: number
  net_tx_bytes: number
}

export interface HTTPMetricPoint {
  at: string
  requests: number
  qps: number
  peak_qps?: number
  statuses: Record<string, number>
}

export interface HTTPMetrics {
  points: HTTPMetricPoint[]
  last_sample: string | null
  stale: boolean
  resolution_seconds: number
  tier?: 'hot' | 'warm'
}

export type EdgeTrafficRange = 'today' | '24h' | '7d' | '30d' | '90d' | '180d' | '1y' | '3y'

export interface EdgeRedirect {
  id: string
  org_id: string
  service_id: string
  source_path: string
  target_url: string
  status_code: number
  created_by?: string
  created_at: string
  updated_at: string
}

export interface EdgeTrafficCount {
  key: string
  count: number
}

export interface EdgeTrafficAsset {
  path: string
  requests: number
  bytes: number
}

export interface EdgeTrafficSummary {
  requests: number
  pages: number
  visitors: number
  bytes: number
  errors: number
  error_rate: number
  status_2xx: number
  status_3xx: number
  status_4xx: number
  status_5xx: number
  api_requests: number
  bot_requests: number
  monitor_requests: number
  prefetch_requests: number
  asset_requests: number
  asset_bytes: number
  probe_requests: number
}

export interface EdgeTrafficPoint {
  at: string
  requests: number
  pages: number
  errors: number
  bytes: number
  status_2xx: number
  status_3xx: number
  status_4xx: number
  status_5xx: number
}

export interface EdgeTrafficBrokenLink {
  path: string
  count: number
  redirect?: EdgeRedirect
}

export interface EdgeTrafficReport {
  range: EdgeTrafficRange
  bucket_seconds: number
  from: string
  to: string
  ingress_nodes: number
  summary: EdgeTrafficSummary
  series: EdgeTrafficPoint[]
  top_pages: EdgeTrafficCount[]
  top_pages_other: number
  broken_links: EdgeTrafficBrokenLink[]
  broken_links_other: number
  top_referrers: EdgeTrafficCount[]
  top_referrers_other: number
  status_codes: EdgeTrafficCount[]
  status_codes_other: number
  top_assets: EdgeTrafficAsset[]
  top_assets_other_requests: number
  top_assets_other_bytes: number
  top_probes: EdgeTrafficCount[]
  top_probes_other: number
  redirects: EdgeRedirect[]
}

export interface InstanceMetrics {
  instance_id: string
  points: MetricPoint[]
}

export interface ServiceMetricRollupPoint {
  at: string
  cpu_milli_avg: number
  cpu_milli_max: number
  memory_mb_avg: number
  memory_mb_max: number
  net_rx_bytes: number
  net_tx_bytes: number
  replicas_avg: number
  replicas_max: number
  sample_count: number
}

export interface ServiceMetricsResponse {
  items: InstanceMetrics[]
  next?: string
  replicas?: ReplicaPoint[]
  scale_events?: ScaleEvent[]
  series?: ServiceMetricRollupPoint[]
  resolution_seconds?: number
  tier?: 'hot' | 'warm'
}

export type NodeStatus = 'online' | 'offline' | 'pending'

/** One time a node's control connection to the panel ended (GET /nodes `connectivity.recent`). */
export interface NodeDrop {
  left_at: string
  /** Absent while the node is still away. */
  back_at?: string
  away_seconds: number
  /** E.g. "DeadlineExceeded: missed heartbeats". */
  reason: string
  path: 'mesh' | 'public' | ''
  /** An orderly close (agent restart or update), not a link drop. */
  clean: boolean
}

export interface NodeConnectivity {
  window_seconds: number
  /** Unclean disconnects inside the window. */
  drops: number
  /** RFC3339; only while the node is away now. */
  away_since?: string
  /** Newest first, at most 20, last 7 days. */
  recent: NodeDrop[]
}

export interface BerthNode {
  /** Control connection history; older panels omit it. */
  connectivity?: NodeConnectivity
  ingress_phase?: string
  ingress_error?: string
  region?: string
  id: string
  name: string
  status: NodeStatus
  ingress: boolean
  worker: boolean
  backend_ip: string
  /** What the agent reported (its --public-ip, a public interface address or cloud metadata). */
  public_ip?: string
  /** Admin override shown to users instead of public_ip ("" = none). */
  public_address?: string
  /** CPU architecture the agent reports ("amd64", "arm64"); "" when unknown. */
  arch: string
  /** Preferred for image builds; a builder may have worker=false. */
  builder: boolean
  /** No new work is placed here; services whose volumes or external port are here still land here. */
  cordoned: boolean
  /** Eligible for ephemeral GitHub Actions runners (gVisor sandbox by default). */
  runner?: boolean
  /** Dedicated CI-only static host (worker=false, ingress=false) allowing full-Docker CI workloads. */
  dedicated_ci?: boolean
  /** Cloud-provisioned temporary node; stateful services never land here. */
  ephemeral?: boolean
  /** Owning cloud machine_instances.id when cloud-provisioned. */
  machine_id?: string
  /** Cost-first scheduling priority (0 = free/static preferred; higher = elastic cloud). */
  cost_tier?: number
  mesh_relayed: boolean
  runsc: boolean
  sandboxes?: boolean
  sandbox_egress_isolation?: boolean
  version: string
  /** The container engine the agent drives ("docker", "podman") and its version ("" when unknown). */
  container_engine: string
  engine_version: string
  /** The node's Tailscale client; "" when it has none or its agent does not report it (older panels omit it). */
  tailscale_version?: string
  cpu_milli: number
  memory_mb: number
  /** Sentences for the operator (relayed mesh, isolation not enforced, no gVisor); always an array. */
  warnings?: string[]
  capacity_reported_at?: string
  last_seen: string
  created_at: string
  /** The newest minute of memory by owner; null when the node reported nothing in the last 5 minutes. */
  memory?: NodeMemory | null
  /** Host CPU and data-disk use from the last heartbeat; null when not connected (older panels omit it). */
  usage?: NodeUsage | null
  /** "moving" while services are moved off, "offline" once out of service, "failed" when a move could not finish. */
  offline_state?: OfflineState | ''
  offline_error?: string
  offline_at?: string
  offline_report?: OfflineReport | null
  /** The live control stream as the panel sees it; null when the node is not connected (older panels omit it). */
  control?: NodeControl | null
  /** The ingress node's edge response cache as of its last heartbeat (docs/EDGE-CACHE.md); null when none. */
  edge_cache?: EdgeCacheStatus | null
  /** The node's object storage gateway as of its last heartbeat, added up over its environments; null when none. */
  s3_gateway?: NodeS3Gateway | null
}

export interface NodeS3Gateway {
  /** Client connections open now. */
  connections: number
  environments: number
  /** Dials to storage members that failed since the agent started. */
  dial_failures: number
  /** Members the node's probes currently see down. */
  members_down: number
}

/** EdgeStatus.cache as GET /nodes carries it. */
export interface EdgeCacheStatus {
  enabled: boolean
  hits: number
  misses: number
  stale: number
  revalidated: number
  bypass: number
  memory_bytes: number
  disk_bytes: number
  entries: number
  evictions: number
  hosts: { host: string; hits: number; misses: number }[]
}

/** Which path a node's control stream (agent → panel gRPC) uses, derived from the live peer address. */
export interface NodeControl {
  path: 'mesh' | 'public'
  /** The agent's address as the panel saw it. */
  remote_addr: string
  /** The panel address the agent dialed (empty for older agents). */
  dial_addr?: string
  /** Why the agent's last switch to the mesh address failed; empty when none. */
  switch_error?: string
}

export type OfflineState = 'moving' | 'offline' | 'failed'

export interface OfflineItem {
  org_id: string
  service_id: string
  service_name: string
  environment_id: string
  status: 'moving' | 'moved' | 'failed'
  /** Safe backend reason; never contains credential values. */
  reason?: string
  /** Bytes of the service's volumes copied to the destination so far (services with volumes). */
  copied_bytes?: number
}

/** Per-service outcome of taking a node offline. */
export interface OfflineReport {
  node_id: string
  state: OfflineState
  items: OfflineItem[]
}

/** PATCH /nodes/{node}: at least one field. */
export interface NodePatch {
  region?: string
  public_address?: string
  worker?: boolean
  builder?: boolean
  cordoned?: boolean
  runner?: boolean
  dedicated_ci?: boolean
  cost_tier?: number
}

export type DrainBlockReason = 'volumes' | 'external_access'

export interface DrainItem {
  org_id: string
  service_id: string
  service_name: string
  environment_id: string
  /** Only on blocked items: why the service stays on the drained node. */
  reason?: DrainBlockReason
}

/** POST /nodes/{node}/drain: the node is cordoned; moved services are queued to move. */
export interface DrainResult {
  moved: DrainItem[]
  blocked: DrainItem[]
}

export interface PanelEndpointNodeStatus {
  node_id: string
  /** False for an older agent that cannot receive the list. */
  supported: boolean
  endpoints: string[]
  /** The agent moves its stream to the control plane's mesh address (false: older agent). */
  mesh_control_supported?: boolean
  /** The mesh address the agent has ("" none). */
  mesh_control?: string
}

/** The control plane's own mesh address agents move their stream to. */
export interface MeshControl {
  /** False: no mesh is configured. */
  configured: boolean
  /** Empty with configured: the panel host is not a mesh member, streams stay on the public entrance. */
  address: string
}

/** GET/PUT /nodes/panel-endpoints: the addresses agents try before their original --panel address. */
export interface PanelEndpoints {
  endpoints: string[]
  /** Addresses of a control plane that is gone for good: agents stop dialing them even when their --panel flag names one. Older panels omit it. */
  retired?: string[]
  nodes: PanelEndpointNodeStatus[]
  /** Older panels omit it. */
  mesh_control?: MeshControl
}

/** GET/PUT /nodes/panel-backends: panel origins ingress nodes forward to during a planned move. */
export interface PanelBackends {
  backends: string[]
}

/** BerthNode.usage: live, not stored; trends come from polling. */
export interface NodeUsage {
  /** When the panel last heard from the node (panel clock). */
  at: string
  /** 1000 = one busy CPU; 0 when the agent cannot read CPU counters. */
  cpu_used_milli: number
  /** MiB as df counts it; 0 for an agent too old to report its disk size. */
  disk_total_mb: number
  disk_free_mb: number
}

/** One minute of a node's memory by owner, in MB (GET /nodes/{node}/metrics). */
export interface NodeMemory {
  at: string
  /** False: the agent is too old to report a breakdown; only total_mb (0), used_mb and panel_mb are known. */
  detailed: boolean
  total_mb: number
  used_mb: number
  used_mb_max?: number
  workloads_mb: number
  workloads_mb_max?: number
  buildkit_mb: number
  ingress_mb: number
  proxies_mb: number
  registry_mb: number
  agent_mb: number
  panel_mb: number
  /** The mesh's Headscale; null when the node runs none or its agent cannot tell (then it is in other_mb). */
  headscale_mb?: number | null
  /** The OS and processes Berth does not run (dockerd, tailscaled…). */
  other_mb: number
}

export interface JoinTokenResult {
  token: string
  command: string
  expires_at: string
}

export interface AuditEntry {
  id: string
  org_id: string
  actor_id: string
  action: string
  target: string
  meta?: string
  at: string
}

// ---------- P2: templates, compose, databases, backups, notifications ----------

export interface LocalText {
  en: string
  zh: string
  ja?: string
  es?: string
}

export interface TemplateVariable {
  key: string
  description: LocalText
  /** Created server side when no value is given. */
  generate?: 'password' | 'password_symbols' | 'secret' | 'uuid' | 'base64' | 'bcrypt'
  /** Source variable hashed by a derived generator (bcrypt). */
  from?: string
  default?: string
  required: boolean
}

export interface Template {
  kind?: 'compose' | 'git'
  repo?: string
  branch?: string
  subdir?: string
  worker_database?: 'none' | 'libsql'
  id: string
  name: string
  description: LocalText
  icon: string
  /** One of the fixed categories (template-categories.ts); absent for older catalogs. */
  category?: string
  website?: string
  /** Compose service names. */
  services: string[]
  /** Compose image references, keyed by service name, for selecting pull credentials. */
  images?: Record<string, string>
  database?: { name: string; kind: DatabaseKind; link_to: string[] }
  /** Current, possibly-multiple form of `database`; always set for a compose template (the
   * legacy singular field normalizes into one entry with env_prefix "DB", bind "new"). */
  databases?: TemplateDatabase[]
  /** Compose service that gets a DuckDB database; R2 names the variables that turn on R2 storage. */
  duckdb?: { service: string; mount_path?: string; r2?: { bucket: string; endpoint: string; region?: string; prefix: string; access_key_id: string; secret_access_key: string } }
  variables: TemplateVariable[]
  /** "builtin" ships in the panel binary; "remote" comes from the configured remote catalog. */
  source?: 'builtin' | 'remote'
  /** Source commit of the remote catalog the template came from. */
  commit?: string
}

export interface TemplateDatabase {
  pool_mode?: 'transaction' | 'session'
  name: string
  kind: DatabaseKind
  link_to: string[]
  /** Compose variable prefix: ${PREFIX_HOST}, _PORT, _USER, _PASSWORD, _NAME, _URL (redis: _DB). */
  env_prefix: string
  /** "new" always creates one; "existing" must bind one of the project's own; "either": the
   * installer chooses (TemplateDatabaseChoice). Only postgres, redis and libsql support existing/either. */
  bind: 'new' | 'existing' | 'either'
  /** Digest-pinned custom image replacing the kind's default (public only; ignored on existing bind). */
  image?: string
}

/** POST .../templates/{t} body field `databases`, keyed by env_prefix, for every database whose
 * bind is not fixed to "new". */
export interface TemplateDatabaseChoice {
  mode: 'new' | 'existing'
  service_id?: string
}

export interface ImportWarning {
  service?: string
  key: string
  message: string
}

export interface PlannedFile {
  path: string
  mode: number
  uid: number
  gid: number
  size: number
}

export interface PlannedPublicPort {
  container_port: number
  protocol: PublicPortProtocol
}

export interface AllocatedPublicPort {
  service: string
  container_port: number
  protocol: PublicPortProtocol
  host_port: number
  mode: PublicPortMode
}

export interface PlannedService {
  service: Service
  /** Keys stored for the service; values are never returned. */
  variables: string[]
  depends_on?: string[]
  /** Config files stored for the service (metadata only, never content). */
  files?: PlannedFile[]
  compose_name: string
  /** Public TCP/UDP ports declared via x-berth-public-ports. */
  public_ports?: PlannedPublicPort[]
}

/** POST .../templates/{t} and .../compose; with ?dry_run=1 `services` is empty and `planned` set. */
export interface ImportResult {
  preview?: Environment
  deployment?: Deployment
  services: Service[]
  planned?: PlannedService[]
  /** Public TCP/UDP ports created from x-berth-public-ports, with their allocated host ports. */
  public_ports?: AllocatedPublicPort[]
  database?: Service
  /** Every database this install created ("new"), database's own entry included. */
  databases?: Service[]
  /** Every database this install bound instead of creating ("existing"); never deleted or
   * deployed by this install. */
  bound?: { env_prefix: string; service_id: string }[]
  warnings: ImportWarning[]
  /** Git templates: the D2 database was created and bound to the worker. */
  d2?: boolean
  /** Git templates: where the copied app was deployed (production unless preview was asked for). */
  environment?: Environment
  /** Git templates: the template commit the app was copied from. */
  commit?: string
}

export type DatabaseKind = 'postgres' | 'mysql' | 'redis' | 'mongodb' | 'libsql'

/** A database service with its links (POST services with source.type=database, GET .../links). */
/** GET /database-catalog (internal/panel/databases/catalog.go). */
export interface DatabaseVersion {
  id: string
  label: string
  engine: string
  image: string
  mount_path: string
  default: boolean
  max_members: number
  eol?: string
  deprecated?: boolean
  license: string
}
export interface DatabaseCatalogEngine {
  kind: DatabaseKind
  port: number
  url_variable: string
  default_version: string
  memory_mb: number
  versions: DatabaseVersion[]
  features: { replication: boolean; proxy?: string; probe?: string; external_tls: boolean }
}
export interface DatabaseCatalog {
  engines: DatabaseCatalogEngine[]
  storage: { driver: string; enforced: boolean; min_gb: number; max_gb: number; warn_percent: number }
}
export type VolumeUsageState = 'ok' | 'warning' | 'over' | 'unknown'
/** GET /services/{service}/storage. */
export interface DatabaseStorage {
  service_id: string
  environment_id: string
  persistent: boolean
  driver: string
  enforced: boolean
  size_gb: number
  warn_percent: number
  mount_path: string
  volumes: { member: number; role?: string; node_id: string; volume: string; used_bytes: number | null; measured_at?: string; state: VolumeUsageState }[]
  backups: { schedule_hour: number; target_configured: boolean; last_succeeded_at?: string; last_succeeded_size_bytes?: number }
}

export type BackupFrequency = 'hourly' | 'daily' | 'weekly' | 'monthly' | 'cron'
export type BackupRetentionUnit = 'days' | 'weeks' | 'months'
/** keep_last N backups, or keep_for N units; neither: the backup target's retention_days. */
export interface BackupRetention { keep_last?: number; keep_for?: number; unit?: BackupRetentionUnit }
/** docs/API.md "Backup schedules". Only the frequency's fields matter. */
export interface BackupSchedule {
  enabled: boolean
  frequency: BackupFrequency
  /** hourly: 1, 2, 3, 4, 6, 8 or 12 */
  every_hours?: number
  hour: number
  minute: number
  /** weekly: 0 (Sunday) - 6 */
  weekdays?: number[]
  /** monthly: 1-28, or -1 for the last day */
  month_day?: number
  cron?: string
  /** IANA zone; "" means the panel's default */
  timezone: string
  retention: BackupRetention
}
export interface BackupScheduleView extends BackupSchedule {
  /** Next runs, RFC 3339 in the schedule's zone; empty when disabled. */
  next_runs: string[]
  default_timezone: string
}

export interface DatabaseView extends Service {
  link_to: string[]
  /** Legacy view of the schedule: its hour, -1 = off. */
  backup_hour: number
  backup_schedule?: BackupScheduleView
  /** The variable linked services get, e.g. POSTGRES_URL. */
  url_variable: string
  /** Every variable linked services get (libSQL: LIBSQL_URL and LIBSQL_AUTH_TOKEN). */
  link_variables?: string[]
  /** "shared": one copy for all of the project's previews; "environment" or "" (from before
   * shared previews): one copy per preview. */
  preview_mode?: PreviewDatabaseMode | ''
  /** Port previews reach the shared copy at. */
  preview_gateway_port?: number
  /** The org's other projects may link their applications to it (Postgres and Redis). */
  org_shared?: boolean
  /** Services of other projects linked to it (not in link_to). */
  shared_consumers?: SharedConsumer[]
}

export interface SharedConsumer {
  service_id: string
  service_name: string
  project_id: string
  project_name: string
}

/** GET .../shared-databases: a database another project shares (names only, no credential). */
export interface SharedDatabase {
  id: string
  name: string
  kind: DatabaseKind
  project_id: string
  project_name: string
  /** Services of other projects linked to it. */
  linked_services: string[]
}

/** Explicit app-to-app dependency within one project (service_dependencies). */
export interface ServiceDependency {
  project_id: string
  source_service_id: string
  target_service_id: string
  env_key?: string
  created_by?: string
  created_at: string
}

/** Dependency automatically discovered by matching effective env vars against sibling hostnames. */
export interface InferredServiceReference {
  source_service_id: string
  target_service_id: string
  via_keys: string[]
  match_kind: 'internal_host' | 'slug' | 'public_domain'
}

/** GET /orgs/{org}/projects/{project}/dependencies?environment_id=... */
export interface ProjectDependenciesView {
  environment_id: string
  declared: ServiceDependency[]
  inferred: InferredServiceReference[]
}

export interface AddServiceDependencyInput {
  source_service_id: string
  target_service_id: string
  env_key?: string
}

export type PreviewDatabaseMode = 'shared' | 'environment'

/** PUT .../services/{s}/preview-database. Entries are "<service id>/<environment id>". */
export interface PreviewModeChange {
  mode: PreviewDatabaseMode
  previous: PreviewDatabaseMode | ''
  gateway_port: number
  rewritten: string[]
  /** Link variables that were edited by hand: left alone. */
  customized: string[]
  redeploy: string[]
  scope_queued: boolean
  previews_queued: string[]
}

/** GET .../services/{s}/connection: how to reach a database, inside the environment and from outside. */
export interface DatabaseConnection {
  environment_id: string
  internal: {
    /** A healthy instance exists; omitted by older panels. */
    ready?: boolean
    /** The database's slug, resolved on the environment network. */
    host: string
    port: number
    user: string
    /** "" when the engine has no database name to choose. */
    database: string
    /** Variable of the database service that holds the password (values are write-only). */
    password_variable: string
    /** Connection URL with a literal `<password>` placeholder. */
    url_template: string
    /** Variable linked services receive, e.g. POSTGRES_URL. */
    url_variable: string
    /** Every variable linked services receive (libSQL: LIBSQL_URL and LIBSQL_AUTH_TOKEN). */
    link_variables?: string[]
  }
  external: ExternalAccess
}

export interface ExternalAccess {
  /** False outside production: external access applies to the production environment only. */
  available: boolean
  enabled: boolean
  /** 0 = auto. */
  requested_port: number
  /** Assigned host port, 0 when disabled or not assigned yet. */
  port: number
  allow_cidrs: string[]
  /** Enabled with an empty allowlist (or 0.0.0.0/0, ::/0). */
  open_to_all: boolean
  /** External access is TLS-only, behind a per-database self-signed certificate that clients
   * trust as their CA; equals tls_supported. */
  tls?: boolean
  /** Whether this database can be exposed at all (Postgres, MySQL, Redis: a TLS-only listener).
   * Omitted by older panels. */
  tls_supported?: boolean
  /** Always equals tls: the published port accepts only TLS. */
  tls_required?: boolean
  /** When the server certificate expires; set while TLS is on. */
  tls_expires_at?: string
  /** The admin-set address of the node, else the IP its agent reported (flag, interface or
   * cloud metadata), else the panel's --public-ip; "" when unknown. */
  host: string
  /** Where `host` came from; "" when unknown. For platform TLS issuer, this is "platform". */
  host_source: 'admin' | 'node' | 'panel' | 'platform' | ''
  node_id: string
  /** "" when not enabled. */
  url_template: string
  /** null = unknown (not placed / never reported). */
  allowlist_enforced: boolean | null
  /** Fixed message for allowlist_error_code (never the node's raw iptables output). */
  allowlist_error: string
  allowlist_error_code: AllowlistErrorCode | ''
  /** closing: a running container still publishes a port the setting no longer has (turned off
   * or moved); it is closed to every source and stays reserved until the container is replaced. */
  state: 'disabled' | 'enabled' | 'closing'
  closing_ports: number[]
  /** TLS certificate issuer: "self_signed" (default) or "platform" (uses public certificate). */
  tls_issuer?: 'self_signed' | 'platform'
  /** Platform-issued certificate hostnames (non-empty when tls_issuer is "platform"). */
  tls_hosts?: string[]
  /** Legacy plaintext ports that should be replaced. */
  legacy_plaintext_ports?: number[]
  /** The platform *.db.<base domain> certificate: whether tls_issuer "platform" can be saved. */
  platform_certificate?: PlatformCertState
}

export type AllowlistErrorCode = 'not_root' | 'docker_iptables_off' | 'ipv6_failed' | 'firewall_failed'

/** POST .../services/{s}/connection/reveal (member+): the database's current credentials. Kept in
 * component state only, never in the query cache. */
export interface DatabaseCredentials {
  environment_id: string
  user: string
  password: string
  /** "" when the engine has none (MongoDB). */
  database: string
  internal_url: string
  /** "" unless external access is on and the public host is known. */
  external_url: string
}

export interface ExternalAccessInput {
  enabled: boolean
  port: number
  allow_cidrs: string[]
}

export type ExternalAccessWarningCode =
  | 'open_to_all'
  | 'redeploy_queued'
  | 'allowlist_not_enforced'
  | 'not_deployed'
  | 'redeploy_unavailable'
  | 'service_paused'
  | 'allowlist_internal_range'
  | 'closing'
  | 'closing_not_applied'

/** PUT .../services/{s}/external-access */
export interface ExternalAccessResult {
  connection: DatabaseConnection
  redeploy: { queued: boolean; deployment_id?: string }
  /** CIDR-only changes are pushed to the running node live. */
  allowlist_applied: boolean
  warnings: { code: ExternalAccessWarningCode | string; message: string }[]
}

export type BackupStatus = 'running' | 'succeeded' | 'failed' | 'expired'
export type BackupConsistencyMode = 'online' | 'quiesce'

export interface VolumeBackupItem {
  name: string
  mount_path?: string
  volume_name?: string
  object_key: string
  size_bytes: number
  sha256: string
}

export interface VolumeBackupManifest {
  consistency_mode: BackupConsistencyMode | string
  exclude_globs?: string[]
  generation: number
  node_id: string
  volumes: VolumeBackupItem[]
}

export interface Backup {
  id: string
  service_id: string
  environment_id: string
  backup_type?: 'logical' | 'volume' | string
  status: BackupStatus
  trigger: 'manual' | 'scheduled' | string
  object_key: string
  size_bytes: number
  encryption?: string
  key_version?: number
  sha256?: string
  manifest_json?: string
  error?: string
  created_by?: string
  at: string
  finished_at?: string
}

export interface BackupTarget {
  endpoint: string
  region: string
  bucket: string
  prefix: string
  access_key: string
  secret_key_last4: string
  retention_days: number
  updated_at: string
  encryption_enabled?: boolean
  encryption_key_version?: number
  encryption_key_updated_at?: string
}

export interface BackupTargetInput {
  endpoint: string
  region?: string
  bucket: string
  prefix?: string
  access_key: string
  /** Write-only; omit to keep the stored one. */
  secret_key?: string
  retention_days?: number
  /** Write-only (>=16 chars); omit to keep the active encryption key. */
  encryption_passphrase?: string
}

export interface BackupNodeOption {
  id: string
  name: string
  region?: string
}

export interface ServiceBackupSettings {
  service_id: string
  environment_id: string
  backup_type: 'logical' | 'volume' | string
  consistency_mode: BackupConsistencyMode
  exclude_globs: string[]
  volume_generation: number
  volume_node_id?: string
  volumes: Volume[]
  schedule_hour: number
  schedule: BackupScheduleView
  target_configured: boolean
  encryption_enabled: boolean
  encryption_key_version?: number
  available_nodes: BackupNodeOption[]
}

export interface ServiceBackupSettingsInput {
  consistency_mode: BackupConsistencyMode
  exclude_globs: string[]
}

export interface BackupRestore {
  id: string
  backup_id: string
  source_service_id: string
  source_environment_id: string
  target_service_id?: string
  target_environment_id?: string
  target_node_id?: string
  kind: 'database' | 'volume_in_place' | 'volume_clone' | string
  status: 'preparing' | 'deploying' | 'restoring' | 'switching' | 'succeeded' | 'failed' | string
  previous_generation?: number
  new_generation?: number
  restored_bytes?: number
  error?: string
  created_by?: string
  created_at: string
  updated_at: string
  finished_at?: string
}

export interface BackupRestoreInput {
  name?: string
  version?: string
  confirm?: string
  mode?: 'in_place' | 'clone'
  new_service_name?: string
  target_node_id?: string
}

export interface BackupDownloadInput {
  format: 'raw' | 'decrypted'
  volume?: string
}

export interface BackupDownloadResponse {
  format: 'raw' | 'decrypted'
  url: string
  token?: string
  expires_at: string
  filename: string
  object_key: string
  org_id: string
  service_id: string
  encrypted: boolean
  key_version?: number
  size_bytes: number
}

export type ChannelKind = 'webhook' | 'slack' | 'telegram' | 'honk' | 'email' | 'pagerduty' | 'ntfy' | 'gotify' | ChatChannelKind
/** Chat platform bots: a sealed webhook URL on the platform's own host (docs/API.md). */
export type ChatChannelKind = 'discord' | 'feishu' | 'dingtalk' | 'wecom'

export const NOTIFY_EVENTS = [
  'deployment.failed',
  'deployment.live',
  'deployment.release_control',
  'release.approval_requested',
  'release.approved',
  'release.rejected',
  'container.crash_loop',
  'container.oom',
  'service.health_failing',
  'service.http_errors',
  'service.cpu_high',
  'service.memory_high',
  'service.otel_error_rate',
  'service.otel_p95_latency',
  'service.otel_dropped',
  'service.autoscale_blocked',
  'service.autoscale_at_max',
  'service.error_new',
  'service.error_spike',
  'uptime.down',
  'node.disk_high',
  'node.unreachable',
  'node.flapping',
  'mesh.control_down',
  'mesh.version_conflict',
  'mesh.cert_expiring',
  'mesh.api_key_expiring',
  'mesh.upgrade_failed',
  'service.edge_no_backend',
  'service.waf_ban',
  'certificate.expiring',
  'certificate.failed',
  'node.offline',
  'backup.failed',
  'git.token_expiring',
  'storage.member_offline',
  'storage.no_quorum',
  'storage.no_leader',
  'storage.repair_unrecoverable',
  'storage.disk_low',
  'storage.amplification',
] as const
export type NotifyEvent = (typeof NOTIFY_EVENTS)[number]

export interface NotificationChannel {
  id: string
  kind: ChannelKind
  target?: string
  secret_last4?: string
  /** Empty = every event. */
  events: string[]
  /** Empty = every project. */
  project_ids?: string[]
  /** telegram and honk may use "widget": a card (telegram: private chats only, text elsewhere). */
  format?: ChannelFormat
  created_at: string
  updated_at: string
}

export type ChannelFormat = 'text' | 'widget'

export interface NotificationSettings {
  language: 'zh' | 'en'
  items: NotificationChannel[]
}

/** POST /notifications/{channel}/test: a sample event sent to one saved channel. */
export interface NotifyTestInput {
  event: NotifyEvent
  /** Alert events only: firing (default), reminder or resolved. */
  state?: NotifyTestState
  /** Telegram only: overrides the channel's format for this send. */
  format?: ChannelFormat
}
export type NotifyTestState = 'firing' | 'reminder' | 'resolved'

export interface NotifyTestResult {
  ok: boolean
  /** Telegram: how it went out. */
  delivered_as?: ChannelFormat
  /** False when the channel does not normally receive this event. */
  subscribed: boolean
  /** Why a Telegram widget went out as text. */
  fallback?: 'private_only' | 'widget_refused'
  /** Telegram's reason for refusing the widget, secrets scrubbed. */
  detail?: string
  /** The target's answer when the send failed, secrets scrubbed. */
  error?: string
}

export interface ChannelInput {
  id?: string
  kind: ChannelKind
  target?: string
  events: string[]
  /** Empty = every project. */
  project_ids?: string[]
  /** Omitted on an existing channel keeps the stored format; new channels default to text. */
  format?: ChannelFormat
  /** Secrets: omitted on an existing channel keeps the stored value. */
  url?: string
  /** webhook (required), feishu, dingtalk, telegram, slack (optional; "" removes it). */
  signing_secret?: string
  bot_token?: string
  /** pagerduty Events API v2 routing key. */
  routing_key?: string
  /** ntfy bearer token or basic auth. */
  auth_token?: string
  username?: string
  password?: string
  /** gotify application token. */
  app_token?: string
}

// GitHub App (docs/API.md "GitHub").
export interface GitHubApp {
  configured: boolean
  slug: string
  html_url: string
  /** ui: created from the UI; flags: given by startup flags; none: no app. */
  source: 'ui' | 'flags' | 'none'
  oauth: boolean
  platform_admin: boolean
  /** The caller may create the app now (platform admin, no app yet). */
  can_create: boolean
}

export interface GitHubAppURLs {
  homepage: string
  webhook_url: string
  setup_url: string
  callback_url: string
  redirect_url?: string
}

/** GET /platform/github-app. Never holds a secret. */
export interface GitHubAppStatus {
  configured: boolean
  source: 'ui' | 'flags' | 'none'
  app_id?: number
  slug?: string
  name?: string
  owner?: string
  owner_type?: 'User' | 'Organization' | string
  public: boolean
  html_url?: string
  settings_url?: string
  created_at?: string
  oauth: boolean
  permissions: Record<string, string>
  events: string[]
  urls: GitHubAppURLs
  registered?: GitHubAppURLs
  needs_url_update: boolean
  panel_url: string
  public_https: boolean
  default_name: string
  web_url: string
}

export interface GitHubManifestInput {
  owner: 'user' | 'organization'
  organization?: string
  name: string
  public: boolean
  org?: string
  /** Panel page to return to after GitHub (same org only; settings/git otherwise). */
  return_to?: string
  /** Optionally include administration:write and workflow_job for Berth GitHub Actions Runners. */
  enable_runners?: boolean
}

export interface GitHubManifestStart {
  action_url: string
  manifest: unknown
  state: string
  form_url: string
}

export interface GitHubInstallationView {
  installation_id: number
  account_login: string
  account_type: 'User' | 'Organization' | ''
  repository_selection: 'all' | 'selected' | ''
  status: 'active' | 'suspended' | 'missing' | 'unknown'
  manage_url: string
  connected_at: string
}

export interface GitHubRepo {
  id: number
  full_name: string
  clone_url: string
  html_url: string
  default_branch: string
  private: boolean
  installation_id: number
}

// GitLab / Gitea connections (token based). Never hold the token or the webhook secret.
export type GitProvider = 'gitlab' | 'gitea'

export interface GitConnection {
  id: string
  org_id: string
  provider: GitProvider
  base_url: string
  name: string
  account: string
  token_last4: string
  /** Omitted when the token never expires or the expiry is unknown. */
  token_expires_at?: string
  status: 'ok' | 'error'
  problem?: string
  created_by: string
  created_at: string
  webhook_url: string
  /** Services connected through it. */
  services: number
}

export interface GitConnectionInput {
  provider: GitProvider
  base_url: string
  token: string
  name?: string
}

/** A repository a connection's token can reach. `can_admin` false: no webhook, no push deploys. */
export interface GitRepo {
  id: number
  full_name: string
  clone_url: string
  web_url: string
  default_branch: string
  private: boolean
  can_admin: boolean
}

export interface GitHubInstallation {
  id: string
  org_id: string
  installation_id: number
  account_login: string
  created_at: string
}

export interface List<T> {
  items: T[]
  next: string
}

// ---------- Config (docs/API.md "Config") ----------

export type ConfigWarningCode = 'secret_pattern' | 'secret_key_name'
export interface ConfigWarning {
  path: string
  code: ConfigWarningCode | string
}

export interface ConfigDocument {
  environment_id: string
  version: number
  digest: string
  document: Record<string, unknown>
  size: number
  updated_at?: string
  updated_by?: string
  updated_by_email?: string
  warnings?: ConfigWarning[] | null
}

export type ConfigVersionAction = 'update' | 'rollback' | 'snapshot'
export interface ConfigVersion {
  version: number
  digest: string
  size: number
  action: ConfigVersionAction | string
  source_version: number
  created_at: string
  created_by?: string
  created_by_email?: string
}
export interface ConfigVersionDetail extends ConfigVersion {
  document: Record<string, unknown>
}

export interface ConfigToken {
  environment_id: string
  environment_name: string
  created_at: string
  previous_valid_until?: string
}

/** Permissions of a project API token (docs/API.md "Cloudflare Queues compatibility"). */
export type ApiTokenPermission = 'queues:send' | 'queues:consume'

/** A scoped project API token for the Cloudflare Queues REST compatibility API; never its secret. */
export interface ApiToken {
  id: string
  name: string
  environment_id: string
  environment_name: string
  permissions: ApiTokenPermission[]
  /** The first 12 characters of the secret, to tell tokens apart. */
  prefix: string
  created_by: string
  created_by_email: string
  created_at: string
  expires_at: string | null
  last_used_at: string | null
}

// ---------- Updates (platform admin; docs/API.md "Updates") ----------

export type UpgradeState =
  | 'idle'
  | 'downloading'
  | 'verifying'
  | 'backing_up'
  | 'installing'
  | 'restarting'
  | 'agents'
  | 'done'
  | 'failed'

export type UpdateErrorCode = 'token_missing' | 'token_invalid' | 'app_unavailable' | 'app_ambiguous' | 'repo_unavailable' | 'not_found' | 'rate_limited' | 'invalid_manifest' | 'network' | ''

export type NodeUpdateState = 'current' | 'pending' | 'updating' | 'failed' | 'manual' | 'offline'

export interface UpdateSettings {
  release_base_url?: string
  auto_upgrade: boolean
  /** HH:MM, UTC. */
  window_start: string
  window_end: string
  prerelease: boolean
}

export interface UpgradeProgress {
  state: UpgradeState
  target?: string
  error?: string
  started_at?: string
  finished_at?: string
  download?: { asset: string; received_bytes: number; total_bytes: number; bytes_per_second: number; attempt: number; updated_at: string }
  agents?: { total: number; done: number; failed: number; node?: string }
}

export interface UpdateResult {
  from: string
  to: string
  ok: boolean
  rolled_back: boolean
  error?: string
  at: string
}

export interface UpdateNode {
  id: string
  name: string
  ingress: boolean
  status: NodeStatus
  version: string
  update: NodeUpdateState
  error?: string
  manual_command?: string
}

export interface UpdateStatus {
  current: string
  dev: boolean
  latest: string
  available: boolean
  publishing: boolean
  signed: boolean
  /** Release body: untrusted text, rendered as plain text. */
  notes: string
  release_url?: string
  published_at?: string
  checked_at?: string
  next_check_at?: string
  error?: string
  error_code?: UpdateErrorCode
  settings: UpdateSettings
  restart: string
  upgrade: UpgradeProgress
  last_result: UpdateResult | null
  nodes: UpdateNode[]
}

export interface UpdateSettingsInput {
  app_installation_id?: number
  auto_upgrade?: boolean
  window_start?: string
  window_end?: string
  prerelease?: boolean
}

// ---------- Panel domain (platform admins; docs/API.md "Panel domain") ----------

/** 'none' while no domain is set ('' from older panels). */
export type PanelCertStatus = 'pending' | 'issued' | 'failed' | 'disabled' | 'none' | ''

export interface PanelCert {
  status: PanelCertStatus
  /** The CA's error (failed), or a failed renewal's while still issued. */
  error?: string
  not_after?: string
  retry_at?: string
}

export interface PanelDomainState {
  /** The configured domain, '' none. */
  domain: string
  /** The domain the panel was switched to, '' none. */
  active: string
  https_only: boolean
  /** The effective panel URL now. */
  panel_url: string
  /** The panel URL without the setting (--panel-url or the --http address). */
  bootstrap_url: string
  cert: PanelCert
  /** The active domain's certificate while it differs from `domain`. */
  active_cert?: PanelCert
  /** Only with a GitHub App: the values to set on GitHub. */
  github?: { setup_url: string; webhook_url: string; callback_url?: string }
  /** Agents keep dialing this; a switch never changes it. */
  grpc_address: string
  updated_at?: string
  switched_at?: string
}

export interface PanelDomainInput {
  domain: string
  https_only?: boolean
  skip_dns_check?: boolean
}

export type PanelDnsStatus = 'ok' | 'mismatch' | 'not_found' | 'error' | 'no_ingress'

export interface PanelDnsCheck {
  domain: string
  status: PanelDnsStatus
  resolved: string[]
  /** `node` is the node name; '' for the panel's --public-ip. */
  expected: { ip: string; node: string }[]
  message: string
}

// ---------- Project capabilities (cron, KV, queues, alarms) ----------

export type CapabilityName = 'cron' | 'kv' | 'queues' | 'alarms' | 'storage' | 'd2' | 'analytics' | 'otel'
/** Capabilities that live in the project's one Valkey instance. */
export const VALKEY_CAPABILITIES: readonly CapabilityName[] = ['kv', 'queues', 'alarms']

export type ValkeyStatus = 'none' | 'provisioning' | 'ready' | 'failed' | 'deleting'

export interface ProjectValkey {
  status: ValkeyStatus
  /** Why provisioning failed; '' otherwise. */
  error?: string
  memory_limit_mb: number
  used_bytes: number
  /** The primary's node. */
  node_id?: string
  updated_at?: string
  /** 1, 3 or 5; more than one replicates to the others and fails over automatically. */
  members: number
  member_status: ValkeyMember[]
  /** Ordered region allow-list ([] is Auto); absent from panels before deployment regions. */
  deployment_regions?: string[]
  /** `single` (the default) or `regional`: one independent Valkey per region. Absent from older panels. */
  mode?: ValkeyMode
  /** Region the home cell runs in; '' when it has none to show. */
  home_region?: string
  /** The cells, home first; one entry while `single`. Absent from older panels. */
  cells?: ValkeyCell[]
}

export type ValkeyMode = 'single' | 'regional'

/** One regional Valkey; the home cell is the project's original one and also holds the alarms. */
export interface ValkeyCell {
  region: string
  home: boolean
  status: ValkeyStatus
  error?: string
  memory_limit_mb: number
  used_bytes: number
  node_id?: string
  node_ids?: string[]
  members: number
  member_status: ValkeyMember[]
  updated_at?: string
}

export interface ValkeyMember {
  ordinal: number
  role: 'primary' | 'replica' | 'syncing'
  node_id: string
  running: boolean
}

export type ProjectCapabilities = Record<Exclude<CapabilityName, 'storage' | 'd2' | 'analytics' | 'otel'>, { enabled: boolean }> & {
  storage?: { enabled: boolean }
  d2?: { enabled: boolean }
  analytics?: { enabled: boolean }
  otel?: { enabled: boolean }
  valkey: ProjectValkey
}

/** A web service the project's analytics tracks; the data fields are empty until it is authorized and bound. */
export interface AnalyticsTrackedService {
  service_id: string
  service_name: string
  data_domain: string
  site_id: string
  site_domain: string
  connection_status: string
  data_status: string
}

export interface AnalyticsCandidate {
  service_id: string
  service_name: string
}

export type D2Status = 'ready' | 'provisioning' | 'failed' | 'disabled' | 'deleting'

export interface D2View {
  enabled: boolean
  status: D2Status
  environment: string
  bindings: { service_id: string; service_name: string; locked?: boolean }[]
  env_keys: string[]
  owner_service_id?: string
}

export type KvEncoding = 'utf8' | 'base64'

export interface KvItem {
  key: string
  /** Valkey type: string, hash, list, set, zset, stream. */
  type: string
  size: number
  /** Seconds until the key expires; absent, 0 or negative: it does not expire. */
  ttl_seconds?: number | null
}

export interface KvValue {
  key: string
  value: string
  encoding: KvEncoding
  ttl_seconds?: number | null
}

export interface KvInput {
  value: string
  encoding: KvEncoding
  /** 0: no expiry. */
  ttl_seconds: number
}

// ---------- Queues and alarms (docs/API.md "Queues and alarms") ----------

export type QueueMode = 'push' | 'pull'

/**
 * Live numbers from the project's Valkey; null while it is not ready. For alarms, `delayed` is
 * the pending alarms and `dead` the failed ones.
 */
export interface QueueStats {
  ready: number
  in_flight: number
  delayed: number
  dead: number
  delivered_1h: number
  failed_1h: number
}

/** A queue as one Valkey cell sees it. */
export interface QueueCell {
  region: string
  home: boolean
  status: ValkeyStatus
  stats: QueueStats | null
  /** Push queues: a healthy consumer instance runs on a node that uses this cell. Null for pull queues. */
  has_consumer: boolean | null
}

export interface Queue {
  binding_service_ids?: string[]
  name: string
  mode: QueueMode
  /** Empty for pull queues. */
  consumer_service_id?: string
  consumer_service_name?: string
  path?: string
  /** Regional projects only: the cell `stats` are of ('' or the home region: the home cell). */
  region?: string
  /** Regional projects only: every cell with its own stats. */
  cells?: QueueCell[]
  /** Regional projects only: one sentence per ready cell a push queue has no consumer in. */
  warnings?: string[]
  max_batch_size: number
  /** Seconds a partial batch waits for more messages. */
  max_batch_timeout: number
  /** Batches in flight at once. */
  concurrency: number
  max_attempts: number
  timeout_seconds: number
  retention_seconds: number
  /** Regional projects: a send without a region goes to the nearest region with a consumer when its own has none. Absent from older panels (off). */
  route_to_consumers?: boolean
  created_at: string
  updated_at: string
  stats: QueueStats | null
}

export interface QueuePoint {
  /** RFC 3339, oldest first. */
  minute: string
  published: number
  delivered: number
  failed: number
}

export interface QueueDetail extends Queue {
  /** 60 one-minute buckets; may be empty or null while the Valkey is not ready. */
  series?: QueuePoint[] | null
}

export interface QueueInput {
  binding_service_ids?: string[]
  name?: string
  mode?: QueueMode
  consumer_service_id?: string
  path?: string
  max_batch_size?: number
  max_batch_timeout?: number
  concurrency?: number
  max_attempts?: number
  timeout_seconds?: number
  retention_seconds?: number
  route_to_consumers?: boolean
}

/** `json`: any JSON value; `text`: a string; `bytes`: a base64 string. */
export type ContentType = 'json' | 'text' | 'bytes'

export interface SendMessageInput {
  body: unknown
  content_type?: ContentType
  delay_seconds?: number
}

export interface SendMessageResult {
  id: string
  deduplicated: boolean
  /** Regional projects: the cell the message went to. */
  region?: string
}

export type MessageState = 'ready' | 'in_flight' | 'delayed' | 'dead'

/** A queue message (GET .../queues/{q}/messages/{id}) or an alarm (GET .../alarms/messages/{id}). */
export interface QueueMessage {
  id: string
  attempts: number
  published_at?: string
  state?: MessageState | string
  body: unknown
  content_type?: ContentType | string
  last_status?: number
  last_error?: string
  reason?: string
  dead_at?: string
  /** Alarms only. */
  key?: string
  scheduled_time?: string
}

export type DeliveryResult = 'ok' | 'failed' | 'retry' | 'dead' | 'ack' | 'expired'

export interface QueueDelivery {
  message_id: string
  attempt: number
  source: 'queue' | 'alarm' | string
  result: DeliveryResult
  /** HTTP status; 0 when there was none (see `error`). */
  status: number
  duration_ms: number
  error?: string
  at: string
  node_id?: string
}

export interface DeadLetter {
  id: string
  /** Failed alarms only. */
  key?: string
  attempts: number
  /** max_attempts or expired. */
  reason?: string
  last_status?: number
  last_error?: string
  published_at?: string
  dead_at: string
  size: number
}

/** Replay or purge: some entries, or all of them. */
export type DlqSelection = { ids: string[] } | { all: true }

export interface AlarmTarget {
  consumer_service_id: string
  consumer_service_name?: string
  path: string
  timeout_seconds: number
  updated_at?: string
}

export interface AlarmTargetInput {
  consumer_service_id: string
  path: string
  timeout_seconds?: number
}

export interface PendingAlarm {
  key: string
  /** RFC 3339. */
  scheduled_time: string
  id: string
}

/** GET .../alarms: the target, the numbers and a page of pending alarms. */
export interface AlarmsPage {
  target: AlarmTarget | null
  stats: QueueStats | null
  items: PendingAlarm[]
  next: string
}

// ---------- Cron (docs/API.md "Cron") ----------

export type CronTargetKind = 'command' | 'http'
export type CronHttpMethod = 'POST' | 'GET'
export type CronTarget = { kind: 'command'; command: string[] } | { kind: 'http'; method: CronHttpMethod; path: string }
export type CronSource = 'ui' | 'berth.json' | 'vercel.json'
export type CronPausedReason = '' | 'capability_disabled' | 'disabled' | 'no_deployment' | 'stateful_volumes' | 'no_port' | 'service_paused'
export type CronRunStatus = 'queued' | 'running' | 'recovering' | 'result_unknown' | 'succeeded' | 'failed' | 'timed_out' | 'cancelled' | 'skipped'
export type CronTrigger = 'schedule' | 'catchup' | 'manual'

export interface CronRun {
  id: string
  job_id: string
  job_name: string
  service_id: string
  environment_id: string
  trigger: CronTrigger
  status: CronRunStatus
  scheduled_at?: string
  started_at?: string
  finished_at?: string
  duration_ms?: number | null
  exit_code?: number | null
  http_status?: number | null
  error?: string
  node_id?: string
  triggered_by?: string
  logs_pruned?: boolean
  execution_kind?: CronTargetKind
  deployment_id?: string
  timeout_seconds?: number
  cancel_requested?: boolean
}

export interface CronJob {
  id: string
  project_id: string
  service_id: string
  service_name: string
  name: string
  schedule: string
  target: CronTarget
  timeout_seconds: number
  previews: boolean
  enabled: boolean
  source: CronSource
  /** '' for UI jobs; the declaring environment for file jobs. */
  environment_id: string
  next_run_at?: string
  paused_reason: CronPausedReason
  last_run?: CronRun | null
  created_at: string
  updated_at: string
}

export interface CronJobInput {
  environment_id?: string
  service_id: string
  name: string
  schedule: string
  target: CronTarget
  timeout_seconds?: number
  previews?: boolean
  enabled?: boolean
}

/** One row of GET /platform/orgs, the admin UI's organization picker for `shared_org_ids`. */
export interface PlatformOrg {
  id: string
  name: string
  slug: string
  created_at: string
  /** Demo mode's sandbox limits are lifted for this organization. */
  demo_sandbox_exempt?: boolean
}
export interface PlatformOrgsList {
  items: PlatformOrg[]
  /** True once the list hit the server's safety cap; it is not paginated otherwise. */
  truncated?: boolean
}
export type DNSProvider = {
  id: string
  name: string
  kind: 'cloudflare' | 'route53' | 'digitalocean' | 'hetzner' | 'alidns' | 'tencentcloud' | 'baiducloud'
  configured: boolean
  updated_at: string
  /** List of DNS zones; only present for configured providers. */
  zones?: string[]
  /** When zones were last refreshed. */
  zones_at?: string
  /** "org" (owned by organization) or "platform" (provided by platform). */
  source?: 'org' | 'platform'
  /** Whether this is a platform provider shared with this organization. */
  shared?: boolean
  /** Organization IDs this provider is shared with (platform view only). */
  shared_org_ids?: string[]
}
export type ProjectCertificate = {
  id: string
  provider_id: string
  name: string
  status: CertStatus
  error: string
  attempts: number
  retry_at: string
  updated_at: string
  not_after?: string
  renew_after?: string
  /** Project ID if this certificate was requested from a project (legacy or for filtering). */
  project_id?: string
}
export type ProjectHTTPS = {
  scope?: 'platform' | 'org' | 'project'
  base_domain?: string
  default_provider_id?: string
  /** Whether this endpoint is deprecated (old project-scoped HTTPS). */
  deprecated?: boolean
  /** Database certificate configuration. */
  db_certificate?: PlatformCertState & { error?: string }
  providers: DNSProvider[]
  certificates: ProjectCertificate[]
}

/** Public certificate metadata. Only platform administrators can list all scopes. */
export interface CertificateRecord {
  id: string
  names: string[]
  scope: 'platform' | 'project'
  org_id?: string
  org_name?: string
  project_id?: string
  project_name?: string
  usages: ('platform' | 'preview' | 'service' | 'storage')[]
  status: CertStatus
  issuer?: string
  not_before?: string
  not_after?: string
  renew_after?: string
  updated_at?: string
  provider_name?: string
  attempts?: number
  error?: string
  retry_at?: string
  domains?: string[]
}

export type DatabaseRows = { columns: string[]; rows: string[][]; more: boolean; cursor?: string; objects: boolean }
/** `supported` is false when the node's agent is offline or too old to choose a database. */
export type DatabaseList = { databases: string[]; default: string; supported: boolean; more: boolean }
export type DatabaseQueryInput = { sql: string; database?: string; mode?: 'read' | 'write'; confirm_write?: boolean }
export type DatabaseQueryResult = { columns: string[]; rows: (string | null)[][]; affected_rows: number; truncated: boolean; duration_ms: number; mode: 'read' | 'write' }

export interface NodeCleanupSettings {
  enabled: boolean
  /** 0 is Sunday; an empty list runs daily. */
  weekdays: number[]
  hour: number
  minute: number
  keep_deployments: number
  build_cache: boolean
  build_cache_keep_gb: number
  stopped_containers: boolean
  temp_dirs: boolean
  /** Container log retention per service instance: days (1–365) and MB (1–10240). */
  log_days: number
  log_mb: number
}

export interface OrphanVolume {
  name: string
  size_bytes: number
  created_at: string
}

export interface NodeCleanupResult {
  node_id: string
  status: 'ok' | 'failed' | 'agent_too_old' | 'offline'
  started_at: string
  finished_at: string
  containers_removed: number
  images_removed: number
  image_bytes: number
  build_cache_bytes: number
  temp_dirs_removed: number
  temp_bytes: number
  log_files_removed: number
  log_bytes: number
  orphan_volumes: OrphanVolume[]
  warnings: string[]
  error?: string
}

export interface NodeEarlyCleanup {
  node_id: string
  started_at: string
  finished_at: string
  images_removed: number
  image_bytes: number
  error?: string
}

export interface NodeCleanupState {
  settings: NodeCleanupSettings
  running: boolean
  timezone: string
  results: NodeCleanupResult[]
  early_cleanups?: NodeEarlyCleanup[]
}
/** Storage page (System settings → Storage). Categories do not overlap; -1 bytes is unknown. */
export type StorageKind =
  | 'images_in_use' | 'images_unused' | 'images_dangling' | 'build_cache' | 'containers' | 'container_logs'
  | 'volumes_service' | 'volumes_orphaned' | 'volumes_platform' | 'temp' | 'other'
export interface StorageCategory { kind: StorageKind; bytes: number; reclaimable_bytes: number; count: number }
export interface NodeStorage {
  node_id: string
  /** measuring: the node's first measurement runs in the background. */
  status: 'ok' | 'failed' | 'agent_too_old' | 'offline' | 'measuring'
  error?: string
  /** A measurement runs in the background; the numbers are the previous one's. */
  refreshing: boolean
  /** The last refresh failed (retried after a minute, or on Measure again); numbers are older. */
  refresh_error?: string
  measured_at: string
  disk_path: string
  disk_total_bytes: number
  disk_used_bytes: number
  disk_free_bytes: number
  categories: StorageCategory[]
  orphan_volumes: OrphanVolume[]
  warnings: string[]
}
/** One service over all nodes. Names only for organizations the viewer belongs to. */
export interface ServiceStorage {
  org_id: string
  service_id: string
  nodes: string[]
  image_bytes: number
  volume_bytes: number
  log_bytes: number
  container_bytes: number
  reclaimable_bytes: number
  orphan_volume_bytes: number
  visible: boolean
  deleted: boolean
  org_name?: string
  service_name?: string
  project_id?: string
}
export interface SystemStorage {
  nodes: NodeStorage[]
  services: ServiceStorage[]
  log_days: number
  log_mb: number
  keep_deployments: number
  schedule: { enabled: boolean; weekdays: number[]; hour: number; minute: number; timezone: string }
  running: boolean
}
/** Preview or cleanup is chosen by the endpoint, never by the body. */
export interface StorageCleanupRequest {
  node_id?: string
  images?: boolean
  build_cache?: boolean
  logs?: boolean
  temp_dirs?: boolean
  org_id?: string
  service_id?: string
}
export interface StorageCleanupResult {
  node_id: string
  status: NodeStorage['status']
  error?: string
  images: number
  image_bytes: number
  build_cache_bytes: number
  log_files: number
  log_bytes: number
  temp_dirs: number
  temp_bytes: number
  warnings: string[]
}
export interface StorageCleanupView { dry_run: boolean; total_bytes: number; results: StorageCleanupResult[] }
export interface StorageVolumeResult { node_id: string; name: string; size_bytes: number; removed: boolean; dry_run: boolean }
export interface AccountPolicy { allow_registration: boolean }
export type MailProvider = 'resend' | 'smtp'
export type SMTPTLSMode = 'starttls' | 'implicit_tls' | 'none'
export interface SMTPSettings {
  host: string
  port: number
  tls_mode: SMTPTLSMode
  username: string
  password_set: boolean
  helo_host: string
}
export interface SMTPSettingsInput {
  host: string
  port: number
  tls_mode: SMTPTLSMode
  username: string
  password?: string
  helo_host?: string
}
export interface MailSettings {
  enabled: boolean
  provider: MailProvider
  from: string
  reply_to: string
  key_set: boolean
  smtp?: SMTPSettings
}
export interface MailSettingsInput {
  enabled: boolean
  provider: MailProvider
  from: string
  reply_to: string
  api_key?: string
  smtp?: SMTPSettingsInput
}

// CI/CD machine tokens (bmt_) and service deploy hooks (bdh_)
export type MachineTokenRole = 'viewer' | 'qa' | 'eng' | 'member'
export interface MachineToken {
  id: string
  org_id: string
  project_id: string
  project_name?: string
  name: string
  role: MachineTokenRole
  scopes: string[]
  allow_cidrs: string[]
  token_last4: string
  expires_at: string
  created_by: string
  created_by_email?: string
  created_at: string
  last_used_at: string | null
  revoked_at?: string | null
}
export interface MachineTokenCreateInput {
  name: string
  project_id?: string
  role: MachineTokenRole
  scopes: string[]
  allow_cidrs?: string[]
  expires_in_days: number
}
export interface MachineTokenCreated {
  token: MachineToken
  secret: string
}

export type DeployHookMode = 'rebuild' | 'redeploy' | 'pull_image'
export interface DeployHook {
  id: string
  org_id: string
  project_id: string
  service_id: string
  environment_id: string
  name: string
  mode: DeployHookMode
  allow_ref_override: boolean
  token_last4: string
  created_by: string
  created_by_email?: string
  created_at: string
  last_triggered_at: string | null
  trigger_count: number
}
export interface DeployHookCreateInput {
  name: string
  mode: DeployHookMode
  allow_ref_override?: boolean
}
export interface DeployHookCreated {
  hook: DeployHook
  token: string
  url: string
}

// Public status pages
export type StatusIncidentState = 'investigating' | 'identified' | 'monitoring' | 'resolved'
export type StatusIncidentImpact = 'none' | 'minor' | 'major' | 'critical'
export type StatusOverall = 'operational' | 'degraded' | 'partial_outage' | 'major_outage'
export interface StatusPage {
  id: string
  slug: string
  title: string
  description: string
  custom_domain: string
  enabled: boolean
  show_uptime_pct: boolean
  show_latency: boolean
  created_at: string
  updated_at: string
}
export interface StatusPageItem {
  id: string
  group_name: string
  display_name: string
  monitor_id: string
  sort_order: number
}
export interface StatusIncidentUpdate {
  id: string
  status: StatusIncidentState
  message: string
  created_by: string
  created_at: string
}
export interface StatusIncident {
  id: string
  page_id: string
  title: string
  status: StatusIncidentState
  impact: StatusIncidentImpact
  affected_item_ids: string[]
  created_by: string
  created_at: string
  updated_at: string
  resolved_at: string | null
  updates: StatusIncidentUpdate[]
}
export interface StatusPageDetail extends StatusPage {
  items: StatusPageItem[]
  incidents: StatusIncident[]
}
export interface StatusPageInput {
  slug?: string
  title?: string
  description?: string
  custom_domain?: string
  enabled?: boolean
  show_uptime_pct?: boolean
  show_latency?: boolean
}
export interface StatusPageItemInput {
  id?: string
  group_name: string
  display_name: string
  monitor_id: string
  sort_order: number
}
export interface StatusIncidentInput {
  title?: string
  status?: StatusIncidentState
  impact?: StatusIncidentImpact
  affected_item_ids?: string[]
  message?: string
}
export interface PublicStatusDay {
  day: string
  total: number
  ok: number
  degraded: number
  status: 'operational' | 'degraded' | 'down' | 'no_data'
  avg_latency_ms?: number
}
export interface PublicStatusItem {
  id: string
  display_name: string
  status: 'operational' | 'degraded' | 'down' | 'unknown'
  uptime_90d?: number
  avg_latency_ms?: number
  days: PublicStatusDay[]
}
export interface PublicStatusGroup {
  name: string
  items: PublicStatusItem[]
}
export interface PublicStatusIncidentUpdate {
  id: string
  status: StatusIncidentState
  message: string
  created_at: string
}
export interface PublicStatusIncident {
  id: string
  title: string
  status: StatusIncidentState
  impact: StatusIncidentImpact
  affected_item_ids: string[]
  created_at: string
  updated_at: string
  resolved_at: string | null
  updates: PublicStatusIncidentUpdate[]
}
export interface PublicStatusPage {
  slug: string
  title: string
  description: string
  overall_status: StatusOverall
  show_uptime_pct: boolean
  show_latency: boolean
  groups: PublicStatusGroup[]
  incidents: PublicStatusIncident[]
  generated_at: string
}
export interface Invitation { id: string; org_id: string; email: string; role: Role; access_scope?: AccessScope; project_grants?: ProjectGrant[]; status: 'pending' | 'expired'; created_at: string; expires_at: string }
export interface AccountLink { url: string; expires_at: string; delivery: 'sent' | 'failed' | 'not_requested' }
export interface InvitationInfo { email: string; role: Role; access_scope?: AccessScope; org_name: string; existing_user: boolean; expires_at: string }

// CLI sign-in (docs/API.md "CLI sign-in"): the consent page and the user's signed-in CLIs.
export type CliHighRiskTtl = '1h' | '24h' | '168h'
export interface CliScope { name: string; high_risk: boolean; step_up: boolean; platform_admin: boolean; default: boolean; read_only: boolean }
/** cli: the Berth CLI; metadata: an MCP client named by its client ID metadata document URL; registered: dynamically registered (unverified). */
export type CliClientKind = 'cli' | 'metadata' | 'registered'
export interface CliClientInfo {
  id: string
  name: string
  kind: CliClientKind
  /** False for registered clients: their name is whatever they said. */
  verified: boolean
  /** The client_id URL's host (metadata clients). */
  host?: string
  uri?: string
}
export interface CliAuthRequest {
  id: string
  kind: 'device' | 'browser'
  client_id: string
  /** Third-party clients bind the grant to the panel's /mcp URL. */
  resource?: string
  redirect_uri?: string
  /** Catalog scopes the CLI asked for. */
  scopes: string[]
  user_code?: string
  origin: { ip: string; user_agent: string; device_name: string }
  created_at: string
  expires_at: string
}
export interface CliAuthView {
  request: CliAuthRequest
  client_name: string
  client: CliClientInfo
  /** Where the browser returns after a decision (browser flows). */
  redirect_host?: string
  /** The whole catalog, in display order. */
  scopes: CliScope[]
  high_risk_ttls: CliHighRiskTtl[]
  platform_admin: boolean
  orgs: { id: string; slug: string; name: string; role: Role }[]
}
export interface CliApproval { orgs: string[]; scopes: string[]; high_risk_ttl?: CliHighRiskTtl; password?: string; device_name?: string }
export interface CliGrant {
  id: string
  client_id: string
  client_name: string
  client_kind: CliClientKind
  client_verified: boolean
  device_name: string
  scopes: string[]
  org_ids: string[]
  /** 'mcp' when the grant only works on /mcp; empty for the CLI. */
  resource?: string
  high_risk_expires_at: string | null
  created_at: string
  last_used_at: string | null
}

// Account security (passkeys, SSO, step-up). WebAuthn binary fields are base64url, no padding.
export type SsoProviderId = 'google' | 'oidc'
export interface PasskeyItem {
  id: string
  name: string
  rp_id: string
  transports: string[]
  backup_eligible: boolean
  backup_state: boolean
  created_at: string
  last_used_at?: string | null
}
export interface SsoIdentity { email: string; created_at: string; last_used_at?: string | null }
export interface AccountSso { id: SsoProviderId; name: string; enabled: boolean; linked: SsoIdentity | null }
/** The account's TOTP two-factor state (GET /account/security). */
export interface TwoFactorStatus {
  enabled: boolean
  /** An enrollment was started and not confirmed yet. */
  pending: boolean
  recovery_codes_remaining: number
  enabled_at: string | null
}
/** POST /account/two-factor/totp/start: the secret leaves the server only in this answer. */
export interface TotpEnrollment { secret: string; uri: string; issuer: string; account: string; digits: number; period: number }
/** A sign-in that needs a second step: no session yet (POST /auth/login, /auth/code/verify). */
export interface TwoFactorChallenge { two_factor_required: true; challenge: string; expires_in: number; methods: string[] }
export type SignInResult = { user: User } | TwoFactorChallenge
/** A user row of the platform's user list. */
export interface PlatformUser extends User { two_factor: boolean }
export interface AccountSecurity {
  email: string
  name: string
  password_set: boolean
  two_factor: TwoFactorStatus
  reauth_until: string | null
  step_up_window_seconds: number
  passkeys: { available: boolean; rp_id: string; items: PasskeyItem[] }
  sso: AccountSso[]
}
export interface SignInMethods {
  passkeys: boolean
  sso: { id: SsoProviderId; name: string }[]
  email_code?: boolean
  demo_mode?: boolean
  demo_ttl_seconds?: number
}

export interface DemoSweepReport {
  ran_at: string
  projects_deleted: number
  services_deleted: number
  sandboxes_deleted?: number
  node_cleanup_triggered: boolean
  warnings?: string[]
}

export interface DemoStatus {
  enabled: boolean
  initialized: boolean
  org_id?: string
  org_slug?: string
  org_name?: string
  user_id?: string
  user_email?: string
  ttl_seconds: number
  protected_projects: number
  temporary_projects: number
  temporary_services: number
  last_sweep?: DemoSweepReport
}
/** `{publicKey}` exactly as the server sent it; parsed by lib/webauthn. */
export interface WebAuthnOptions<P = Record<string, unknown>> { publicKey: P; mediation?: 'conditional' }
export interface WebAuthnFlow<P = Record<string, unknown>> { flow: string; options: WebAuthnOptions<P> }
export interface SsoProviderView {
  id: SsoProviderId
  enabled: boolean
  issuer: string
  client_id: string
  display_name: string
  scopes: string[] | null
  secret_set: boolean
  secret_last4: string
  updated_at?: string
}
export interface PlatformSso { providers: SsoProviderView[]; callback_urls: Partial<Record<SsoProviderId, string>> }
export interface SsoProviderInput {
  enabled: boolean
  client_id: string
  /** Omit to keep the saved secret; "" clears it. */
  client_secret?: string
  issuer?: string
  display_name?: string
  scopes?: string[]
}

// ---------- Runtime log history and log drains (docs/API.md "Logs search", "Log drains") ----------

export interface LogRetention {
  enabled: boolean
  days: number
  service_max_bytes: number
  org_max_bytes: number
}

export type LogStream = 'stdout' | 'stderr'
/** `[start, end)` in UTF-16 code units (JS string indexes). */
export type LogMatch = [number, number]

export interface RuntimeLogHit {
  id: number
  at: string
  service_id: string
  environment_id: string
  deployment_id: string
  instance_id: string
  node_id: string
  stderr: boolean
  stream: LogStream
  line: string
  /** Written by the panel itself (e.g. a dropped-lines notice), never by the container. */
  system: boolean
  matches?: LogMatch[]
}

export interface BuildLogHit {
  deployment_id: string
  line_no: number
  at: string
  line: string
  matches?: LogMatch[]
}

export interface LogSearchPage<T> {
  items: T[]
  next: string
  scanned: number
  partial: boolean
  retention_days: number
}

export interface LogContext {
  items: RuntimeLogHit[]
  anchor: number
}

export type LogDrainProtocol = 'http' | 'grpc'
export type LogDrainErrorClass =
  | 'blocked' | 'dns' | 'tls' | 'timeout' | 'network' | 'auth' | 'rate_limited'
  | 'unavailable' | 'rejected' | 'server_error' | 'partial'

export interface LogDrainStatus {
  /** Absent when never (the client maps Go's zero time to undefined). */
  last_success_at?: string
  last_error_at?: string
  last_error_class?: LogDrainErrorClass | ''
  sent: number
  dropped: number
  failed: number
  queued: number
}

export interface LogDrain {
  id: string
  name: string
  protocol: LogDrainProtocol
  endpoint: string
  headers: { name: string; last4: string }[]
  project_ids: string[]
  include_build_logs: boolean
  enabled: boolean
  created_by?: string
  created_at?: string
  updated_at?: string
  status: LogDrainStatus
}

export interface LogDrainInput {
  name: string
  protocol: LogDrainProtocol
  endpoint: string
  /** On update a header without `value` keeps its saved value. */
  headers: { name: string; value?: string }[]
  project_ids: string[]
  include_build_logs: boolean
  enabled?: boolean
}

export type LogDrainTestResult = { ok: true } | { ok: false; error_class: LogDrainErrorClass; status_code?: number }

/** One DNS record to create (expected) or that resolvers returned (found); `name` is relative
 * to the registrable domain (`@` at the apex). Targets from domain-dns-targets have `name: ""`. */
export interface DomainDNSRecord {
  type: 'A' | 'AAAA' | 'CNAME'; name: string; value: string; node?: string
  /** The ingress node's region and how it relates to where the service runs (targets only). */
  region?: string
  placement?: 'local' | 'region' | 'remote' | ''
}
export type DomainDNSStatus = 'verifying' | 'not_found' | 'invalid' | 'proxy_blocked' | 'valid' | 'proxied' | 'error' | 'exempt'
export type DomainDNSReason = 'nxdomain' | 'no_records' | 'cname_dangling' | 'mismatch' | 'no_ingress' | 'lookup_failed' | 'challenge_blocked' | 'https_redirect' | 'unreachable' | 'wrong_response'
/** Last DNS verification of a custom hostname (docs/API.md "Domains"). */
export interface DomainDNS {
  status: DomainDNSStatus
  reason?: DomainDNSReason
  verification?: 'direct' | 'cname' | 'http_probe' | 'proxy' | 'dns01'
  /** English explanation from the server. */
  message: string
  apex: boolean
  /** The server encodes empty lists as null. */
  expected: DomainDNSRecord[] | null
  found: DomainDNSRecord[] | null
  warnings?: { code: string; message: string }[]
  checked_at: string
  next_check_at: string
}

export type DomainDNSAutoStatus = 'off' | 'no_provider' | 'ambiguous' | 'pending' | 'created' | 'existing' | 'conflict' | 'no_permission' | 'failed'
/** Automatic DNS records through the org's own DNS provider (docs/API.md "Domains"). */
export interface DomainDNSAuto {
  off?: boolean
  status: DomainDNSAutoStatus
  /** no_permission: the credentials may not edit records / cannot see the zone at all. */
  reason?: 'edit' | 'zone'
  provider_id?: string
  provider_name?: string
  /** More kinds may be added; unknown ones get a generic hint. */
  provider_kind?: 'cloudflare' | 'route53' | 'digitalocean' | 'hetzner' | 'alidns' | 'tencentcloud' | 'baiducloud' | (string & {})
  zone?: string
  records?: DomainDNSRecord[]
  conflicts?: DomainDNSRecord[]
  message?: string
  updated_at: string
  verified_at?: string
}

/** Org variable metadata: never the value (docs/API.md "Org variables"). */
export interface OrgVariable {
  id: string
  key: string
  last4: string
  build_time: boolean
  production: boolean
  previews: boolean
  project_ids: string[]
  service_ids: string[]
  updated_at: string
  updated_by?: string
}

export interface OrgVariableInput {
  key?: string
  value?: string
  build_time?: boolean
  production?: boolean
  previews?: boolean
  project_ids?: string[]
  service_ids?: string[]
}

/** One (service, environment) an org variable reaches. */
export interface OrgVariableTarget {
  service_id: string
  service_name: string
  project_id: string
  project_name: string
  environment_id: string
  environment_name: string
  environment_kind: 'production' | 'preview'
  live: boolean
  overridden_by?: 'service' | 'environment'
}

export interface OrgVariableWrite {
  variable: OrgVariable
  affected: OrgVariableTarget[]
}

export interface InheritedVariable extends OrgVariable {
  overridden_by?: 'service' | 'environment'
}

// ---------- Release controls ----------

export type FreezeKind = 'once' | 'weekly'

export interface FreezeWindow {
  name: string
  kind: FreezeKind
  /** kind once: RFC3339 instants. */
  start?: string
  end?: string
  /** kind weekly: days 0 = Sunday .. 6, times "HH:MM" in `timezone` (an IANA zone). The API omits a day 0. */
  start_day?: number
  start_time?: string
  end_day?: number
  end_time?: string
  timezone?: string
}

export type ReleaseRole = 'owner' | 'eng' | 'qa'

export interface ReleasePolicy {
  project_id?: string
  deployers: 'member' | 'owner' | 'eng' | 'qa'
  deployer_roles?: ReleaseRole[]
  required_approvals: number
  approvers: 'owner' | 'member' | 'eng' | 'qa'
  approver_roles?: ReleaseRole[]
  /** Default false: whoever may approve can approve their own release. */
  forbid_self_approval: boolean
  rollback_needs_approval: boolean
  approval_timeout_hours: number
  freezes: FreezeWindow[]
  updated_by?: string
  updated_at: string
}

/** What a PUT sends: only the settable fields. The server owns the stamps and the scope ids. */
export type ReleasePolicyBody = Pick<
  ReleasePolicy,
  'deployers' | 'deployer_roles' | 'required_approvals' | 'approvers' | 'approver_roles' | 'forbid_self_approval' | 'rollback_needs_approval' | 'approval_timeout_hours' | 'freezes'
>

export interface FrozenState {
  name: string
  until: string
}

export interface OrgReleasePolicyView {
  policy: ReleasePolicy | null
  frozen: FrozenState | null
}

export interface ProjectReleasePolicyView {
  policy: ReleasePolicy | null
  effective: ReleasePolicy | null
  source: 'project' | 'org' | 'none'
  frozen: FrozenState | null
}

export interface Approval {
  user_id: string
  user_name?: string
  decision: 'approved' | 'rejected'
  comment?: string
  at: string
}

export interface ApprovalsView {
  required: number
  approved: number
  approvals: Approval[]
  can_approve: boolean
  /** Why the current user cannot decide. */
  reason?: string
}

// ---------- Point-in-time recovery (PostgreSQL) ----------
export type PitrStatus = 'disabled' | 'starting' | 'streaming' | 'retrying' | 'failed'
export type PitrBaseStatus = 'running' | 'succeeded' | 'failed' | 'expired'
export type PitrRestoreStatus = 'preparing' | 'deploying' | 'replaying' | 'finalizing' | 'succeeded' | 'failed'

export interface PitrRange {
  from: string
  to: string
}
export interface PitrGap extends PitrRange {
  id: string
  timeline: number
  from_lsn: string
  to_lsn: string
  reason: string
  detected_at: string
}
export interface PitrBase {
  id: string
  status: PitrBaseStatus
  trigger: 'enable' | 'scheduled' | 'manual' | 'gap'
  size_bytes: number
  started_at: string
  finished_at?: string
  error?: string
  start_lsn: string
  timeline: number
  server_version: string
}
export interface PitrRestore {
  id: string
  source_service_id: string
  new_service_id: string
  target_time: string
  status: PitrRestoreStatus
  replayed_until?: string | null
  error?: string
  created_at: string
  finished_at?: string | null
}
export interface PitrView {
  service_id: string
  environment_id: string
  enabled: boolean
  window_days: number
  status: PitrStatus
  status_detail?: string
  lag_bytes: number
  lag_seconds: number
  recoverable_until?: string | null
  ranges: PitrRange[]
  gaps: PitrGap[]
  storage_bytes: number
  reported_at?: string
  bases: PitrBase[]
  restores: PitrRestore[]
}

export type PublicPortProtocol = 'tcp' | 'udp'
export type PublicPortMode = 'direct' | 'forwarded'

export interface PublicPortInput {
  id?: string
  container_port: number
  protocol: PublicPortProtocol
  host_port: number
  mode: PublicPortMode
  allow_cidrs: string[]
  proxy_protocol?: boolean
  listener_node_id?: string
  rate_limit_pps?: number
}

export interface PublicPortView {
  id: string
  container_port: number
  protocol: PublicPortProtocol
  requested_port: number
  host_port: number
  mode: PublicPortMode
  allow_cidrs: string[]
  open_to_all: boolean
  proxy_protocol: boolean
  listener_node_id?: string
  rate_limit_pps?: number
  host?: string
  host_source?: string
  address?: string
  dns_address?: string
  state: string
  reason?: string
  allowlist_enforced?: boolean
  allowlist_error?: string
  allowlist_error_code?: string
}

export interface PublicPortNodeOption {
  node_id: string
  name: string
  region?: string
  host?: string
  ingress: boolean
  proxy_protocol: boolean
}

export interface PublicPortClosing {
  protocol: PublicPortProtocol
  host_port: number
}

export interface ServicePublicPortsResponse {
  available: boolean
  unavailable_reason?: string
  ports: PublicPortView[]
  closing_ports: PublicPortClosing[]
  dns_host?: string
  auto_min: number
  auto_max: number
  allowed_custom_public_ports: string
  default_udp_rate_limit_pps: number
  max_per_service: number
  org_used: number
  org_limit: number
  listener_nodes: PublicPortNodeOption[]
  redeploy_queued?: boolean
  warnings: string[]
}

export interface PlatformPublicPortsSettings {
  allowed_custom_public_ports: string
  default_udp_rate_limit_pps: number
  auto_min: number
  auto_max: number
  reserved_ports: number[]
}

// ---------- Isolated Sandboxes ----------

export type SandboxStatus =
  | 'creating'
  | 'running'
  | 'stopping'
  | 'stopped'
  | 'starting'
  | 'pausing'
  | 'paused'
  | 'resuming'
  | 'expired'
  | 'failed'
export type SandboxNetworkMode = 'isolated' | 'internet' | 'allowlist'
export type SandboxRuntimeMode = 'runsc' | 'standard'
export type SandboxRootfsMode = 'readonly' | 'writable'
export type SandboxStorageMode = 'tmpfs' | 'volume'
export type SandboxWorkspaceMode = 'workspace-write' | 'read-only'
export type SandboxLifecycleMode = 'ephemeral' | 'persistent'
export type SandboxIdleAction = 'kill' | 'stop' | 'pause'

export interface SandboxEgressSecretInput {
  name: string
  target_base_url: string
  header_name: string
  header_prefix?: string
  secret_value: string
  env_base_url?: string
  env_placeholder?: string
}

export interface SandboxEgressSecretMeta {
  name: string
  target_base_url: string
  header_name: string
  header_prefix?: string
  env_base_url?: string
  env_placeholder?: string
  last4: string
}

export interface SandboxTokenIssueInput {
  capabilities?: string[]
  ttl_seconds?: number
  external_user_id?: string
}

export interface SandboxTokenIssueResponse {
  token: string
  jti: string
  expires_at: string
  capabilities: string[]
  epoch: number
  data_url?: string
  fallback_url: string
}

export interface SandboxResumeResponse {
  sandbox: Sandbox
  restored_mode: 'memory' | 'cold_start' | string
}

export interface SandboxProcess {
  id: string
  tag?: string
  cmd_summary: string
  status: string
  exit_code: number
  started_at: string
  exited_at?: string
}

export interface SandboxProcessStartInput {
  cmd?: string
  argv?: string[]
  cwd?: string
  tag?: string
}

export interface SandboxUsageQuery {
  granularity?: 'hour' | 'day'
  group_by?: 'org' | 'project' | 'external_user' | 'template' | 'sandbox'
  from?: string
  to?: string
  project_id?: string
  external_user_id?: string
  template?: string
}

export interface SandboxUsageBucket {
  bucket?: string
  project_id?: string
  external_user_id?: string
  template?: string
  sandbox_id?: string
  active_seconds: number
  paused_seconds: number
  stopped_seconds: number
  vcpu_seconds: number
  cpu_core_seconds: number
  memory_gib_seconds: number
  storage_gib_hours: number
  net_rx_bytes: number
  net_tx_bytes: number
  data_rx_bytes: number
  data_tx_bytes: number
  exec_count: number
}

export interface SandboxUsageResponse {
  granularity: string
  group_by: string
  items: SandboxUsageBucket[]
}

export interface SandboxEnvMeta {
  key: string
  last4: string
}

export interface SandboxPreviewPort {
  container_port: number
  host_port?: number
  backend_addr?: string
  hostname: string
  protected: boolean
  created_at: string
}

export interface SandboxLiveUsage {
  cpu_milli: number
  memory_mb: number
  net_rx_bytes?: number
  net_tx_bytes?: number
  sampled_at?: string
}

export interface SandboxMountUsage {
  path: string
  label: string
  fstype: string
  read_only: boolean
  used_bytes: number
  limit_bytes: number
}

export interface SandboxStats {
  cpu_milli: number
  memory_mb: number
  net_rx_bytes?: number
  net_tx_bytes?: number
  sampled_at?: string
  mounts: SandboxMountUsage[]
}

export interface Sandbox {
  id: string
  org_id: string
  project_id?: string
  created_by?: string
  name?: string
  template?: string
  image: string
  registry_credential_id?: string
  node_id?: string
  container_id?: string
  status: SandboxStatus
  cpu_milli: number
  memory_mb: number
  disk_mb: number
  pids_limit: number
  network_mode: SandboxNetworkMode
  egress_allowlist?: string[]
  runtime_mode: SandboxRuntimeMode
  rootfs_mode: SandboxRootfsMode
  storage_mode?: SandboxStorageMode
  workspace_mode?: SandboxWorkspaceMode
  lifecycle_mode?: SandboxLifecycleMode
  idle_action?: SandboxIdleAction
  volume_name?: string
  external_user_id?: string
  token_epoch?: number
  checkpoint_state?: string
  checkpoint_id?: string
  checkpoint_size_bytes?: number
  env: SandboxEnvMeta[]
  egress_secrets?: SandboxEgressSecretMeta[]
  preview_ports?: SandboxPreviewPort[]
  startup?: SandboxStartup
  from_snapshot_id?: string
  idle_timeout_seconds: number
  last_activity_at: string
  expires_at: string
  hard_expires_at?: string
  error?: string
  usage?: SandboxLiveUsage
  data_url?: string
  created_at: string
  stopped_at?: string
}

export interface SandboxTemplate {
  key: string
  name: string
  description: string
  category?: string
  image: string
  default_cpu_milli: number
  default_memory_mb: number
  default_disk_mb: number
  default_network_mode?: SandboxNetworkMode
  default_egress_allowlist?: string[]
  recommended_env_keys?: string[]
  default_storage_mode?: SandboxStorageMode
  default_lifecycle_mode?: SandboxLifecycleMode
  architectures?: string[]
  default_startup?: SandboxStartupInput
}

export type SandboxRestartPolicy = 'always' | 'on-failure' | 'never'

export interface SandboxStartupInput {
  argv: string[]
  cwd?: string
  env?: Record<string, string>
  restart?: SandboxRestartPolicy
}

export interface SandboxStartupStatus {
  state: 'running' | 'backoff' | 'exited' | 'killed' | 'stopped' | 'unknown'
  exit_code?: number
  restart_count: number
  started_at?: string
  exited_at?: string
  next_restart_at?: string
}

export interface SandboxStartup {
  argv: string[]
  cwd: string
  env?: SandboxEnvMeta[]
  restart: SandboxRestartPolicy
  /** Only on GET of one sandbox. */
  status?: SandboxStartupStatus
}

/** PATCH of a stopped volume sandbox; at most one of image, template and template_id. */
export interface SandboxUpdateInput {
  image?: string
  template?: string
  template_id?: string
  registry_credential_id?: string
}

export interface CustomSandboxTemplate {
  id: string
  org_id: string
  created_by?: string
  name: string
  description?: string
  image: string
  registry_credential_id?: string
  cpu_milli: number
  memory_mb: number
  disk_mb: number
  pids_limit: number
  network_mode: SandboxNetworkMode
  egress_allowlist?: string[]
  runtime_mode: SandboxRuntimeMode
  rootfs_mode: SandboxRootfsMode
  idle_timeout_seconds: number
  env: SandboxEnvMeta[]
  created_at: string
  updated_at: string
}

export interface CustomSandboxTemplateInput {
  name: string
  description?: string
  image: string
  registry_credential_id?: string
  cpu_milli?: number
  memory_mb?: number
  disk_mb?: number
  pids_limit?: number
  network_mode?: SandboxNetworkMode
  egress_allowlist?: string[]
  runtime_mode?: SandboxRuntimeMode
  rootfs_mode?: SandboxRootfsMode
  idle_timeout_seconds?: number
  env?: Record<string, string>
}

export type CustomSandboxTemplateUpdate = Partial<CustomSandboxTemplateInput>

export interface SandboxDefaults {
  cpu_milli?: number
  memory_mb?: number
  disk_mb?: number
  pids_limit?: number
  idle_timeout_seconds?: number
  hard_lifetime_seconds?: number
  max_preview_ports?: number
  max_file_bytes?: number
  allow_standard_runtime?: boolean
  max_cpu_milli?: number
  max_memory_mb?: number
  max_disk_mb?: number
}

export interface SandboxTemplatesResponse {
  items: SandboxTemplate[]
  custom_templates?: CustomSandboxTemplate[]
  next: string
  defaults?: SandboxDefaults
}

export interface SandboxCreateInput {
  name?: string
  template?: string
  template_id?: string
  image?: string
  registry_credential_id?: string
  node_id?: string
  cpu_milli?: number
  memory_mb?: number
  disk_mb?: number
  pids_limit?: number
  network_mode?: SandboxNetworkMode
  egress_allowlist?: string[]
  runtime_mode?: SandboxRuntimeMode
  rootfs_mode?: SandboxRootfsMode
  storage_mode?: SandboxStorageMode
  workspace_mode?: SandboxWorkspaceMode
  lifecycle_mode?: SandboxLifecycleMode
  idle_action?: SandboxIdleAction
  external_user_id?: string
  env?: Record<string, string>
  egress_secrets?: SandboxEgressSecretInput[]
  idle_timeout_seconds?: number
  from_snapshot_id?: string
  startup?: SandboxStartupInput
}

export interface SandboxExecInput {
  argv?: string[]
  cmd?: string
  cwd?: string
  env?: Record<string, string>
  stdin?: string
  timeout_ms?: number
  max_output_bytes?: number
}

export interface SandboxExecResult {
  stdout: string
  stderr: string
  exit_code: number
  duration_ms: number
  timed_out: boolean
  truncated: boolean
  error_code?: string
  error_message?: string
}

export interface SandboxFileEntry {
  name: string
  path: string
  is_dir: boolean
  size: number
  mode: string
  mod_time?: string
}

export interface SandboxFileListResponse {
  path: string
  entries: SandboxFileEntry[]
  truncated?: boolean
}

export interface SandboxFileReadResponse {
  path: string
  content: string
  encoding: 'utf8' | 'base64'
  size: number
  truncated?: boolean
}

export interface SandboxFileWriteInput {
  path: string
  content: string
  encoding?: 'utf8' | 'base64'
  mode?: string
}

export interface SandboxFileWriteResponse {
  path: string
  size: number
}

export interface SandboxExposePortInput {
  container_port: number
  protected: boolean
}

export interface SandboxExposePortResponse {
  port: SandboxPreviewPort
  url: string
  /** Returned once on creation when protected; keep only in ephemeral component state. */
  access_token?: string
}

export interface SandboxSnapshot {
  id: string
  org_id: string
  sandbox_id?: string
  name: string
  template?: string
  image: string
  storage_key: string
  sha256?: string
  size_bytes: number
  created_by?: string
  created_at: string
}

export interface SandboxPlatformSettings {
  allow_standard_runtime: boolean
  prepull_templates?: string[]
  warm_pool?: Record<string, number>
}

// ---------- Unified Cloud Compute & GitHub Actions Runners ----------

export type CloudProviderKind = 'gcp' | 'vultr' | 'aws' | 'hetzner' | 'oci'
export type BootstrapMode = 'berth_node' | 'standalone_runner'
export type BillingUnit = 'second' | 'hour'
export type ReusePolicy = 'ephemeral_vm' | 'same_org_hourly'
export type MachineState = 'intent' | 'creating' | 'booting' | 'ready' | 'draining' | 'deleting' | 'deleted' | 'failed'

export interface CloudProvider {
  id: string
  name: string
  kind: CloudProviderKind
  config_json?: string
  credentials_last4: string
  max_instances: number
  max_creates_per_hour: number
  enabled: boolean
  last_validated_at?: string
  last_error?: string
  created_at: string
  updated_at: string
}

export interface CloudProviderInput {
  name: string
  kind: CloudProviderKind
  config_json?: string
  credentials: string
  max_instances?: number
  max_creates_per_hour?: number
  enabled?: boolean
}

export interface CloudProviderPatch {
  name?: string
  config_json?: string
  credentials?: string
  max_instances?: number
  max_creates_per_hour?: number
  enabled?: boolean
}

export interface CloudRegionOption {
  id: string
  name: string
}

export interface CloudInstanceTypeOption {
  id: string
  name: string
  vcpus: number
  memory_mb: number
  arch?: string
  hourly_cost_cents?: number
}

export interface MachinePoolRoles {
  worker: boolean
  builder: boolean
  runner: boolean
  sandbox: boolean
}

export interface MachinePool {
  id: string
  name: string
  provider_id: string
  bootstrap_mode: BootstrapMode
  roles: MachinePoolRoles
  region: string
  arch: 'amd64' | 'arm64'
  instance_type: string
  image_ref?: string
  spot: boolean
  billing_unit: BillingUnit
  cost_tier: number
  hourly_cost_cents: number
  min_instances: number
  max_instances: number
  idle_ttl_seconds: number
  max_lifetime_seconds: number
  boot_timeout_seconds: number
  reuse_policy: ReusePolicy
  provider_config_json?: string
  enabled: boolean
  created_at: string
  updated_at: string
}

export interface MachinePoolInput {
  name: string
  provider_id: string
  bootstrap_mode: BootstrapMode
  roles: MachinePoolRoles
  region: string
  arch: 'amd64' | 'arm64'
  instance_type: string
  image_ref?: string
  spot?: boolean
  billing_unit?: BillingUnit
  cost_tier?: number
  hourly_cost_cents?: number
  min_instances?: number
  max_instances?: number
  idle_ttl_seconds?: number
  max_lifetime_seconds?: number
  boot_timeout_seconds?: number
  reuse_policy?: ReusePolicy
  provider_config_json?: string
  enabled?: boolean
}

export interface MachineInstance {
  id: string
  pool_id: string
  provider_id: string
  provider_instance_id?: string
  node_id?: string
  name: string
  region: string
  arch: string
  public_ip?: string
  state: MachineState
  bootstrap_mode: BootstrapMode
  reuse_policy: ReusePolicy
  bound_org_id?: string
  hourly_cost_cents: number
  jobs_completed: number
  created_at: string
  ready_at?: string
  last_active_at?: string
  expires_at?: string
  deleted_at?: string
  last_error?: string
}

export interface CloudKillSwitch {
  paused: boolean
  reason?: string
  updated_by?: string
  updated_at?: string
}

export type RunnerExecutionMode = 'auto' | 'sandbox' | 'dedicated_ci' | 'vm'
export type RunnerJobStatus = 'queued' | 'provisioning' | 'running' | 'completed' | 'failed' | 'cancelled' | 'rejected'

export interface RunnerProfile {
  id: string
  org_id: string
  name: string
  match_labels: string[]
  pool_ids?: string[]
  execution_mode: RunnerExecutionMode
  require_docker: boolean
  image?: string
  arch?: '' | 'amd64' | 'arm64'
  cpu_milli: number
  memory_mb: number
  timeout_minutes: number
  allow_public_repos: boolean
  allow_fork_prs: boolean
  cache_enabled: boolean
  enabled: boolean
  created_at: string
  updated_at: string
}

export interface RunnerProfileInput {
  name: string
  match_labels: string[]
  pool_ids?: string[]
  execution_mode?: RunnerExecutionMode
  require_docker?: boolean
  image?: string
  arch?: '' | 'amd64' | 'arm64'
  cpu_milli?: number
  memory_mb?: number
  timeout_minutes?: number
  allow_public_repos?: boolean
  allow_fork_prs?: boolean
  cache_enabled?: boolean
  enabled?: boolean
}

export interface RunnerJob {
  id: string
  org_id: string
  profile_id: string
  github_installation_id: number
  github_repo_id: number
  github_repo_full_name: string
  github_run_id: number
  github_job_id: number
  head_sha?: string
  is_private: boolean
  is_fork_pr: boolean
  is_pr?: boolean
  labels: string[]
  status: RunnerJobStatus
  execution_mode: RunnerExecutionMode
  tier_used?: string
  node_id?: string
  machine_id?: string
  lease_id?: string
  container_id?: string
  error?: string
  queued_at: string
  started_at?: string
  finished_at?: string
  billable_seconds: number
}

export type ColdArchiveMode = 'off' | 'local' | 's3' | 's3_only'
export type ColdArchiveEncryption = 'encrypted' | 'plaintext'
export type ColdArchiveOverflowPolicy = 'fifo_with_alert' | 'pause_prune'

export interface TelemetryColdS3Config {
  endpoint: string
  region: string
  bucket: string
  prefix: string
  force_path_style: boolean
  credentials_configured?: boolean
  access_key_last4?: string
}

export interface TelemetryColdArchiveConfig {
  mode: ColdArchiveMode
  datasets: string[]
  retention_days: number
  max_local_mb_per_org: number
  encryption: ColdArchiveEncryption
  overflow_policy: ColdArchiveOverflowPolicy
  s3: TelemetryColdS3Config
}

export type ColdArchiveDataset = 'otel-traces' | 'waf-events' | 'edge-events'

export interface TelemetryRawIngestConfig {
  enabled: boolean
  flush_interval_seconds: number
  flush_max_rows: number
  max_buffer_mb_per_node: number
  compaction_enabled: boolean
  compaction_min_parts: number
  compaction_target_mb: number
}

export interface TelemetryDuckDBConfig {
  enabled: boolean
  memory_limit_mb: number
  threads: number
  timeout_seconds: number
  max_scan_mb: number
}

export interface DuckDBBinaryStatus {
  installed: boolean
  version: string
  source?: 'override' | 'managed' | 'system' | string
  path?: string
  platform: string
  supported_platform: boolean
  expected_sha256?: string
  download_url?: string
}

export interface TelemetryPlatformSettings {
  edge_hot_days: number
  edge_warm_days: number
  edge_hll_precision?: 10 | 12 | 14 | number
  metrics_1h_days: number
  metrics_warm_days: number
  otel_warm_days: number
  waf_warm_days: number
  warm_max_mb_per_org: number
  cold_archive: TelemetryColdArchiveConfig
  raw_ingest?: TelemetryRawIngestConfig
  duckdb_query?: TelemetryDuckDBConfig
}

export interface TelemetryPlatformPutInput extends TelemetryPlatformSettings {
  s3_access_key?: string
  s3_secret_key?: string
  s3_session_token?: string
  clear_s3_credentials?: boolean
}

export interface TelemetryOrgUsage {
  org_id: string
  org_slug: string
  hot_bytes: number
  warm_bytes: number
  warm_years: number[]
  otel_warm_bytes: number
  cold_local_bytes: number
  cold_remote_bytes: number
  cold_partitions: number
  total_bytes: number
}

export interface TelemetryPlatformView {
  settings: TelemetryPlatformSettings
  system_hot_bytes: number
  system_warm_bytes: number
  system_warm_years?: number[]
  migrated_from_db: boolean
  org_storage: TelemetryOrgUsage[]
  duckdb?: DuckDBBinaryStatus
}

export interface ColdArchivePartition {
  org_id: string
  org_slug: string
  dataset: string
  day_utc: string
  part: string
  encrypted: boolean
  compacted?: boolean
  row_count: number
  size_bytes: number
  sha256: string
  min_time: string
  max_time: string
  local_present: boolean
  remote_key?: string
  remote_synced: boolean
  created_at: string
}

export interface ColdArchiveCompactionReport {
  org_slug?: string
  groups_compacted: number
  source_parts_merged: number
  compacted_parts_written: number
  rows_compacted: number
  bytes_before: number
  bytes_after: number
}

export type DuckQueryMode = 'summary' | 'timeseries' | 'breakdown' | 'rows'

export interface DuckQueryFilters {
  host?: string
  method?: string
  path_prefix?: string
  route_key?: string
  traffic_class?: string
  action?: string
  status_class?: '' | '2xx' | '3xx' | '4xx' | '5xx'
  status_code?: number
  min_duration_ms?: number
  request_id?: string
  trace_id?: string
  only_errors?: boolean
}

export interface DuckQueryRequest {
  dataset: ColdArchiveDataset
  from?: string
  to?: string
  mode?: DuckQueryMode
  service_id?: string
  environment_id?: string
  project_id?: string
  group_by?: string
  bucket?: 'auto' | '1m' | '5m' | '1h' | '1d'
  filters?: DuckQueryFilters
  limit?: number
  offset?: number
}

export interface DuckQueryResult {
  dataset: ColdArchiveDataset
  mode: DuckQueryMode
  from: string
  to: string
  bucket_seconds?: number
  group_by?: string
  partitions_scanned: number
  bytes_scanned: number
  rows_scanned: number
  execution_ms: number
  rows: Record<string, unknown>[]
  truncated?: boolean
}

export interface WAFDailyStat {
  day: string
  project_id: string
  service_id: string
  environment_id: string
  action: string
  rule_id: number
  count: number
}

export interface WAFTrendResponse {
  range: string
  from: string
  to: string
  items: WAFDailyStat[]
}

// ---- Feature Flags (Project + Platform) ----

export type FlagStatus = 'off' | 'running' | 'completed'

export type FlagReason = 'off' | 'completed' | 'override' | 'internal' | 'rule' | 'rollout' | 'default' | 'not_found'

export type FlagOperator = 'eq' | 'neq' | 'in' | 'not_in' | 'contains' | 'prefix' | 'suffix'

export interface FlagCondition {
  attribute: string
  op: FlagOperator
  values: string[]
}

export interface FlagRule {
  id: string
  description?: string
  conditions: FlagCondition[]
  variant?: string
  percentage?: number | null
}

export interface FeatureFlag {
  key: string
  name?: string
  description?: string
  status: FlagStatus
  percentage: number
  variants?: Record<string, number>
  payloads?: Record<string, unknown>
  salt?: string
  overrides?: Record<string, string>
  internal_variant?: string
  rules?: FlagRule[]
  holdout_required?: boolean
  client_exposed?: boolean
  updated_at?: string
  updated_by?: string
}

export interface ProjectFlagsDocument {
  environment_id: string
  version: number
  digest: string
  flags: FeatureFlag[]
  size: number
  updated_at: string
  updated_by: string
  updated_by_email: string
  warnings: ConfigWarning[]
}

export interface ProjectFlagVersion {
  version: number
  digest: string
  size: number
  created_at: string
  created_by: string
  created_by_email: string
}

export interface ProjectFlagVersionDetail extends ProjectFlagVersion {
  flags?: FeatureFlag[]
}

export interface FlagEvalResult {
  key: string
  enabled: boolean
  variant: string
  value?: unknown
  reason: FlagReason
  rule_id?: string
}

export interface ProjectFlagsEvalResponse {
  version: number
  digest: string
  flags: Record<string, FlagEvalResult>
}

export interface OrgEffectiveFeatureFlags {
  org_id: string
  feature_flags: string[]
  flags: Record<string, FlagEvalResult>
}

export interface PlatformFeatureFlag {
  key: string
  name: string
  description: string
  status: FlagStatus
  percentage: number
  variants?: Record<string, number>
  payloads?: Record<string, unknown>
  salt: string
  allow_internal: boolean
  internal_access: boolean | null
  internal_variant?: string
  holdout_required: boolean
  rules?: FlagRule[]
  is_catalog: boolean
  org_count: number
  updated_at?: string
  updated_by?: string
}

export interface PlatformFeatureFlagInput {
  key?: string
  name?: string
  description?: string
  status?: FlagStatus
  percentage?: number
  variants?: Record<string, number>
  payloads?: Record<string, unknown>
  allow_internal?: boolean
  internal_access?: boolean
  internal_variant?: string
  holdout_required?: boolean
  rules?: FlagRule[]
  rotate_salt?: boolean
}

export interface OrgFeatureFlagWithOrg {
  org_id: string
  flag_key: string
  variant: string
  org_slug: string
  org_name: string
  created_at: string
  created_by?: string
}

export interface OrgFlagAssignment {
  key: string
  variant?: string
}

export interface OrgPlatformFlagsView {
  org_id: string
  org_slug?: string
  org_name?: string
  explicit_flags: OrgFlagAssignment[]
  feature_flags: string[]
  effective_flags: Record<string, FlagEvalResult>
}

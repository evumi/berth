import type {
  CloudInstanceTypeOption,
  CloudKillSwitch,
  CloudProvider,
  CloudProviderInput,
  CloudProviderPatch,
  CloudRegionOption,
  MachineInstance,
  MachinePool,
  MachinePoolInput,
  RunnerJob,
  RunnerProfile,
  RunnerProfileInput,
} from '@/lib/types'
import { ago } from './fixtures'

type Handler = (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>

interface MockDeps {
  on: (method: string, pattern: string, h: Handler) => void
  json: (status: number, body: unknown) => Response
  err: (status: number, code: string, message: string, field?: string) => Response
  admin: () => boolean
  role: () => string
}

const REGIONS_BY_KIND: Record<string, CloudRegionOption[]> = {
  vultr: [
    { id: 'nrt', name: 'Tokyo (nrt)' },
    { id: 'sgp', name: 'Singapore (sgp)' },
    { id: 'fra', name: 'Frankfurt (fra)' },
    { id: 'ewr', name: 'New Jersey (ewr)' },
  ],
  gcp: [
    { id: 'us-central1-a', name: 'Iowa (us-central1-a)' },
    { id: 'asia-northeast1-a', name: 'Tokyo (asia-northeast1-a)' },
    { id: 'europe-west1-b', name: 'Belgium (europe-west1-b)' },
  ],
  hetzner: [
    { id: 'fsn1', name: 'Falkenstein (fsn1)' },
    { id: 'nbg1', name: 'Nuremberg (nbg1)' },
    { id: 'hel1', name: 'Helsinki (hel1)' },
  ],
  aws: [
    { id: 'us-east-1', name: 'N. Virginia (us-east-1)' },
    { id: 'ap-northeast-1', name: 'Tokyo (ap-northeast-1)' },
  ],
}

const INSTANCE_TYPES_BY_KIND: Record<string, CloudInstanceTypeOption[]> = {
  vultr: [
    { id: 'vc2-2c-4gb', name: 'vc2-2c-4gb · 2 vCPU / 4 GB', vcpus: 2, memory_mb: 4096, arch: 'amd64', hourly_cost_cents: 3 },
    { id: 'vc2-4c-8gb', name: 'vc2-4c-8gb · 4 vCPU / 8 GB', vcpus: 4, memory_mb: 8192, arch: 'amd64', hourly_cost_cents: 7 },
    { id: 'vhf-4c-8gb', name: 'vhf-4c-8gb · 4 vCPU / 8 GB NVMe', vcpus: 4, memory_mb: 8192, arch: 'amd64', hourly_cost_cents: 8 },
  ],
  gcp: [
    { id: 'e2-standard-4', name: 'e2-standard-4 · 4 vCPU / 16 GB', vcpus: 4, memory_mb: 16384, arch: 'amd64', hourly_cost_cents: 4 },
    { id: 'c3-standard-4', name: 'c3-standard-4 · 4 vCPU / 16 GB', vcpus: 4, memory_mb: 16384, arch: 'amd64', hourly_cost_cents: 7 },
  ],
  hetzner: [
    { id: 'cx22', name: 'cx22 · 2 vCPU / 4 GB', vcpus: 2, memory_mb: 4096, arch: 'amd64', hourly_cost_cents: 1 },
    { id: 'cpx31', name: 'cpx31 · 4 vCPU / 8 GB', vcpus: 4, memory_mb: 8192, arch: 'amd64', hourly_cost_cents: 3 },
  ],
  aws: [
    { id: 'c7i.xlarge', name: 'c7i.xlarge · 4 vCPU / 8 GB', vcpus: 4, memory_mb: 8192, arch: 'amd64', hourly_cost_cents: 6 },
  ],
}

export function installCloudComputeMock({ on, json, err, admin, role }: MockDeps) {
  let seq = 100
  const nextId = (prefix: string) => `${prefix}_mock_${++seq}`

  const providers: CloudProvider[] = [
    {
      id: 'cp_vultr_main',
      name: 'Vultr Tokyo / SG',
      kind: 'vultr',
      credentials_last4: 'K9F2',
      max_instances: 6,
      max_creates_per_hour: 12,
      enabled: true,
      last_validated_at: ago(18),
      created_at: ago(60 * 24 * 12),
      updated_at: ago(18),
    },
    {
      id: 'cp_gcp_spot',
      name: 'GCP Spot Builders',
      kind: 'gcp',
      config_json: JSON.stringify({ project_id: 'harbor-cloud-ci' }),
      credentials_last4: '8a1c',
      max_instances: 10,
      max_creates_per_hour: 24,
      enabled: true,
      last_validated_at: ago(42),
      created_at: ago(60 * 24 * 8),
      updated_at: ago(42),
    },
  ]

  const pools: MachinePool[] = [
    {
      id: 'pool_vultr_runner',
      name: 'vultr-nrt-docker-runner',
      provider_id: 'cp_vultr_main',
      bootstrap_mode: 'standalone_runner',
      roles: { worker: false, builder: false, runner: true, sandbox: false },
      region: 'nrt',
      arch: 'amd64',
      instance_type: 'vc2-4c-8gb',
      spot: false,
      billing_unit: 'hour',
      cost_tier: 1,
      hourly_cost_cents: 7,
      min_instances: 0,
      max_instances: 4,
      idle_ttl_seconds: 300,
      max_lifetime_seconds: 14400,
      boot_timeout_seconds: 300,
      reuse_policy: 'same_org_hourly',
      enabled: true,
      created_at: ago(60 * 24 * 10),
      updated_at: ago(30),
    },
    {
      id: 'pool_gcp_builder',
      name: 'gcp-spot-amd64-builder',
      provider_id: 'cp_gcp_spot',
      bootstrap_mode: 'berth_node',
      roles: { worker: false, builder: true, runner: true, sandbox: true },
      region: 'asia-northeast1-a',
      arch: 'amd64',
      instance_type: 'e2-standard-4',
      spot: true,
      billing_unit: 'second',
      cost_tier: 2,
      hourly_cost_cents: 4,
      min_instances: 0,
      max_instances: 8,
      idle_ttl_seconds: 180,
      max_lifetime_seconds: 7200,
      boot_timeout_seconds: 240,
      reuse_policy: 'ephemeral_vm',
      enabled: true,
      created_at: ago(60 * 24 * 6),
      updated_at: ago(15),
    },
  ]

  const machines: MachineInstance[] = [
    {
      id: 'mach_nrt_01',
      pool_id: 'pool_vultr_runner',
      provider_id: 'cp_vultr_main',
      provider_instance_id: 'vlt-9c4f20a1',
      name: 'berth-runner-nrt-01',
      region: 'nrt',
      arch: 'amd64',
      public_ip: '203.0.113.42',
      state: 'ready',
      bootstrap_mode: 'standalone_runner',
      reuse_policy: 'same_org_hourly',
      bound_org_id: 'org_harbor',
      hourly_cost_cents: 7,
      jobs_completed: 4,
      created_at: ago(24),
      ready_at: ago(22),
      last_active_at: ago(3),
      expires_at: new Date(Date.now() + 34 * 60_000).toISOString(),
    },
  ]

  let killSwitch: CloudKillSwitch = {
    paused: false,
    reason: '',
    updated_at: ago(60 * 24 * 2),
  }

  const profiles: RunnerProfile[] = [
    {
      id: 'rp_default_ci',
      org_id: 'org_harbor',
      name: 'default-ci',
      match_labels: ['self-hosted', 'berth'],
      pool_ids: ['pool_gcp_builder'],
      execution_mode: 'auto',
      require_docker: false,
      arch: 'amd64',
      cpu_milli: 2000,
      memory_mb: 4096,
      timeout_minutes: 30,
      allow_public_repos: false,
      allow_fork_prs: false,
      cache_enabled: true,
      enabled: true,
      created_at: ago(60 * 24 * 9),
      updated_at: ago(90),
    },
    {
      id: 'rp_docker_vm',
      org_id: 'org_harbor',
      name: 'docker-e2e',
      match_labels: ['self-hosted', 'berth', 'docker'],
      pool_ids: ['pool_vultr_runner', 'pool_gcp_builder'],
      execution_mode: 'vm',
      require_docker: true,
      arch: 'amd64',
      cpu_milli: 4000,
      memory_mb: 8192,
      timeout_minutes: 45,
      allow_public_repos: false,
      allow_fork_prs: false,
      cache_enabled: true,
      enabled: true,
      created_at: ago(60 * 24 * 5),
      updated_at: ago(45),
    },
  ]

  const jobs: RunnerJob[] = [
    {
      id: 'rjob_003',
      org_id: 'org_harbor',
      profile_id: 'rp_docker_vm',
      github_installation_id: 9012,
      github_repo_id: 5001,
      github_repo_full_name: 'harbor/shop-api',
      github_run_id: 14820911,
      github_job_id: 39100422,
      head_sha: 'a84c91f2e0',
      is_private: true,
      is_fork_pr: false,
      labels: ['self-hosted', 'berth', 'docker'],
      status: 'running',
      execution_mode: 'vm',
      tier_used: 'hourly_reuse',
      machine_id: 'mach_nrt_01',
      queued_at: ago(3),
      started_at: ago(2),
      billable_seconds: 124,
    },
    {
      id: 'rjob_002',
      org_id: 'org_harbor',
      profile_id: 'rp_default_ci',
      github_installation_id: 9012,
      github_repo_id: 5002,
      github_repo_full_name: 'harbor/shop-web',
      github_run_id: 14820410,
      github_job_id: 39099210,
      head_sha: '31b7d40c9e',
      is_private: true,
      is_fork_pr: false,
      labels: ['self-hosted', 'berth'],
      status: 'completed',
      execution_mode: 'sandbox',
      tier_used: 'static_free',
      node_id: 'node_main',
      queued_at: ago(19),
      started_at: ago(19),
      finished_at: ago(17),
      billable_seconds: 96,
    },
    {
      id: 'rjob_001',
      org_id: 'org_harbor',
      profile_id: 'rp_docker_vm',
      github_installation_id: 9012,
      github_repo_id: 5001,
      github_repo_full_name: 'harbor/shop-api',
      github_run_id: 14819200,
      github_job_id: 39095001,
      head_sha: 'f09a2b114c',
      is_private: true,
      is_fork_pr: false,
      labels: ['self-hosted', 'berth', 'docker'],
      status: 'completed',
      execution_mode: 'vm',
      tier_used: 'elastic_vm',
      machine_id: 'mach_nrt_01',
      queued_at: ago(25),
      started_at: ago(23),
      finished_at: ago(20),
      billable_seconds: 185,
    },
  ]

  const requireAdmin = () =>
    admin() ? null : err(403, 'forbidden', 'Platform administrator required')

  // Platform Cloud Compute routes
  on('GET', '/platform/cloud-providers', () => requireAdmin() ?? json(200, { providers }))
  on('POST', '/platform/cloud-providers', (_m, b: CloudProviderInput) => {
    const denied = requireAdmin()
    if (denied) return denied
    const nowIso = new Date().toISOString()
    const raw = (b.credentials ?? '').trim()
    const created: CloudProvider = {
      id: nextId('cp'),
      name: b.name,
      kind: b.kind,
      config_json: b.config_json,
      credentials_last4: raw.slice(-4) || '****',
      max_instances: b.max_instances ?? 4,
      max_creates_per_hour: b.max_creates_per_hour ?? 10,
      enabled: b.enabled ?? true,
      created_at: nowIso,
      updated_at: nowIso,
    }
    providers.push(created)
    return json(201, created)
  })
  on('PATCH', '/platform/cloud-providers/:id', (m, b: CloudProviderPatch) => {
    const denied = requireAdmin()
    if (denied) return denied
    const target = providers.find((p) => p.id === m[1])
    if (!target) return err(404, 'not_found', 'Cloud provider not found')
    if (b.name !== undefined) target.name = b.name
    if (b.config_json !== undefined) target.config_json = b.config_json
    if (b.credentials) target.credentials_last4 = b.credentials.trim().slice(-4) || target.credentials_last4
    if (b.max_instances !== undefined) target.max_instances = b.max_instances
    if (b.max_creates_per_hour !== undefined) target.max_creates_per_hour = b.max_creates_per_hour
    if (b.enabled !== undefined) target.enabled = b.enabled
    target.updated_at = new Date().toISOString()
    return json(200, target)
  })
  on('DELETE', '/platform/cloud-providers/:id', (m) => {
    const denied = requireAdmin()
    if (denied) return denied
    const idx = providers.findIndex((p) => p.id === m[1])
    if (idx < 0) return err(404, 'not_found', 'Cloud provider not found')
    providers.splice(idx, 1)
    return json(204, undefined)
  })
  on('POST', '/platform/cloud-providers/:id/validate', (m) => {
    const denied = requireAdmin()
    if (denied) return denied
    const target = providers.find((p) => p.id === m[1])
    if (!target) return err(404, 'not_found', 'Cloud provider not found')
    target.last_validated_at = new Date().toISOString()
    target.last_error = undefined
    return json(200, { ok: true })
  })
  on('GET', '/platform/cloud-providers/:id/regions', (m) => {
    const denied = requireAdmin()
    if (denied) return denied
    const target = providers.find((p) => p.id === m[1])
    if (!target) return err(404, 'not_found', 'Cloud provider not found')
    return json(200, { regions: REGIONS_BY_KIND[target.kind] ?? REGIONS_BY_KIND.vultr })
  })
  on('GET', '/platform/cloud-providers/:id/instance-types', (m) => {
    const denied = requireAdmin()
    if (denied) return denied
    const target = providers.find((p) => p.id === m[1])
    if (!target) return err(404, 'not_found', 'Cloud provider not found')
    return json(200, { instance_types: INSTANCE_TYPES_BY_KIND[target.kind] ?? INSTANCE_TYPES_BY_KIND.vultr })
  })

  on('GET', '/platform/machine-pools', () => requireAdmin() ?? json(200, { pools }))
  on('POST', '/platform/machine-pools', (_m, b: MachinePoolInput) => {
    const denied = requireAdmin()
    if (denied) return denied
    const nowIso = new Date().toISOString()
    const created: MachinePool = {
      id: nextId('pool'),
      name: b.name,
      provider_id: b.provider_id,
      bootstrap_mode: b.bootstrap_mode,
      roles: b.roles,
      region: b.region,
      arch: b.arch,
      instance_type: b.instance_type,
      image_ref: b.image_ref,
      spot: b.spot ?? false,
      billing_unit: b.billing_unit ?? 'second',
      cost_tier: b.cost_tier ?? 2,
      hourly_cost_cents: b.hourly_cost_cents ?? 5,
      min_instances: b.min_instances ?? 0,
      max_instances: b.max_instances ?? 4,
      idle_ttl_seconds: b.idle_ttl_seconds ?? 300,
      max_lifetime_seconds: b.max_lifetime_seconds ?? 7200,
      boot_timeout_seconds: b.boot_timeout_seconds ?? 300,
      reuse_policy: b.reuse_policy ?? 'ephemeral_vm',
      provider_config_json: b.provider_config_json,
      enabled: b.enabled ?? true,
      created_at: nowIso,
      updated_at: nowIso,
    }
    pools.push(created)
    return json(201, created)
  })
  on('PATCH', '/platform/machine-pools/:id', (m, b: Partial<MachinePoolInput>) => {
    const denied = requireAdmin()
    if (denied) return denied
    const target = pools.find((p) => p.id === m[1])
    if (!target) return err(404, 'not_found', 'Machine pool not found')
    Object.assign(target, b, { updated_at: new Date().toISOString() })
    return json(200, target)
  })
  on('DELETE', '/platform/machine-pools/:id', (m) => {
    const denied = requireAdmin()
    if (denied) return denied
    const idx = pools.findIndex((p) => p.id === m[1])
    if (idx < 0) return err(404, 'not_found', 'Machine pool not found')
    pools.splice(idx, 1)
    return json(204, undefined)
  })

  // Kill switch MUST register before /platform/machines/:id
  on('GET', '/platform/machines/kill-switch', () => requireAdmin() ?? json(200, killSwitch))
  on('PUT', '/platform/machines/kill-switch', (_m, b: { paused: boolean; reason?: string; terminate_all?: boolean }) => {
    const denied = requireAdmin()
    if (denied) return denied
    const nowIso = new Date().toISOString()
    killSwitch = { paused: !!b.paused, reason: b.reason ?? '', updated_at: nowIso }
    let terminated = 0
    if (b.terminate_all) {
      for (const inst of machines) {
        if (inst.state !== 'deleted') {
          inst.state = 'deleted'
          inst.deleted_at = nowIso
          terminated++
        }
      }
    }
    return json(200, { kill_switch: killSwitch, terminated_machines: terminated })
  })

  on('GET', '/platform/machines', (_m, _b, url) => {
    const denied = requireAdmin()
    if (denied) return denied
    const poolId = url.searchParams.get('pool_id')
    const includeDeleted = url.searchParams.get('include_deleted') === 'true'
    const filtered = machines.filter((inst) => {
      if (poolId && inst.pool_id !== poolId) return false
      if (!includeDeleted && inst.state === 'deleted') return false
      return true
    })
    return json(200, { machines: filtered })
  })
  on('POST', '/platform/machines', (_m, b: { pool_id: string }) => {
    const denied = requireAdmin()
    if (denied) return denied
    if (killSwitch.paused) return err(409, 'kill_switch_active', 'Cloud compute provisioning is paused')
    const pool = pools.find((p) => p.id === b.pool_id)
    if (!pool) return err(404, 'not_found', 'Machine pool not found')
    const nowIso = new Date().toISOString()
    const created: MachineInstance = {
      id: nextId('mach'),
      pool_id: pool.id,
      provider_id: pool.provider_id,
      provider_instance_id: `inst-${seq}`,
      name: `berth-${pool.region}-${seq}`,
      region: pool.region,
      arch: pool.arch,
      public_ip: `203.0.113.${(seq % 200) + 10}`,
      state: 'ready',
      bootstrap_mode: pool.bootstrap_mode,
      reuse_policy: pool.reuse_policy,
      hourly_cost_cents: pool.hourly_cost_cents,
      jobs_completed: 0,
      created_at: nowIso,
      ready_at: nowIso,
      last_active_at: nowIso,
    }
    machines.unshift(created)
    return json(201, created)
  })
  on('POST', '/platform/machines/:id/drain', (m) => {
    const denied = requireAdmin()
    if (denied) return denied
    const inst = machines.find((x) => x.id === m[1])
    if (!inst) return err(404, 'not_found', 'Machine not found')
    inst.state = 'draining'
    return json(200, { ok: true })
  })
  on('DELETE', '/platform/machines/:id', (m) => {
    const denied = requireAdmin()
    if (denied) return denied
    const inst = machines.find((x) => x.id === m[1])
    if (!inst) return err(404, 'not_found', 'Machine not found')
    inst.state = 'deleted'
    inst.deleted_at = new Date().toISOString()
    return json(204, undefined)
  })

  // Org-scoped GitHub Actions Runners
  on('GET', '/orgs/:org/runner-profiles', (m) =>
    json(200, { profiles: profiles.filter((p) => p.org_id === m[1]) }),
  )
  on('POST', '/orgs/:org/runner-profiles', (m, b: RunnerProfileInput) => {
    if (role() !== 'owner') return err(403, 'forbidden', 'Organization owner required')
    const nowIso = new Date().toISOString()
    const created: RunnerProfile = {
      id: nextId('rp'),
      org_id: m[1]!,
      name: b.name,
      match_labels: b.match_labels,
      pool_ids: b.pool_ids,
      execution_mode: b.execution_mode ?? 'auto',
      require_docker: b.require_docker ?? false,
      image: b.image,
      arch: b.arch ?? 'amd64',
      cpu_milli: b.cpu_milli ?? 2000,
      memory_mb: b.memory_mb ?? 4096,
      timeout_minutes: b.timeout_minutes ?? 30,
      allow_public_repos: b.allow_public_repos ?? false,
      allow_fork_prs: b.allow_fork_prs ?? false,
      cache_enabled: b.cache_enabled ?? true,
      enabled: b.enabled ?? true,
      created_at: nowIso,
      updated_at: nowIso,
    }
    profiles.push(created)
    return json(201, created)
  })
  on('PATCH', '/orgs/:org/runner-profiles/:id', (m, b: Partial<RunnerProfileInput>) => {
    if (role() !== 'owner') return err(403, 'forbidden', 'Organization owner required')
    const target = profiles.find((p) => p.org_id === m[1] && p.id === m[2])
    if (!target) return err(404, 'not_found', 'Runner profile not found')
    Object.assign(target, b, { updated_at: new Date().toISOString() })
    return json(200, target)
  })
  on('DELETE', '/orgs/:org/runner-profiles/:id', (m) => {
    if (role() !== 'owner') return err(403, 'forbidden', 'Organization owner required')
    const idx = profiles.findIndex((p) => p.org_id === m[1] && p.id === m[2])
    if (idx < 0) return err(404, 'not_found', 'Runner profile not found')
    profiles.splice(idx, 1)
    return json(204, undefined)
  })

  on('GET', '/orgs/:org/runner-jobs', (m, _b, url) => {
    const status = url.searchParams.get('status')
    const limit = Number(url.searchParams.get('limit') || '50')
    const list = jobs
      .filter((j) => j.org_id === m[1] && (!status || j.status === status))
      .slice(0, Number.isFinite(limit) && limit > 0 ? limit : 50)
    return json(200, { jobs: list })
  })
  on('POST', '/orgs/:org/runner-jobs/:id/cancel', (m) => {
    if (role() === 'viewer') return err(403, 'forbidden', 'Write permission required')
    const job = jobs.find((j) => j.org_id === m[1] && j.id === m[2])
    if (!job) return err(404, 'not_found', 'Runner job not found')
    job.status = 'cancelled'
    job.finished_at = new Date().toISOString()
    return json(200, { ok: true })
  })
}

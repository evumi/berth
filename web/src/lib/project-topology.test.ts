import { describe, expect, it } from 'vitest'
import {
  buildProjectTopology,
  canvasArtifacts,
  classifyLogLevel,
  classifyRuntimeState,
  classifyServiceNodeKind,
  computeCanvasLayout,
  computeEdgeGeometry,
  formatBackupSummary,
  formatElapsedSince,
  formatServiceSubtitle,
  formatVolumeSummary,
  pickEnvStatus,
} from './project-topology'
import type { DatabaseView, ProjectCapabilities, ServiceWithStatus } from './types'

function makeService(overrides: Partial<ServiceWithStatus> & Pick<ServiceWithStatus, 'id' | 'name'>): ServiceWithStatus {
  return {
    org_id: 'org_1',
    project_id: 'prj_1',
    slug: overrides.name,
    source: { type: 'git', repo_url: 'https://github.com/acme/app.git', branch: 'main' },
    port: 3000,
    public: true,
    replicas: 2,
    strategy: 'bluegreen',
    health: { path: '/healthz', interval_seconds: 5, timeout_seconds: 2, healthy_threshold: 2, start_timeout_seconds: 60 },
    resources: { cpu_milli: 1000, memory_mb: 512 },
    drain_seconds: 15,
    stop_grace_seconds: 10,
    stateful: false,
    deployment_regions: [],
    created_at: '2026-10-01T00:00:00Z',
    environments: [
      {
        environment_id: 'env_prod',
        internal_hostname: `${overrides.name}.internal`,
        name: 'production',
        kind: 'production',
        status: 'live',
        live_deployment_id: `dep_${overrides.id}`,
        instances: overrides.replicas ?? 2,
      },
    ],
    ...overrides,
  }
}

describe('standalone artifacts', () => {
  const site = makeService({ id:'site', name:'notes', kind:'static', port:0 })
  site.environments[0]!.url = 'https://notes.example'
  const api = makeService({ id:'api', name:'api' })
  const config = { clean_urls:true, spa_fallback:false, not_found_page:'/404.html' }

  it('folds a standalone site and its generated domain together without losing the full graph', () => {
    const full = buildProjectTopology({ services:[site,api] })
    const { topology, count } = canvasArtifacts(full,false)
    expect(count).toBe(1)
    expect(topology.serviceCount).toBe(1)
    expect(topology.nodes.map(n=>n.id)).toEqual([api.id])
    expect(topology.nodeMap.size).toBe(1)
    expect(topology.edges).toHaveLength(0)
    expect(canvasArtifacts(full,true).topology).toBe(full)
    expect(full.nodeMap.has('domain:site')).toBe(true)
  })

  it('keeps incoming references, declared dependencies and static proxies visible', () => {
    const services = [site,api]
    const incoming = buildProjectTopology({services,inferredReferences:[{source_service_id:api.id,target_service_id:site.id,via_keys:['LINK'],match_kind:'public_domain'}]})
    const outgoing = buildProjectTopology({services,declaredDependencies:[{project_id:api.project_id,source_service_id:site.id,target_service_id:api.id,created_at:''}]})
    const proxy_routes = ['/api/', '/health/'].map(prefix=>({prefix,service_id:api.id}))
    const proxied = buildProjectTopology({services:[{...site,static:{...config,proxy_routes}},api]})
    expect(proxied.edges.filter(e=>e.kind==='static_proxy')).toEqual([expect.objectContaining({source:site.id,target:api.id,label:'/api/, /health/'})])
    for (const graph of [incoming,outgoing,proxied]) {
      const {topology,count} = canvasArtifacts(graph,false)
      expect(count).toBe(0)
      expect(topology.nodeMap.has('domain:site')).toBe(true)
      expect(topology.nodeMap.has(site.id)).toBe(true)
    }
  })

  it('ignores missing and foreign proxy targets, keeps state and object storage links', () => {
    const proxy_routes = [api.id,'missing'].map(service_id=>({service_id,prefix:'/api/'}))
    const invalid = buildProjectTopology({services:[{...site,static:{...config,proxy_routes}}, {...api,project_id:'foreign'}]})
    expect(canvasArtifacts(invalid,false).count).toBe(1)
    const capabilities = { kv:{enabled:true},storage:{enabled:true},valkey:{status:'ready',memory_limit_mb:128,members:1} } as unknown as ProjectCapabilities
    const connected = buildProjectTopology({services:[{...site,static:{...config,state_enabled:true,storage_backend:'internal_s3'}}],capabilities})
    expect(canvasArtifacts(connected,false).count).toBe(0)
    expect(connected.edges.map(e=>e.kind)).toContain('static_state')
    expect(connected.edges.map(e=>e.kind)).toContain('storage_binding')
  })
})

describe('buildProjectTopology', () => {
  it('auto-discovers domains, database links, OTel service-map traffic, storage, cron, and queues', () => {
    const web = makeService({
      id: 'svc_web',
      name: 'web',
      public: true,
      environments: [
        {
          environment_id: 'env_prod',
          internal_hostname: 'web.internal',
          name: 'production',
          kind: 'production',
          status: 'live',
          live_deployment_id: 'dep_web',
          instances: 2,
          url: 'https://acme.example.com',
        },
      ],
    })
    const api = makeService({
      id: 'svc_api',
      name: 'api',
      public: false,
      source: { type: 'git', repo_url: 'https://github.com/acme/api.git', dockerfile_path: 'Dockerfile' },
      environments: [
        {
          environment_id: 'env_prod',
          internal_hostname: 'api.internal',
          name: 'production',
          kind: 'production',
          status: 'building',
          updated_at: '2026-12-04T00:00:00Z',
          instances: 1,
        },
      ],
    })
    const workers = makeService({
      id: 'svc_workers',
      name: 'workers',
      public: false,
      port: 0,
      kind: 'background',
      source: { type: 'compose', compose_file: 'docker-compose.yml', compose_service: 'workers' },
    })
    const pg = makeService({
      id: 'svc_pg',
      name: 'postgres',
      public: false,
      port: 5432,
      replicas: 1,
      stateful: true,
      source: { type: 'database', database_kind: 'postgres', database_version: '16' },
      volumes: [{ name: 'pg-data', mount_path: '/var/lib/postgresql/data', size_gb: 18 }],
    })
    const redis = makeService({
      id: 'svc_redis',
      name: 'redis',
      public: false,
      port: 6379,
      replicas: 1,
      stateful: true,
      source: { type: 'database', database_kind: 'redis', database_version: '7' },
      volumes: [{ name: 'redis-data', mount_path: '/data', size_gb: 1 }],
    })

    const dbLinks: Record<string, DatabaseView> = {
      svc_pg: {
        ...pg,
        link_to: ['svc_api', 'svc_workers'],
        backup_hour: 2,
        url_variable: 'DATABASE_URL',
      },
      svc_redis: {
        ...redis,
        link_to: ['svc_api', 'svc_workers'],
        backup_hour: -1,
        url_variable: 'REDIS_URL',
      },
    }

    const capabilities = {
      storage: { enabled: true },
      cron: { enabled: true },
      kv: { enabled: false },
      queues: { enabled: true },
      alarms: { enabled: false },
      valkey: { status: 'ready', memory_limit_mb: 256, members: 1 },
    } as unknown as ProjectCapabilities

    const topo = buildProjectTopology({
      services: [web, api, workers, pg, redis],
      environmentId: 'env_prod',
      dbLinks,
      capabilities,
      storageView: {
        enabled: true,
        status: 'ready',
        ownership: 'managed',
        endpoint: 'https://s3.internal',
        region: 'us-east',
        candidates: [],
        buckets: [{ id: 'b1', name: 'uploads', environment_id: 'env_prod', public: false, cors: [], created_at: '' }],
        bindings: [{ id: 'bind1', service_id: 'svc_api', bucket: 'uploads', permission: 'write', environment_id: 'env_prod' }],
        replicas: [],
      },
      cronJobs: [
        {
          id: 'cj1',
          org_id: 'org_1',
          project_id: 'prj_1',
          service_id: 'svc_workers',
          name: 'nightly',
          schedule: '0 3 * * *',
          timezone: 'UTC',
          enabled: true,
          target: { kind: 'http', path: '/cron' },
          timeout_seconds: 60,
          created_at: '',
          updated_at: '',
        } as unknown as NonNullable<Parameters<typeof buildProjectTopology>[0]['cronJobs']>[number],
      ],
      queues: [
        {
          name: 'emails',
          mode: 'push',
          consumer_service_id: 'svc_workers',
        } as unknown as NonNullable<Parameters<typeof buildProjectTopology>[0]['queues']>[number],
      ],
      otelEdges: [
        {
          source_service_id: 'svc_web',
          source_service_name: 'web',
          target_service_id: 'svc_api',
          target_service_name: 'api',
          calls: 1240,
          errors: 2,
          error_rate: 0.0016,
          avg_ms: 18,
        },
        // Duplicate of an existing DB link: should enrich rather than duplicate edge.
        {
          source_service_id: 'svc_api',
          source_service_name: 'api',
          target_service_id: 'svc_pg',
          target_service_name: 'postgres',
          calls: 420,
          errors: 0,
          error_rate: 0,
          avg_ms: 4,
        },
      ],
    })

    // Domain pill auto-discovered for public web
    const domainNode = topo.nodeMap.get('domain:svc_web')
    expect(domainNode?.name).toBe('acme.example.com')
    expect(domainNode?.tier).toBe(0)

    // Subtitles & metadata
    expect(topo.nodeMap.get('svc_web')?.subtitle).toBe('Application · Railpack')
    expect(topo.nodeMap.get('svc_api')?.subtitle).toBe('Application · Dockerfile')
    expect(topo.nodeMap.get('svc_api')?.runtimeState).toBe('building')
    expect(topo.nodeMap.get('svc_pg')?.subtitle).toBe('Database · PostgreSQL 16')
    expect(topo.nodeMap.get('svc_pg')?.backupSummary).toBe('backup daily 02:00')
    expect(topo.nodeMap.get('svc_pg')?.volumeLabel).toBe('pg-data · 18 GB')

    // Discovered edges
    expect(topo.edges.some((e) => e.id === 'domain:svc_web' && e.target === 'svc_web')).toBe(true)
    expect(topo.edges.some((e) => e.id === 'otel:svc_web->svc_api' && e.animated)).toBe(true)
    expect(topo.edges.some((e) => e.id === 'db:svc_api->svc_pg' && e.calls === 420 && e.animated)).toBe(true)
    expect(topo.edges.some((e) => e.id === 'db:svc_workers->svc_redis' && e.label === 'REDIS_URL')).toBe(true)
    expect(topo.edges.some((e) => e.kind === 'storage_binding' && e.source === 'svc_api' && e.label === 'S3 · uploads')).toBe(true)
    expect(topo.edges.some((e) => e.kind === 'cron_target' && e.source === 'svc_workers')).toBe(true)
    expect(topo.edges.some((e) => e.kind === 'queue_consumer' && e.source === 'svc_workers')).toBe(true)
    // DB link was enriched, not duplicated by otel edge
    expect(topo.edges.filter((e) => e.source === 'svc_api' && e.target === 'svc_pg')).toHaveLength(1)

    // Layout places tier 0 < tier 1 < tier 2 horizontally
    const layout = computeCanvasLayout(topo)
    const domBox = layout.boxes.get('domain:svc_web')!
    const webBox = layout.boxes.get('svc_web')!
    const apiBox = layout.boxes.get('svc_api')!
    const pgBox = layout.boxes.get('svc_pg')!
    expect(domBox.x + domBox.w).toBeLessThan(webBox.x)
    expect(webBox.x + webBox.w).toBeLessThan(pgBox.x)
    expect(webBox.y).toBeLessThan(apiBox.y)

    // Geometry: domain is straight horizontal, web->api is vertical, api->pg is cubic Bezier,
    // and skipping same-column edges curve cleanly around the right gutter.
    const gDom = computeEdgeGeometry(domBox, webBox, 'domain')
    expect(gDom.d).toContain('L')
    const gVert = computeEdgeGeometry(webBox, apiBox, 'otel_trace')
    expect(gVert.x1).toBeCloseTo(gVert.x2)
    const gSkip = computeEdgeGeometry(webBox, layout.boxes.get('svc_workers')!, 'otel_trace', 0, true)
    expect(gSkip.d).toContain('C')
    expect(gSkip.mx).toBeGreaterThan(webBox.x + webBox.w)
    const gCurve = computeEdgeGeometry(apiBox, pgBox, 'db_link')
    expect(gCurve.d).toContain('C')
  })

  it('formats helper summaries and classifies log levels cleanly', () => {
    expect(formatServiceSubtitle(makeService({ id: '1', name: 'fe', kind: 'static' }))).toBe('Static · SPA')
    expect(formatVolumeSummary(makeService({ id: '2', name: 'db', volumes: [{ name: 'data', mount_path: '/data', size_gb: 10 }, { name: 'wal', mount_path: '/wal' }] }))).toBe('data · 10 GB +1')
    const follower = makeService({ id: '3', name: 'worker', volumes: [{ name: 'system', mount_path: '/sys', from_service: 'svc_web' }] })
    expect(formatVolumeSummary(follower, 'en', [{ id: 'svc_web', name: 'web' }])).toBe('system · shared with web')
    expect(formatVolumeSummary(follower, 'zh', [{ id: 'svc_web', name: 'web' }])).toBe('system · 与 web 共享')
    expect(formatVolumeSummary(follower)).toBe('system · shared with svc_web')
    expect(formatBackupSummary({ backup_hour: 4 } as DatabaseView)).toBe('backup daily 04:00')
    expect(formatBackupSummary({ backup_hour: -1, backup_schedule: { enabled: true, frequency: 'weekly', hour: 3, minute: 30 } } as unknown as DatabaseView)).toBe('backup weekly 03:30')
    expect(formatElapsedSince('2026-12-04T00:00:00Z', Date.parse('2026-12-04T00:01:12Z'))).toBe('1m 12s')
    expect(classifyLogLevel('2026-12-04 WARN duration: 412 ms statement: SELECT *')).toBe('warn')
    expect(classifyLogLevel('ERROR connection refused to postgres')).toBe('error')
    expect(classifyLogLevel('INFO checkpoint complete: wrote 1840 buffers')).toBe('info')
  })

  it('classifies real D2 services (source.type=database + d2=true) as d2 without duplicate db_link edges', () => {
    const api = makeService({ id: 'svc_api', name: 'api', public: false })
    const worker = makeService({
      id: 'svc_fn',
      name: 'edge-fn',
      public: true,
      source: { type: 'worker' },
    })
    const d2 = makeService({
      id: 'svc_d2',
      name: 'd2',
      public: false,
      port: 8080,
      replicas: 1,
      stateful: true,
      d2: true,
      source: { type: 'database', database_kind: 'libsql', database_version: 'latest' },
    })

    expect(classifyServiceNodeKind(d2)).toBe('d2')
    expect(formatServiceSubtitle(d2)).toBe('Database · libSQL (D2)')
    expect(formatServiceSubtitle(d2, 'zh')).toBe('数据库 · libSQL (D2)')

    const topo = buildProjectTopology({
      services: [api, worker, d2],
      environmentId: 'env_prod',
      // Even if legacy dbLinks contains D2, step 2 must skip D2 so only d2_binding edges are emitted.
      dbLinks: {
        svc_d2: {
          ...d2,
          link_to: ['svc_api', 'svc_fn'],
          backup_hour: -1,
          url_variable: 'LIBSQL_URL',
        },
      },
      capabilities: { d2: { enabled: true } } as unknown as ProjectCapabilities,
      d2View: {
        enabled: true,
        status: 'ready',
        service_id: 'svc_d2',
        env_keys: ['LIBSQL_URL', 'LIBSQL_AUTH_TOKEN'],
        bindings: [
          { service_id: 'svc_api', service_name: 'api', locked: false },
          { service_id: 'svc_fn', service_name: 'edge-fn', locked: true },
        ],
      } as unknown as NonNullable<Parameters<typeof buildProjectTopology>[0]['d2View']>,
      otelEdges: [
        {
          source_service_id: 'svc_api',
          source_service_name: 'api',
          target_service_id: 'svc_d2',
          target_service_name: 'd2',
          calls: 90,
          errors: 0,
          error_rate: 0,
          avg_ms: 5,
        },
      ],
    })

    expect(topo.nodeMap.get('svc_d2')?.kind).toBe('d2')
    expect(topo.nodeMap.has('__cap:d2')).toBe(false)
    expect(topo.edges.filter((e) => e.kind === 'db_link')).toHaveLength(0)

    const d2Edges = topo.edges.filter((e) => e.kind === 'd2_binding')
    expect(d2Edges).toHaveLength(2)
    expect(d2Edges.find((e) => e.source === 'svc_api')).toMatchObject({
      target: 'svc_d2',
      removable: true,
      calls: 90,
      animated: true,
    })
    expect(d2Edges.find((e) => e.source === 'svc_fn')).toMatchObject({
      target: 'svc_d2',
      removable: false,
    })
  })

  it('does not fall back to production status when a specific preview environment is requested', () => {
    const web = makeService({
      id: 'svc_web',
      name: 'web',
      public: true,
      environments: [
        {
          environment_id: 'env_prod',
          internal_hostname: 'web.internal',
          name: 'production',
          kind: 'production',
          status: 'live',
          live_deployment_id: 'dep_prod_1',
          instances: 2,
          url: 'https://prod.example.com',
        },
      ],
    })

    expect(pickEnvStatus(web, 'env_pr42')).toBeUndefined()
    expect(pickEnvStatus(web)?.environment_id).toBe('env_prod')

    const previewTopo = buildProjectTopology({ services: [web], environmentId: 'env_pr42' })
    const webNode = previewTopo.nodeMap.get('svc_web')
    expect(webNode?.runtimeState).toBe('idle')
    expect(webNode?.envStatus).toBeUndefined()
    expect(webNode?.publicUrl).toBeUndefined()
    expect(previewTopo.nodeMap.has('domain:svc_web')).toBe(false)
  })

  it('classifies staging, awaiting_approval, live service with cancelled/superseded/rolled_back latest deploy, and disabled capabilities', () => {
    const svc = makeService({ id: 'svc_app', name: 'app' })

    expect(
      classifyRuntimeState(svc, {
        environment_id: 'env_prod',
        name: 'production',
        kind: 'production',
        status: 'staging',
        instances: 0,
      }),
    ).toBe('building')

    expect(
      classifyRuntimeState(svc, {
        environment_id: 'env_prod',
        name: 'production',
        kind: 'production',
        status: 'queued',
        awaiting_approval: true,
        instances: 0,
      }),
    ).toBe('awaiting_approval')

    for (const status of ['cancelled', 'superseded', 'rolled_back'] as const) {
      expect(
        classifyRuntimeState(svc, {
          environment_id: 'env_prod',
          name: 'production',
          kind: 'production',
          status,
          live_deployment_id: 'dep_live',
          instances: 2,
        }),
      ).toBe('running')
      expect(
        classifyRuntimeState(svc, {
          environment_id: 'env_prod',
          name: 'production',
          kind: 'production',
          status,
          instances: 0,
        }),
      ).toBe('idle')
    }

    const disabledCaps = buildProjectTopology({
      services: [svc],
      environmentId: 'env_prod',
      capabilities: {
        storage: { enabled: true },
        d2: { enabled: true },
      } as unknown as ProjectCapabilities,
      storageView: {
        enabled: true,
        status: 'disabled',
        ownership: 'managed',
        endpoint: '',
        region: '',
        candidates: [],
        buckets: [],
        bindings: [],
        replicas: [],
      },
      d2View: {
        enabled: true,
        status: 'disabled',
        env_keys: [],
        bindings: [],
      } as unknown as NonNullable<Parameters<typeof buildProjectTopology>[0]['d2View']>,
    })
    expect(disabledCaps.nodeMap.get('__cap:storage')?.runtimeState).toBe('idle')
    expect(disabledCaps.nodeMap.get('__cap:d2')?.runtimeState).toBe('idle')
  })

  it('localizes topology labels in zh and curves domain edges smoothly when misaligned vertically', () => {
    const web = makeService({
      id: 'svc_web',
      name: 'web',
      public: true,
      environments: [
        {
          environment_id: 'env_prod',
          name: 'production',
          kind: 'production',
          status: 'live',
          live_deployment_id: 'dep_1',
          instances: 1,
          url: 'https://shop.example.com',
        },
      ],
    })
    const topoZh = buildProjectTopology({
      services: [web],
      environmentId: 'env_prod',
      locale: 'zh',
      capabilities: { storage: { enabled: true }, cron: { enabled: true } } as unknown as ProjectCapabilities,
    })
    expect(topoZh.nodeMap.get('domain:svc_web')?.subtitle).toBe('HTTPS 入口')
    expect(topoZh.nodeMap.get('svc_web')?.subtitle).toBe('应用 · Railpack')
    expect(topoZh.nodeMap.get('__cap:storage')?.name).toBe('对象存储')
    expect(topoZh.nodeMap.get('__cap:cron')?.name).toBe('定时任务')
    expect(formatBackupSummary({ backup_hour: 2 } as DatabaseView, 'zh')).toBe('每日 02:00 备份')

    const misaligned = computeEdgeGeometry(
      { x: 52, y: 66, w: 168, h: 42 },
      { x: 272, y: 260, w: 264, h: 140 },
      'domain',
    )
    expect(misaligned.d).toContain('C')
    expect(misaligned.y2).toBe(299)
  })

  it('auto-discovers unlinked DB and app-to-app env_ref edges and merges with declared service_dep & db_link without duplicates', () => {
    const magpie = makeService({
      id: 'svc_magpie',
      name: 'magpie-us',
      port: 3430,
      public: true,
      source: { type: 'image', image: 'ghcr.io/acme/upstream:latest' },
    })
    const sluice = makeService({
      id: 'svc_sluice',
      name: 'sluice',
      port: 8080,
      public: true,
      source: { type: 'image', image: 'ghcr.io/acme/gateway:latest' },
    })
    const pg = makeService({
      id: 'svc_pg',
      name: 'sluice-postgres-lax',
      port: 5432,
      public: false,
      stateful: true,
      source: { type: 'database', database_kind: 'postgres', database_version: '17' },
    })
    const redis = makeService({
      id: 'svc_redis',
      name: 'sub2api-redis',
      port: 6379,
      public: false,
      stateful: true,
      source: { type: 'database', database_kind: 'redis', database_version: '7' },
    })

    const topo = buildProjectTopology({
      services: [magpie, sluice, pg, redis],
      environmentId: 'env_prod',
      locale: 'zh',
      dbLinks: {
        svc_pg: { ...pg, link_to: [], backup_hour: -1, url_variable: 'POSTGRES_URL' },
        svc_redis: { ...redis, link_to: ['svc_sluice'], backup_hour: -1, url_variable: 'REDIS_URL' },
      },
      inferredReferences: [
        { source_service_id: 'svc_sluice', target_service_id: 'svc_pg', via_keys: ['SLUICE_DB'], match_kind: 'internal_host' },
        { source_service_id: 'svc_sluice', target_service_id: 'svc_magpie', via_keys: ['SLUICE_UPSTREAM_BASE_URL'], match_kind: 'internal_host' },
        // Redis is already explicitly linked via db_link; inferred ref must enrich, not duplicate.
        { source_service_id: 'svc_sluice', target_service_id: 'svc_redis', via_keys: ['REDIS_URL', 'REDIS_HOST'], match_kind: 'internal_host' },
      ],
    })

    expect(topo.edges.filter((e) => e.source === 'svc_sluice' && e.target === 'svc_pg')).toEqual([
      expect.objectContaining({ kind: 'env_ref', label: 'SLUICE_DB', matchKind: 'internal_host' }),
    ])
    expect(topo.edges.filter((e) => e.source === 'svc_sluice' && e.target === 'svc_magpie')).toEqual([
      expect.objectContaining({ kind: 'env_ref', label: 'SLUICE_UPSTREAM_BASE_URL' }),
    ])
    const redisEdges = topo.edges.filter((e) => e.source === 'svc_sluice' && e.target === 'svc_redis')
    expect(redisEdges).toHaveLength(1)
    expect(redisEdges[0]).toMatchObject({ kind: 'db_link', viaKeys: ['REDIS_URL', 'REDIS_HOST'] })

    // Topological sort places caller (sluice) above callee (magpie-us) even though 'magpie-us' < 'sluice' alphabetically.
    const layout = computeCanvasLayout(topo)
    expect(layout.boxes.get('svc_sluice')!.y).toBeLessThan(layout.boxes.get('svc_magpie')!.y)

    // When a declared app-to-app service_dep also exists (plus live OTel traffic), all 3 merge into one removable service_dep edge.
    const merged = buildProjectTopology({
      services: [magpie, sluice],
      environmentId: 'env_prod',
      declaredDependencies: [
        { project_id: 'prj_1', source_service_id: 'svc_sluice', target_service_id: 'svc_magpie', created_at: '2026-12-07T00:00:00Z' },
      ],
      inferredReferences: [
        { source_service_id: 'svc_sluice', target_service_id: 'svc_magpie', via_keys: ['SLUICE_UPSTREAM_BASE_URL'], match_kind: 'slug' },
      ],
      otelEdges: [
        {
          source_service_id: 'svc_sluice',
          source_service_name: 'sluice',
          target_service_id: 'svc_magpie',
          target_service_name: 'magpie-us',
          calls: 50,
          errors: 0,
          error_rate: 0,
          avg_ms: 12,
        },
      ],
    })
    const appEdges = merged.edges.filter((e) => e.source === 'svc_sluice' && e.target === 'svc_magpie')
    expect(appEdges).toHaveLength(1)
    expect(appEdges[0]).toMatchObject({
      kind: 'service_dep',
      removable: true,
      label: 'SLUICE_UPSTREAM_BASE_URL',
      viaKeys: ['SLUICE_UPSTREAM_BASE_URL'],
      animated: true,
      calls: 50,
    })
  })

  it('mounts unlinked org-shared databases referenced via env vars and separates bidirectional same-column edges', () => {
    const app = makeService({ id: 'svc_app', name: 'app', port: 8080 })
    const topo = buildProjectTopology({
      services: [app],
      environmentId: 'env_prod',
      sharedDatabases: [
        {
          id: 'svc_shared_pg',
          name: 'org-postgres',
          kind: 'postgres',
          project_id: 'prj_other',
          project_name: 'shared-data',
          linked_services: [],
        },
      ],
      inferredReferences: [
        {
          source_service_id: 'svc_app',
          target_service_id: 'svc_shared_pg',
          via_keys: ['SHARED_DB_URL'],
          match_kind: 'internal_host',
        },
      ],
    })
    expect(topo.nodeMap.get('shared-db:svc_shared_pg')?.kind).toBe('shared_database')
    expect(topo.edges).toEqual([
      expect.objectContaining({
        source: 'svc_app',
        target: 'shared-db:svc_shared_pg',
        kind: 'env_ref',
        label: 'SHARED_DB_URL',
      }),
    ])

    const a = { x: 272, y: 48, w: 264, h: 140 }
    const b = { x: 272, y: 246, w: 264, h: 140 }
    const c = { x: 272, y: 444, w: 264, h: 140 }
    // Adjacent bidirectional same-column edges split left/right instead of overlapping.
    const ab = computeEdgeGeometry(a, b, 'service_dep', 0, false, true)
    const ba = computeEdgeGeometry(b, a, 'service_dep', 0, false, true)
    expect(ab.x1).toBeLessThan(ba.x1)
    expect(ab.mx).not.toBe(ba.mx)

    // Non-adjacent (skipSameCol) bidirectional same-column edges separate in the right gutter.
    const ac = computeEdgeGeometry(a, c, 'service_dep', 0, true, true)
    const ca = computeEdgeGeometry(c, a, 'service_dep', 0, true, true)
    expect(ac.mx).not.toBe(ca.mx)
    expect(ac.y1).not.toBe(ca.y2)

    // Extreme indexOffset stays clamped inside card bounds.
    const cross = computeEdgeGeometry(a, { x: 720, y: 48, w: 264, h: 140 }, 'db_link', 500)
    expect(cross.y1).toBeLessThanOrEqual(a.y + a.h - 14)
    expect(cross.y1).toBeGreaterThanOrEqual(a.y + 14)
  })
})

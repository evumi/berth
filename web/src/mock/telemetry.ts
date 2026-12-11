import * as F from './fixtures'
import type {
  ColdArchivePartition,
  TelemetryPlatformSettings,
  TelemetryPlatformView,
  WAFDailyStat,
} from '@/lib/types'

type Handler = (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>
type Hooks = {
  on: (method: string, pattern: string, handler: Handler) => void
  json: (status: number, body: unknown) => Response
  err: (status: number, code: string, message: string, field?: string) => Response
  admin: () => boolean
  role: () => string
  getOtelWarmDays?: () => number
  setOtelWarmDays?: (days: number) => void
}

const VALID_DATASETS = new Set(['otel-traces', 'waf-events'])
const S3_BUCKET_RE = /^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$/
const BAD_REGION_RE = /[/\\\r\n\0?#\s'"]/
const BAD_PREFIX_RE = /[\\\r\n\0?#\s'"]/
const DAY_RE = /^\d{4}-\d{2}-\d{2}$/

const DEFAULTS = {
  edge_hot_days: 30,
  edge_warm_days: 365,
  metrics_1h_days: 90,
  metrics_warm_days: 365,
  otel_warm_days: 365,
  waf_warm_days: 365,
  warm_max_mb_per_org: 512,
  cold_retention_days: 365,
  cold_max_local_mb: 1024,
} as const

const RANGE_DAYS: Record<string, number> = {
  '7d': 7,
  '30d': 30,
  '90d': 90,
  '180d': 180,
  '1y': 365,
  '3y': 1095,
}

function isoDayOffset(daysAgo: number): string {
  const d = new Date(Date.now() - daysAgo * 86_400_000)
  return d.toISOString().slice(0, 10)
}

function maskLast4(s: string): string {
  const chars = Array.from(s)
  if (chars.length >= 20) return chars.slice(-4).join('')
  if (chars.length >= 12) return chars.slice(-2).join('')
  return ''
}

function validHttpsOrigin(raw: string): boolean {
  try {
    const u = new URL(raw)
    return (
      u.protocol === 'https:' &&
      Boolean(u.host) &&
      !u.username &&
      !u.password &&
      !u.search &&
      !u.hash &&
      (u.pathname === '' || u.pathname === '/')
    )
  } catch {
    return false
  }
}

export function installTelemetryMock({ on, json, err, admin, role, getOtelWarmDays, setOtelWarmDays }: Hooks) {
  let settings: TelemetryPlatformSettings = {
    edge_hot_days: 30,
    edge_warm_days: 365,
    metrics_1h_days: 90,
    metrics_warm_days: 365,
    otel_warm_days: 365,
    waf_warm_days: 365,
    warm_max_mb_per_org: 512,
    cold_archive: {
      mode: 'off',
      datasets: ['otel-traces', 'waf-events'],
      retention_days: 365,
      max_local_mb_per_org: 1024,
      encryption: 'encrypted',
      overflow_policy: 'fifo_with_alert',
      s3: {
        endpoint: '',
        region: '',
        bucket: '',
        prefix: 'berth-cold-archive',
        force_path_style: false,
        credentials_configured: false,
        access_key_last4: '',
      },
    },
  }

  let savedCreds: { accessKey: string; secretKey: string } | null = null

  const thisYear = new Date().getUTCFullYear()

  const platformView = (): TelemetryPlatformView => ({
    settings: {
      ...settings,
      otel_warm_days: getOtelWarmDays ? getOtelWarmDays() : settings.otel_warm_days,
      cold_archive: {
        ...settings.cold_archive,
        datasets: [...settings.cold_archive.datasets],
        s3: {
          ...settings.cold_archive.s3,
          credentials_configured: savedCreds !== null,
          access_key_last4: savedCreds ? maskLast4(savedCreds.accessKey) : '',
        },
      },
    },
    system_hot_bytes: 18 * 1024 * 1024,
    system_warm_bytes: 6 * 1024 * 1024,
    system_warm_years: [thisYear - 1, thisYear],
    migrated_from_db: true,
    org_storage: F.orgs.map((o) =>
      o.id === 'org_harbor'
        ? (() => {
            const coldLocal = settings.cold_archive.mode === 's3_only' ? 0 : 19 * 1024 * 1024
            const coldRemote =
              settings.cold_archive.mode === 's3' || settings.cold_archive.mode === 's3_only'
                ? 19 * 1024 * 1024
                : 0
            return {
              org_id: o.id,
              org_slug: o.slug,
              hot_bytes: 42 * 1024 * 1024,
              warm_bytes: 14 * 1024 * 1024,
              warm_years: [thisYear - 1, thisYear],
              otel_warm_bytes: 5 * 1024 * 1024,
              cold_local_bytes: coldLocal,
              cold_remote_bytes: coldRemote,
              cold_partitions: 6,
              total_bytes: (42 + 14 + 5) * 1024 * 1024 + coldLocal,
            }
          })()
        : {
            org_id: o.id,
            org_slug: o.slug,
            hot_bytes: 2 * 1024 * 1024,
            warm_bytes: 512 * 1024,
            warm_years: [thisYear],
            otel_warm_bytes: 0,
            cold_local_bytes: 0,
            cold_remote_bytes: 0,
            cold_partitions: 0,
            total_bytes: 2560 * 1024,
          },
    ),
  })

  function seededPartitions(orgId: string): ColdArchivePartition[] {
    const org = F.orgs.find((o) => o.id === orgId)
    if (!org || org.id !== 'org_harbor') return []
    const remote = settings.cold_archive.mode === 's3' || settings.cold_archive.mode === 's3_only'
    const enc = settings.cold_archive.encryption !== 'plaintext'
    const ext = enc ? '.parquet.berth' : '.parquet'
    const days = [2, 3, 4]
    const out: ColdArchivePartition[] = []
    for (const d of days) {
      const day = isoDayOffset(d)
      out.push(
        {
          org_id: org.id,
          org_slug: org.slug,
          dataset: 'otel-traces',
          day_utc: day,
          part: `part-0001${ext}`,
          encrypted: enc,
          row_count: 14_200 + d * 810,
          size_bytes: (4_800 + d * 320) * 1024,
          sha256: `e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b80${d}`,
          min_time: `${day}T00:00:04Z`,
          max_time: `${day}T23:59:51Z`,
          local_present: settings.cold_archive.mode !== 's3_only',
          ...(remote ? { remote_key: `${settings.cold_archive.s3.prefix}/orgs/${org.slug}/otel-traces/dt=${day}/part-0001${ext}` } : {}),
          remote_synced: remote,
          created_at: `${isoDayOffset(d - 1)}T00:12:00Z`,
        },
        {
          org_id: org.id,
          org_slug: org.slug,
          dataset: 'waf-events',
          day_utc: day,
          part: `part-0001${ext}`,
          encrypted: enc,
          row_count: 1_940 + d * 215,
          size_bytes: (420 + d * 48) * 1024,
          sha256: `a7ffc6f8bf1ed76651c14756a061d662f580ff4de43b49fa82d80a4b80f8430${d}`,
          min_time: `${day}T00:01:12Z`,
          max_time: `${day}T23:58:40Z`,
          local_present: settings.cold_archive.mode !== 's3_only',
          ...(remote ? { remote_key: `${settings.cold_archive.s3.prefix}/orgs/${org.slug}/waf-events/dt=${day}/part-0001${ext}` } : {}),
          remote_synced: remote,
          created_at: `${isoDayOffset(d - 1)}T00:13:00Z`,
        },
      )
    }
    return out
  }

  on('GET', '/platform/telemetry', () => {
    if (!admin()) return err(403, 'forbidden', 'platform admin required')
    return json(200, platformView())
  })

  on('PUT', '/platform/telemetry', (_m, body) => {
    if (!admin()) return err(403, 'forbidden', 'platform admin required')
    if (!body || typeof body !== 'object') return err(422, 'invalid', 'invalid JSON body')

    const num = (v: unknown, def: number) => (v === undefined || v === null || v === 0 ? def : Number(v))
    const edgeHot = num(body.edge_hot_days, DEFAULTS.edge_hot_days)
    const edgeWarm = num(body.edge_warm_days, DEFAULTS.edge_warm_days)
    const m1h = num(body.metrics_1h_days, DEFAULTS.metrics_1h_days)
    const mWarm = num(body.metrics_warm_days, DEFAULTS.metrics_warm_days)
    const otelWarm = num(body.otel_warm_days, DEFAULTS.otel_warm_days)
    const wafWarm = num(body.waf_warm_days, DEFAULTS.waf_warm_days)
    const warmMaxMB = num(body.warm_max_mb_per_org, DEFAULTS.warm_max_mb_per_org)

    if (!Number.isInteger(edgeHot) || edgeHot < 7 || edgeHot > 90) return err(422, 'invalid', 'edge_hot_days must be 7 to 90', 'edge_hot_days')
    if (!Number.isInteger(edgeWarm) || edgeWarm < 30 || edgeWarm > 1095) return err(422, 'invalid', 'edge_warm_days must be 30 to 1095', 'edge_warm_days')
    if (edgeWarm < edgeHot) return err(422, 'invalid', 'edge_warm_days cannot be shorter than edge_hot_days', 'edge_warm_days')
    if (!Number.isInteger(m1h) || m1h < 7 || m1h > 90) return err(422, 'invalid', 'metrics_1h_days must be 7 to 90', 'metrics_1h_days')
    if (!Number.isInteger(mWarm) || mWarm < 30 || mWarm > 1095) return err(422, 'invalid', 'metrics_warm_days must be 30 to 1095', 'metrics_warm_days')
    if (!Number.isInteger(otelWarm) || otelWarm < 30 || otelWarm > 1095) return err(422, 'invalid', 'otel_warm_days must be 30 to 1095', 'otel_warm_days')
    if (!Number.isInteger(wafWarm) || wafWarm < 30 || wafWarm > 1095) return err(422, 'invalid', 'waf_warm_days must be 30 to 1095', 'waf_warm_days')
    if (!Number.isInteger(warmMaxMB) || warmMaxMB < 64 || warmMaxMB > 102400) return err(422, 'invalid', 'warm_max_mb_per_org must be 64 to 102400', 'warm_max_mb_per_org')

    const ca = body.cold_archive ?? settings.cold_archive
    const mode = String(ca.mode ?? 'off').trim().toLowerCase()
    if (!['off', 'local', 's3', 's3_only'].includes(mode)) {
      return err(422, 'invalid', 'cold_archive.mode must be off, local, s3, or s3_only', 'cold_archive.mode')
    }
    const coldRet = num(ca.retention_days, DEFAULTS.cold_retention_days)
    const coldMaxMB = num(ca.max_local_mb_per_org, DEFAULTS.cold_max_local_mb)
    if (!Number.isInteger(coldRet) || coldRet < 90 || coldRet > 1095) {
      return err(422, 'invalid', 'cold_archive.retention_days must be 90 to 1095', 'cold_archive.retention_days')
    }
    if (!Number.isInteger(coldMaxMB) || coldMaxMB < 64 || coldMaxMB > 102400) {
      return err(422, 'invalid', 'cold_archive.max_local_mb_per_org must be 64 to 102400', 'cold_archive.max_local_mb_per_org')
    }
    const enc = String(ca.encryption ?? 'encrypted').trim().toLowerCase()
    if (enc !== 'encrypted' && enc !== 'plaintext') {
      return err(422, 'invalid', 'cold_archive.encryption must be encrypted or plaintext', 'cold_archive.encryption')
    }
    const overflow = String(ca.overflow_policy ?? 'fifo_with_alert').trim().toLowerCase()
    if (overflow !== 'fifo_with_alert' && overflow !== 'pause_prune') {
      return err(422, 'invalid', 'cold_archive.overflow_policy must be fifo_with_alert or pause_prune', 'cold_archive.overflow_policy')
    }
    const rawDS: string[] = Array.isArray(ca.datasets) ? ca.datasets : ['otel-traces', 'waf-events']
    const datasets = Array.from(new Set(rawDS.map((d) => String(d).trim().toLowerCase()).filter(Boolean)))
    for (const d of datasets) {
      if (!VALID_DATASETS.has(d)) return err(422, 'invalid', `unknown cold_archive dataset ${d}`, 'cold_archive.datasets')
    }

    const s3In = ca.s3 ?? {}
    const endpoint = String(s3In.endpoint ?? '').trim()
    const bucket = String(s3In.bucket ?? '').trim()
    const region = String(s3In.region ?? '').trim()
    const prefix = String(s3In.prefix ?? '').trim().replace(/^\/+|\/+$/g, '') || 'berth-cold-archive'
    const forcePathStyle = Boolean(s3In.force_path_style)

    if (endpoint && !validHttpsOrigin(endpoint)) {
      return err(422, 'invalid', 'cold_archive.s3.endpoint must be an HTTPS origin', 'cold_archive.s3.endpoint')
    }
    if (bucket && !S3_BUCKET_RE.test(bucket)) {
      return err(422, 'invalid', 'cold_archive.s3.bucket must be a valid bucket name', 'cold_archive.s3.bucket')
    }
    if (region && BAD_REGION_RE.test(region)) {
      return err(422, 'invalid', 'cold_archive.s3.region contains invalid characters', 'cold_archive.s3.region')
    }
    if (prefix.includes('..') || BAD_PREFIX_RE.test(prefix)) {
      return err(422, 'invalid', 'cold_archive.s3.prefix contains invalid characters', 'cold_archive.s3.prefix')
    }
    const usesS3 = mode === 's3' || mode === 's3_only'
    if (usesS3 && (!endpoint || !bucket)) {
      return err(422, 'invalid', `cold_archive.s3.endpoint and bucket are required for ${mode} mode`, 'cold_archive.s3')
    }

    const ak = String(body.s3_access_key ?? '').trim()
    const sk = String(body.s3_secret_key ?? '').trim()
    const clear = Boolean(body.clear_s3_credentials)
    if (!clear && (ak !== '') !== (sk !== '')) {
      return err(422, 'invalid', 'both s3_access_key and s3_secret_key are required', 's3_access_key')
    }
    const prevEP = settings.cold_archive.s3.endpoint.replace(/\/+$/, '')
    const nextEP = endpoint.replace(/\/+$/, '')
    const prevBucket = settings.cold_archive.s3.bucket.trim()
    const nextBucket = bucket.trim()
    if (savedCreds !== null && !clear && ak === '' && sk === '') {
      if (nextEP !== '' && prevEP.toLowerCase() !== nextEP.toLowerCase()) {
        return err(422, 'invalid', 're-enter S3 credentials when changing cold_archive.s3.endpoint', 's3_access_key')
      }
      if (nextBucket !== '' && prevBucket.toLowerCase() !== nextBucket.toLowerCase()) {
        return err(422, 'invalid', 're-enter S3 credentials when changing cold_archive.s3.bucket', 's3_access_key')
      }
    }
    const willHaveCreds = clear ? false : ak && sk ? true : savedCreds !== null
    if (usesS3 && !willHaveCreds) {
      return err(422, 'invalid', 'S3 credentials are required for S3 cold archive mode', 's3_access_key')
    }

    if (clear) {
      savedCreds = null
    } else if (ak && sk) {
      savedCreds = { accessKey: ak, secretKey: sk }
    }

    settings = {
      edge_hot_days: edgeHot,
      edge_warm_days: edgeWarm,
      metrics_1h_days: m1h,
      metrics_warm_days: mWarm,
      otel_warm_days: otelWarm,
      waf_warm_days: wafWarm,
      warm_max_mb_per_org: warmMaxMB,
      cold_archive: {
        mode: mode as TelemetryPlatformSettings['cold_archive']['mode'],
        datasets: datasets.length ? datasets : ['otel-traces', 'waf-events'],
        retention_days: coldRet,
        max_local_mb_per_org: coldMaxMB,
        encryption: enc as TelemetryPlatformSettings['cold_archive']['encryption'],
        overflow_policy: overflow as TelemetryPlatformSettings['cold_archive']['overflow_policy'],
        s3: {
          endpoint,
          region,
          bucket,
          prefix,
          force_path_style: forcePathStyle,
          credentials_configured: savedCreds !== null,
          access_key_last4: savedCreds ? maskLast4(savedCreds.accessKey) : '',
        },
      },
    }
    setOtelWarmDays?.(otelWarm)
    return json(200, platformView())
  })

  on('GET', '/orgs/:org/telemetry/archives', (m, _b, url) => {
    const orgId = m[1]!
    const ds = (url.searchParams.get('dataset') ?? '').trim().toLowerCase()
    if (ds && !VALID_DATASETS.has(ds)) return err(422, 'invalid', 'dataset must be otel-traces or waf-events', 'dataset')
    const items = seededPartitions(orgId).filter((p) => !ds || p.dataset === ds)
    return json(200, { items })
  })

  on('POST', '/orgs/:org/telemetry/archives/export', (m, body) => {
    const r = role()
    if (r === 'viewer' || r === 'qa') return err(403, 'forbidden', 'requires eng or owner role')
    const orgId = m[1]!
    const ds = String(body?.dataset ?? '').trim().toLowerCase()
    const day = String(body?.day_utc ?? '').trim()
    if (!VALID_DATASETS.has(ds)) return err(422, 'invalid', 'dataset must be otel-traces or waf-events', 'dataset')
    if (!DAY_RE.test(day)) return err(422, 'invalid', 'day_utc must be YYYY-MM-DD', 'day_utc')

    const parts = seededPartitions(orgId).filter((p) => p.dataset === ds && p.day_utc === day)
    if (parts.length === 0) return err(404, 'not_found', 'archive partition not found')

    const partReq = String(body?.part ?? '').trim()
    const traceId = String(body?.trace_id ?? '').trim()
    const requestId = String(body?.request_id ?? '').trim()
    if (ds === 'waf-events' && traceId && !requestId) {
      return err(422, 'invalid', 'request_id is required for waf-events lookup', 'request_id')
    }
    if (traceId || requestId) {
      const startNS = Date.parse(`${day}T14:22:08Z`) * 1e6
      const items =
        ds === 'otel-traces'
          ? [
              {
                trace_id: traceId || '4bf92f3577b34da6a3ce929d0e0e4736',
                request_id: requestId || 'req_8f2c1a90',
                service_id: 'svc_web',
                environment_id: 'env_shop_prod',
                deployment_id: 'dep_shop_live',
                root_span_name: 'POST /checkout',
                http_method: 'POST',
                http_route: '/checkout',
                http_status: 502,
                status: 'error',
                started_at_ns: startNS,
                ended_at_ns: startNS + 842_000_000,
                duration_us: 842_000,
                span_count: 5,
                error_span_count: 3,
                error_type: 'PaymentTimeoutError',
                error_message: 'stripe charge timed out after 700ms (auth=***)',
                spans_json: '[]',
              },
            ]
          : [
              {
                event_id: `wev_arch_${day.replace(/-/g, '')}_1`,
                at_ns: Date.parse(`${day}T11:04:19Z`) * 1e6,
                project_id: 'prj_shop',
                service_id: 'svc_web',
                environment_id: 'env_shop_prod',
                request_id: requestId || 'req_8f2c1a90',
                host: 'shop.harbor.example',
                method: 'GET',
                client_ip: '198.51.100.23',
                action: 'block',
                matches_json: JSON.stringify([{ rule_id: 970001 }]),
                count: 3,
              },
            ]
      return json(200, { dataset: ds, day_utc: day, items })
    }

    const chosen = partReq ? parts.find((p) => p.part === partReq) : parts[0]
    if (!chosen) return err(404, 'not_found', 'archive partition not found')

    const bytes = new TextEncoder().encode(`PAR1\nmock-parquet:${orgId}:${ds}:${day}:${chosen.part}\nPAR1`)
    return new Response(bytes, {
      status: 200,
      headers: {
        'Content-Type': 'application/vnd.apache.parquet',
        'Content-Disposition': `attachment; filename="${chosen.org_slug}-${ds}-${day}.parquet"`,
        'Cache-Control': 'no-store',
      },
    })
  })

  on('GET', '/orgs/:org/projects/:project/waf/trend', (m, _b, url) => {
    const orgId = m[1]!
    const projectId = m[2]!
    const proj = F.projects.find((p) => p.org_id === orgId && p.id === projectId)
    if (!proj) return err(404, 'not_found', 'project not found')
    const rng = (url.searchParams.get('range') || '30d').trim().toLowerCase()
    const days = RANGE_DAYS[rng]
    if (!days) return err(422, 'invalid', 'invalid range', 'range')
    const serviceFilter = (url.searchParams.get('service') || '').trim()
    const envFilter = (url.searchParams.get('env') || '').trim()
    const to = new Date()
    const from = new Date(to.getTime() - days * 86_400_000)
    const items: WAFDailyStat[] = []
    if (projectId === 'prj_shop') {
      for (let i = days - 1; i >= 0; i--) {
        const day = `${isoDayOffset(i)}T00:00:00Z`
        const wave = 0.65 + 0.35 * Math.sin(i * 0.45) + (i % 17 === 0 ? 1.1 : 0)
        const blocked = Math.max(1, Math.round(28 * wave))
        const logged = Math.max(1, Math.round(46 * wave))
        items.push(
          { day, project_id: projectId, service_id: serviceFilter, environment_id: envFilter, action: 'block', rule_id: 0, count: blocked },
          { day, project_id: projectId, service_id: serviceFilter, environment_id: envFilter, action: 'log', rule_id: 0, count: logged },
        )
      }
    }
    return json(200, {
      range: rng,
      from: from.toISOString(),
      to: to.toISOString(),
      items,
    })
  })
}

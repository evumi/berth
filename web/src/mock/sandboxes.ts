// Mock handlers & WebSocket for Isolated Sandboxes (VITE_MOCK=1).
import type {
  CustomSandboxTemplate,
  Sandbox,
  SandboxFileEntry,
  SandboxPlatformSettings,
  SandboxPreviewPort,
  SandboxSnapshot,
  SandboxStartup,
  SandboxStartupInput,
  SandboxTemplate,
} from '@/lib/types'

type Handler = (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>

interface MockDeps {
  on: (method: string, pattern: string, h: Handler) => void
  json: (status: number, body: unknown) => Response
  err: (status: number, code: string, message: string, field?: string) => Response
  admin: () => boolean
  role: () => string
}

function bosunTemplate(key: string, name: string, description: string, image: string): SandboxTemplate {
  return {
    key,
    name,
    description,
    category: 'agent',
    image,
    default_cpu_milli: 1000,
    default_memory_mb: 2048,
    default_disk_mb: 10240,
    default_network_mode: 'internet',
    default_storage_mode: 'volume',
    default_lifecycle_mode: 'persistent',
    architectures: ['amd64'],
    default_startup: { argv: ['/usr/local/bin/bosun', 'daemon'], restart: 'always' },
  }
}

export const MOCK_SANDBOX_TEMPLATES: SandboxTemplate[] = [
  {
    key: 'claude-code',
    name: 'Claude Code',
    description: 'Anthropic Claude Code CLI with Git for isolated AI coding',
    category: 'agent',
    image: 'docker/sandbox-templates:claude-code-minimal',
    default_cpu_milli: 2000,
    default_memory_mb: 1024,
    default_disk_mb: 512,
    default_network_mode: 'allowlist',
    default_egress_allowlist: ['api.anthropic.com', 'github.com', 'api.github.com', 'registry.npmjs.org'],
    recommended_env_keys: ['ANTHROPIC_API_KEY'],
  },
  {
    key: 'codex',
    name: 'OpenAI Codex',
    description: 'OpenAI Codex CLI with Node.js, Python 3, and Git',
    category: 'agent',
    image: 'docker/sandbox-templates:codex',
    default_cpu_milli: 2000,
    default_memory_mb: 1024,
    default_disk_mb: 512,
    default_network_mode: 'allowlist',
    default_egress_allowlist: ['api.openai.com', 'chatgpt.com', 'github.com', 'api.github.com', 'registry.npmjs.org'],
    recommended_env_keys: ['OPENAI_API_KEY'],
  },
  bosunTemplate('bosun-claude-code', 'Bosun + Claude Code', 'Bosun machine running bosund with the Claude Code CLI', 'ghcr.io/evumi/berth-sandbox-bosun-claude-code:latest'),
  bosunTemplate('bosun-codex', 'Bosun + OpenAI Codex', 'Bosun machine running bosund with the OpenAI Codex CLI', 'ghcr.io/evumi/berth-sandbox-bosun-codex:latest'),
  { key: 'alpine', name: 'Alpine 3.21', description: 'Minimal Alpine Linux container (~3.6 MB, fastest cold start)', category: 'linux', image: 'alpine:3.21', default_cpu_milli: 1000, default_memory_mb: 512, default_disk_mb: 256 },
  { key: 'void', name: 'Void Linux', description: 'Minimal musl Void Linux (~19.5 MB) with xbps package manager', category: 'linux', image: 'ghcr.io/void-linux/void-musl:latest', default_cpu_milli: 1000, default_memory_mb: 512, default_disk_mb: 256 },
  { key: 'debian', name: 'Debian 12 Slim', description: 'Minimal Debian Bookworm slim glibc Linux (~28 MB)', category: 'linux', image: 'debian:bookworm-slim', default_cpu_milli: 1000, default_memory_mb: 512, default_disk_mb: 256 },
  { key: 'arch', name: 'Arch Linux', description: 'Minimal rolling Arch Linux base image with pacman', category: 'linux', image: 'archlinux:base', default_cpu_milli: 1000, default_memory_mb: 512, default_disk_mb: 256 },
  { key: 'base', name: 'Base (Ubuntu 24.04)', description: 'General-purpose Ubuntu 24.04 Linux environment', category: 'linux', image: 'ubuntu:24.04', default_cpu_milli: 1000, default_memory_mb: 512, default_disk_mb: 256 },
  { key: 'python', name: 'Python 3.13', description: 'Python 3.13 slim interpreter environment', category: 'runtime', image: 'python:3.13-slim', default_cpu_milli: 1000, default_memory_mb: 512, default_disk_mb: 256 },
  { key: 'node', name: 'Node.js 22', description: 'Node.js 22 LTS slim runtime', category: 'runtime', image: 'node:22-slim', default_cpu_milli: 1000, default_memory_mb: 512, default_disk_mb: 256 },
  { key: 'bun', name: 'Bun', description: 'Bun JavaScript and TypeScript runtime', category: 'runtime', image: 'oven/bun:1-slim', default_cpu_milli: 1000, default_memory_mb: 512, default_disk_mb: 256 },
  { key: 'go', name: 'Go 1.25', description: 'Go 1.25 Alpine toolchain', category: 'runtime', image: 'golang:1.25-alpine', default_cpu_milli: 1000, default_memory_mb: 512, default_disk_mb: 256 },
  { key: 'rust', name: 'Rust 1.86', description: 'Rust 1.86 slim toolchain', category: 'runtime', image: 'rust:1.86-slim', default_cpu_milli: 1000, default_memory_mb: 512, default_disk_mb: 256 },
]

const mockCustomTemplates: CustomSandboxTemplate[] = []

const now = Date.now()
const iso = (offsetMs: number) => new Date(now + offsetMs).toISOString()

let platformSettings: SandboxPlatformSettings = {
  allow_standard_runtime: false,
  prepull_templates: ['python', 'node'],
  warm_pool: {},
}

const mockSandboxes: Sandbox[] = [
  {
    id: 'sbx_pydemo0123456789abcd',
    org_id: 'org_harbor',
    created_by: 'usr_lin',
    name: 'data-analysis',
    template: 'python',
    image: 'python:3.13-slim',
    node_id: 'node_tokyo1',
    container_id: 'ctr_sbx_1',
    status: 'running',
    cpu_milli: 1000,
    memory_mb: 512,
    disk_mb: 256,
    pids_limit: 256,
    network_mode: 'allowlist',
    egress_allowlist: ['pypi.org', 'files.pythonhosted.org'],
    runtime_mode: 'runsc',
    rootfs_mode: 'readonly',
    env: [{ key: 'OPENAI_API_KEY', last4: '9f4a' }],
    preview_ports: [
      {
        container_port: 8000,
        hostname: 'pydemo01-8000.harbor.preview.berth.example.com',
        protected: true,
        created_at: iso(-120_000),
      },
    ],
    idle_timeout_seconds: 900,
    last_activity_at: iso(-30_000),
    expires_at: iso(870_000),
    hard_expires_at: iso(23 * 3600_000),
    usage: { cpu_milli: 42, memory_mb: 68, sampled_at: iso(-5_000) },
    created_at: iso(-3600_000),
  },
  {
    id: 'sbx_node029876543210wxyz',
    org_id: 'org_harbor',
    created_by: 'usr_lin',
    name: 'vite-preview',
    template: 'node',
    image: 'node:22-slim',
    node_id: 'node_tokyo1',
    container_id: 'ctr_sbx_2',
    status: 'stopped',
    cpu_milli: 2000,
    memory_mb: 1024,
    disk_mb: 512,
    pids_limit: 256,
    network_mode: 'isolated',
    runtime_mode: 'runsc',
    rootfs_mode: 'readonly',
    env: [],
    idle_timeout_seconds: 300,
    last_activity_at: iso(-7200_000),
    expires_at: iso(-6900_000),
    hard_expires_at: iso(16 * 3600_000),
    created_at: iso(-8000_000),
    stopped_at: iso(-6900_000),
  },
  {
    id: 'sbx_bosundemo012345678',
    org_id: 'org_harbor',
    created_by: 'usr_lin',
    name: 'bosun-machine',
    template: 'bosun-claude-code',
    image: 'ghcr.io/evumi/berth-sandbox-bosun-claude-code:latest',
    node_id: 'node_tokyo1',
    status: 'stopped',
    cpu_milli: 1000,
    memory_mb: 2048,
    disk_mb: 10240,
    pids_limit: 256,
    network_mode: 'internet',
    runtime_mode: 'runsc',
    rootfs_mode: 'readonly',
    storage_mode: 'volume',
    lifecycle_mode: 'persistent',
    idle_action: 'stop',
    volume_name: 'bsx-vol-bosundemo',
    env: [],
    startup: {
      argv: ['/usr/local/bin/bosun', 'daemon'],
      cwd: '/home/user',
      env: [{ key: 'BOSUN_TOKEN', last4: '7c1e' }],
      restart: 'always',
    },
    idle_timeout_seconds: 900,
    last_activity_at: iso(-5400_000),
    expires_at: iso(-4500_000),
    created_at: iso(-9000_000),
    stopped_at: iso(-4500_000),
  },
]

const mockSnapshots: SandboxSnapshot[] = [
  {
    id: 'snx_pybase001234567890',
    org_id: 'org_harbor',
    sandbox_id: 'sbx_pydemo0123456789abcd',
    name: 'python-pandas-venv',
    template: 'python',
    image: 'python:3.13-slim',
    storage_key: 'sandboxes/org_harbor/snx_pybase001234567890.tar.gz.enc',
    sha256: '4a7f902bc1e39d12894a6f20b0c1d2e3',
    size_bytes: 18_432_100,
    created_by: 'usr_lin',
    created_at: iso(-1800_000),
  },
]

const mockFiles = new Map<string, Map<string, string>>([
  [
    'sbx_pydemo0123456789abcd',
    new Map([
      ['/home/user/main.py', 'import sys\nprint("Hello from isolated gVisor sandbox!", sys.version)\n'],
      ['/home/user/notes.md', '# Sandbox Workspace\n\nFiles under `/home/user` live in a bounded tmpfs mount.\n'],
      ['/home/user/src/utils.py', 'def add(a: int, b: int) -> int:\n    return a + b\n'],
      ['/tmp/scratch.txt', 'ephemeral scratch file\n'],
    ]),
  ],
])

function filesFor(sandboxId: string): Map<string, string> {
  let m = mockFiles.get(sandboxId)
  if (!m) {
    m = new Map([['/home/user/README.md', '# New sandbox\n']])
    mockFiles.set(sandboxId, m)
  }
  return m
}

function listDir(sandboxId: string, dirPath: string): SandboxFileEntry[] {
  const clean = dirPath === '/' ? '/' : dirPath.replace(/\/+$/, '')
  const prefix = clean === '/' ? '/' : `${clean}/`
  const entries = new Map<string, SandboxFileEntry>()
  const m = filesFor(sandboxId)
  for (const [fullPath, content] of m.entries()) {
    if (!fullPath.startsWith(prefix)) continue
    const rest = fullPath.slice(prefix.length)
    if (!rest) continue
    const slash = rest.indexOf('/')
    if (slash >= 0) {
      const name = rest.slice(0, slash)
      const path = `${prefix}${name}`
      if (!entries.has(path)) {
        entries.set(path, { name, path, is_dir: true, size: 0, mode: 'drwxr-xr-x', mod_time: new Date().toISOString() })
      }
    } else {
      entries.set(fullPath, {
        name: rest,
        path: fullPath,
        is_dir: false,
        size: new TextEncoder().encode(content).length,
        mode: '-rw-r--r--',
        mod_time: new Date().toISOString(),
      })
    }
  }
  return Array.from(entries.values()).sort((a, b) => (a.is_dir !== b.is_dir ? (a.is_dir ? -1 : 1) : a.name.localeCompare(b.name)))
}

function mockStartup(input?: SandboxStartupInput): SandboxStartup | undefined {
  if (!input) return undefined
  return {
    argv: input.argv,
    cwd: input.cwd || '/home/user',
    env: Object.entries(input.env ?? {}).map(([key, val]) => ({ key, last4: val.length > 4 ? val.slice(-4) : val })),
    restart: input.restart ?? 'on-failure',
  }
}

let seq = 100
function nextId(prefix: string) {
  return `${prefix}_mock${(++seq).toString(36).padStart(12, '0')}`
}

export function installSandboxesMock({ on, json, err, admin, role }: MockDeps) {
  const requireOperate = () => {
    const r = role()
    if (r === 'viewer' || r === 'qa') return err(403, 'forbidden', 'Engineer or owner role required')
    return null
  }

  on('GET', '/platform/sandboxes/settings', () => {
    if (!admin()) return err(403, 'forbidden', 'Platform admin required')
    return json(200, platformSettings)
  })
  on('PUT', '/platform/sandboxes/settings', (_m, b) => {
    if (!admin()) return err(403, 'forbidden', 'Platform admin required')
    platformSettings = {
      allow_standard_runtime: Boolean(b?.allow_standard_runtime),
      prepull_templates: Array.isArray(b?.prepull_templates) ? b.prepull_templates : [],
      warm_pool: b?.warm_pool && typeof b.warm_pool === 'object' ? b.warm_pool : {},
    }
    return json(200, platformSettings)
  })

  on('GET', '/orgs/:org/sandboxes/templates', (m) =>
    json(200, {
      items: MOCK_SANDBOX_TEMPLATES,
      custom_templates: mockCustomTemplates.filter((t) => t.org_id === m[1]),
      next: '',
      defaults: {
        cpu_milli: 1000,
        memory_mb: 512,
        disk_mb: 256,
        pids_limit: 256,
        idle_timeout_seconds: 300,
        hard_lifetime_seconds: 86400,
        max_preview_ports: 2,
        max_file_bytes: 4 * 1024 * 1024,
        allow_standard_runtime: platformSettings.allow_standard_runtime,
      },
    }),
  )

  on('POST', '/orgs/:org/sandboxes/templates', (m, b) => {
    const denied = requireOperate()
    if (denied) return denied
    const nowStr = new Date().toISOString()
    const envMeta =
      b?.env && typeof b.env === 'object'
        ? Object.entries(b.env as Record<string, string>).map(([key, val]) => ({
            key,
            last4: val.length > 4 ? val.slice(-4) : val,
          }))
        : []
    const tpl: CustomSandboxTemplate = {
      id: nextId('stpl'),
      org_id: m[1]!,
      created_by: 'usr_lin',
      name: String(b?.name || '').trim(),
      description: b?.description ? String(b.description).trim() : undefined,
      image: String(b?.image || '').trim(),
      registry_credential_id: b?.registry_credential_id || undefined,
      cpu_milli: Number(b?.cpu_milli) || 1000,
      memory_mb: Number(b?.memory_mb) || 512,
      disk_mb: Number(b?.disk_mb) || 256,
      pids_limit: Number(b?.pids_limit) || 256,
      network_mode: b?.network_mode || 'isolated',
      egress_allowlist: b?.network_mode === 'allowlist' ? (b?.egress_allowlist ?? []) : undefined,
      runtime_mode: b?.runtime_mode || 'runsc',
      rootfs_mode: b?.rootfs_mode || 'readonly',
      idle_timeout_seconds: Number(b?.idle_timeout_seconds) || 300,
      env: envMeta,
      created_at: nowStr,
      updated_at: nowStr,
    }
    mockCustomTemplates.unshift(tpl)
    return json(201, tpl)
  })

  on('PATCH', '/orgs/:org/sandboxes/templates/:template', (m, b) => {
    const denied = requireOperate()
    if (denied) return denied
    const tpl = mockCustomTemplates.find((t) => t.org_id === m[1] && t.id === m[2])
    if (!tpl) return err(404, 'not_found', 'template not found')
    if (b?.name !== undefined) tpl.name = String(b.name).trim()
    if (b?.description !== undefined) tpl.description = String(b.description).trim() || undefined
    if (b?.image !== undefined) tpl.image = String(b.image).trim()
    if (b?.network_mode !== undefined) {
      tpl.network_mode = b.network_mode
      if (b.network_mode !== 'allowlist' && b?.egress_allowlist === undefined) tpl.egress_allowlist = undefined
    }
    if (b?.egress_allowlist !== undefined) tpl.egress_allowlist = b.egress_allowlist
    if (b?.cpu_milli !== undefined) tpl.cpu_milli = Number(b.cpu_milli) || tpl.cpu_milli
    if (b?.memory_mb !== undefined) tpl.memory_mb = Number(b.memory_mb) || tpl.memory_mb
    if (b?.disk_mb !== undefined) tpl.disk_mb = Number(b.disk_mb) || tpl.disk_mb
    if (b?.pids_limit !== undefined) tpl.pids_limit = Number(b.pids_limit) || tpl.pids_limit
    if (b?.rootfs_mode !== undefined) tpl.rootfs_mode = b.rootfs_mode
    if (b?.runtime_mode !== undefined) tpl.runtime_mode = b.runtime_mode
    if (b?.idle_timeout_seconds !== undefined) tpl.idle_timeout_seconds = Number(b.idle_timeout_seconds) || tpl.idle_timeout_seconds
    if (b?.env && typeof b.env === 'object') {
      tpl.env = Object.entries(b.env as Record<string, string>).map(([key, val]) => ({
        key,
        last4: val.length > 4 ? val.slice(-4) : val,
      }))
    }
    tpl.updated_at = new Date().toISOString()
    return json(200, tpl)
  })

  on('DELETE', '/orgs/:org/sandboxes/templates/:template', (m) => {
    const denied = requireOperate()
    if (denied) return denied
    const idx = mockCustomTemplates.findIndex((t) => t.org_id === m[1] && t.id === m[2])
    if (idx < 0) return err(404, 'not_found', 'template not found')
    mockCustomTemplates.splice(idx, 1)
    return new Response(null, { status: 204 })
  })

  on('GET', '/orgs/:org/sandboxes/snapshots', (m) =>
    json(200, { items: mockSnapshots.filter((s) => s.org_id === m[1]), next: '' }),
  )

  on('DELETE', '/orgs/:org/sandboxes/snapshots/:snapshot', (m) => {
    const denied = requireOperate()
    if (denied) return denied
    const idx = mockSnapshots.findIndex((s) => s.org_id === m[1] && s.id === m[2])
    if (idx < 0) return err(404, 'not_found', 'snapshot not found')
    mockSnapshots.splice(idx, 1)
    return new Response(null, { status: 204 })
  })

  on('GET', '/orgs/:org/sandboxes', (m, _b, url) => {
    const status = url.searchParams.get('status') || ''
    const nodeId = url.searchParams.get('node_id') || ''
    const items = mockSandboxes.filter(
      (s) => s.org_id === m[1] && (!status || s.status === status) && (!nodeId || s.node_id === nodeId),
    )
    return json(200, { items, next: '' })
  })

  on('GET', '/orgs/:org/sandboxes/:id/stats', (m) => {
    const sbx = mockSandboxes.find((s) => s.org_id === m[1] && s.id === m[2])
    if (!sbx) return err(404, 'not_found', 'sandbox not found')
    const running = sbx.status === 'running'
    return json(200, {
      cpu_milli: running ? (sbx.usage?.cpu_milli ?? 18) : 0,
      memory_mb: running ? (sbx.usage?.memory_mb ?? 48) : 0,
      sampled_at: new Date().toISOString(),
      mounts: [
        { path: '/home/user', label: 'workspace', fstype: 'tmpfs', read_only: false, used_bytes: running ? 3_407_872 : -1, limit_bytes: sbx.disk_mb * 1024 * 1024 },
        { path: '/tmp', label: 'tmp', fstype: 'tmpfs', read_only: false, used_bytes: running ? 65_536 : -1, limit_bytes: Math.min(256, Math.max(32, Math.floor((sbx.disk_mb || 256) / 2))) * 1024 * 1024 },
        { path: '/', label: 'rootfs', fstype: 'overlay', read_only: sbx.rootfs_mode !== 'writable', used_bytes: -1, limit_bytes: 0 },
      ],
    })
  })

  on('POST', '/orgs/:org/sandboxes', (m, b) => {
    const denied = requireOperate()
    if (denied) return denied
    const tpl = MOCK_SANDBOX_TEMPLATES.find((t) => t.key === b?.template)
    const ctpl = b?.template_id ? mockCustomTemplates.find((t) => t.org_id === m[1] && t.id === b.template_id) : undefined
    const image = b?.image || ctpl?.image || tpl?.image || 'python:3.13-slim'
    const nowTs = Date.now()
    const idle = Number(b?.idle_timeout_seconds) || ctpl?.idle_timeout_seconds || 300
    const envMeta =
      b?.env && typeof b.env === 'object'
        ? Object.entries(b.env as Record<string, string>).map(([key, val]) => ({
            key,
            last4: val.length > 4 ? val.slice(-4) : val,
          }))
        : (ctpl?.env ?? [])
    const sbx: Sandbox = {
      id: nextId('sbx'),
      org_id: m[1]!,
      created_by: 'usr_lin',
      name: b?.name || undefined,
      template: ctpl?.name || tpl?.key || undefined,
      image,
      registry_credential_id: b?.registry_credential_id || ctpl?.registry_credential_id || undefined,
      node_id: b?.node_id || 'node_tokyo1',
      container_id: nextId('ctr'),
      status: 'running',
      cpu_milli: Number(b?.cpu_milli) || ctpl?.cpu_milli || tpl?.default_cpu_milli || 1000,
      memory_mb: Number(b?.memory_mb) || ctpl?.memory_mb || tpl?.default_memory_mb || 512,
      disk_mb: Number(b?.disk_mb) || ctpl?.disk_mb || tpl?.default_disk_mb || 256,
      pids_limit: Number(b?.pids_limit) || ctpl?.pids_limit || 256,
      network_mode: b?.network_mode || ctpl?.network_mode || 'isolated',
      egress_allowlist: (b?.network_mode || ctpl?.network_mode) === 'allowlist' ? (b?.egress_allowlist ?? ctpl?.egress_allowlist ?? []) : undefined,
      runtime_mode: b?.runtime_mode || ctpl?.runtime_mode || 'runsc',
      rootfs_mode: b?.rootfs_mode || ctpl?.rootfs_mode || 'readonly',
      env: envMeta,
      preview_ports: [],
      storage_mode: b?.storage_mode || tpl?.default_storage_mode || 'tmpfs',
      lifecycle_mode: b?.lifecycle_mode || tpl?.default_lifecycle_mode || 'ephemeral',
      startup: mockStartup(b?.startup ?? tpl?.default_startup),
      from_snapshot_id: b?.from_snapshot_id || undefined,
      idle_timeout_seconds: idle,
      last_activity_at: new Date(nowTs).toISOString(),
      expires_at: new Date(nowTs + idle * 1000).toISOString(),
      hard_expires_at: new Date(nowTs + 24 * 3600_000).toISOString(),
      created_at: new Date(nowTs).toISOString(),
    }
    mockSandboxes.unshift(sbx)
    filesFor(sbx.id)
    return json(201, sbx)
  })

  on('GET', '/orgs/:org/sandboxes/:sandbox', (m) => {
    const sbx = mockSandboxes.find((s) => s.org_id === m[1] && s.id === m[2])
    if (!sbx) return err(404, 'not_found', 'sandbox not found')
    if (!sbx.startup) return json(200, sbx)
    const status = { state: sbx.status === 'running' ? 'running' : 'stopped', restart_count: 0 }
    return json(200, { ...sbx, startup: { ...sbx.startup, status } })
  })

  on('PATCH', '/orgs/:org/sandboxes/:sandbox', (m, b) => {
    const denied = requireOperate()
    if (denied) return denied
    const sbx = mockSandboxes.find((s) => s.org_id === m[1] && s.id === m[2])
    if (!sbx) return err(404, 'not_found', 'sandbox not found')
    const ctpl = b?.template_id ? mockCustomTemplates.find((t) => t.org_id === m[1] && t.id === b.template_id) : undefined
    const tpl = MOCK_SANDBOX_TEMPLATES.find((t) => t.key === b?.template)
    const image: string | undefined = String(b?.image ?? '').trim() || ctpl?.image || tpl?.image
    const credChanges = b?.registry_credential_id !== undefined && b.registry_credential_id !== (sbx.registry_credential_id ?? '')
    const imageChanges = image !== undefined && image !== sbx.image
    if (role() !== 'owner' && (credChanges || (sbx.registry_credential_id && imageChanges))) {
      return err(403, 'forbidden', 'only owners can change image pull credentials')
    }
    if (sbx.storage_mode !== 'volume' || sbx.status !== 'stopped') {
      return err(409, 'conflict', 'the image can only be changed for a stopped volume sandbox')
    }
    if (!image && b?.registry_credential_id === undefined) return err(422, 'invalid', 'image is required', 'image')
    if (image) {
      sbx.image = image
      sbx.template = ctpl?.name || tpl?.key || (b?.image ? undefined : sbx.template)
    }
    if (b?.registry_credential_id !== undefined) sbx.registry_credential_id = b.registry_credential_id || undefined
    return json(200, sbx)
  })

  on('POST', '/orgs/:org/sandboxes/:sandbox/exec', (m, b) => {
    const denied = requireOperate()
    if (denied) return denied
    const sbx = mockSandboxes.find((s) => s.org_id === m[1] && s.id === m[2])
    if (!sbx) return err(404, 'not_found', 'sandbox not found')
    if (sbx.status !== 'running') return err(409, 'conflict', 'sandbox is not running')
    const cmd = typeof b?.cmd === 'string' ? b.cmd : Array.isArray(b?.argv) ? b.argv.join(' ') : ''
    sbx.last_activity_at = new Date().toISOString()
    const hardMs = sbx.hard_expires_at ? Date.parse(sbx.hard_expires_at) : Number.POSITIVE_INFINITY
    sbx.expires_at = new Date(Math.min(Date.now() + sbx.idle_timeout_seconds * 1000, hardMs)).toISOString()
    return json(200, {
      stdout: cmd.trim() ? `$ ${cmd}\nMock output from ${sbx.name || sbx.id}\n` : '',
      stderr: '',
      exit_code: 0,
      duration_ms: 18,
      timed_out: false,
      truncated: false,
    })
  })

  on('GET', '/orgs/:org/sandboxes/:sandbox/files', (m, _b, url) => {
    const denied = requireOperate()
    if (denied) return denied
    const sbx = mockSandboxes.find((s) => s.org_id === m[1] && s.id === m[2])
    if (!sbx) return err(404, 'not_found', 'sandbox not found')
    const path = url.searchParams.get('path') || '/home/user'
    if (url.searchParams.get('list') === '1') {
      return json(200, { path, entries: listDir(sbx.id, path), truncated: false })
    }
    const content = filesFor(sbx.id).get(path)
    if (content === undefined) return err(404, 'not_found', 'file not found')
    const enc = (url.searchParams.get('encoding') || 'utf8').toLowerCase()
    const bytes = new TextEncoder().encode(content)
    if (enc === 'base64') {
      let bin = ''
      for (let i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i]!)
      return json(200, {
        path,
        content: btoa(bin),
        encoding: 'base64',
        size: bytes.length,
        truncated: false,
      })
    }
    return json(200, {
      path,
      content,
      encoding: 'utf8',
      size: bytes.length,
      truncated: false,
    })
  })

  on('PUT', '/orgs/:org/sandboxes/:sandbox/files', (m, b) => {
    const denied = requireOperate()
    if (denied) return denied
    const sbx = mockSandboxes.find((s) => s.org_id === m[1] && s.id === m[2])
    if (!sbx) return err(404, 'not_found', 'sandbox not found')
    const path = String(b?.path || '')
    const content = String(b?.content ?? '')
    if (!path.startsWith('/')) return err(422, 'invalid', 'path must be absolute', 'path')
    filesFor(sbx.id).set(path, content)
    return json(200, { path, size: new TextEncoder().encode(content).length })
  })

  on('DELETE', '/orgs/:org/sandboxes/:sandbox/files', (m, _b, url) => {
    const denied = requireOperate()
    if (denied) return denied
    const sbx = mockSandboxes.find((s) => s.org_id === m[1] && s.id === m[2])
    if (!sbx) return err(404, 'not_found', 'sandbox not found')
    const path = url.searchParams.get('path') || ''
    const files = filesFor(sbx.id)
    files.delete(path)
    for (const k of Array.from(files.keys())) {
      if (k.startsWith(path + '/')) files.delete(k)
    }
    return new Response(null, { status: 204 })
  })

  on('PATCH', '/orgs/:org/sandboxes/:sandbox/timeout', (m, b) => {
    const denied = requireOperate()
    if (denied) return denied
    const sbx = mockSandboxes.find((s) => s.org_id === m[1] && s.id === m[2])
    if (!sbx) return err(404, 'not_found', 'sandbox not found')
    const sec = Number(b?.idle_timeout_seconds)
    if (!Number.isFinite(sec) || sec < 60 || sec > 3600) return err(422, 'invalid', 'idle_timeout_seconds must be 60–3600', 'idle_timeout_seconds')
    sbx.idle_timeout_seconds = sec
    sbx.last_activity_at = new Date().toISOString()
    const hardMs = sbx.hard_expires_at ? Date.parse(sbx.hard_expires_at) : Number.POSITIVE_INFINITY
    sbx.expires_at = new Date(Math.min(Date.now() + sec * 1000, hardMs)).toISOString()
    return json(200, sbx)
  })

  on('POST', '/orgs/:org/sandboxes/:sandbox/kill', (m) => {
    const denied = requireOperate()
    if (denied) return denied
    const sbx = mockSandboxes.find((s) => s.org_id === m[1] && s.id === m[2])
    if (!sbx) return err(404, 'not_found', 'sandbox not found')
    sbx.status = 'stopped'
    sbx.stopped_at = new Date().toISOString()
    sbx.preview_ports = []
    return json(200, sbx)
  })

  on('DELETE', '/orgs/:org/sandboxes/:sandbox', (m) => {
    const denied = requireOperate()
    if (denied) return denied
    const idx = mockSandboxes.findIndex((s) => s.org_id === m[1] && s.id === m[2])
    if (idx < 0) return err(404, 'not_found', 'sandbox not found')
    mockSandboxes.splice(idx, 1)
    return new Response(null, { status: 204 })
  })

  on('POST', '/orgs/:org/sandboxes/:sandbox/ports', (m, b) => {
    const denied = requireOperate()
    if (denied) return denied
    const sbx = mockSandboxes.find((s) => s.org_id === m[1] && s.id === m[2])
    if (!sbx) return err(404, 'not_found', 'sandbox not found')
    const portNum = Number(b?.container_port)
    if (!Number.isInteger(portNum) || portNum < 1 || portNum > 65535) return err(422, 'invalid', 'invalid container_port', 'container_port')
    const short = sbx.id.replace(/^sbx_/, '').slice(0, 8)
    const hostname = `${short}-${portNum}.harbor.preview.berth.example.com`
    const entry: SandboxPreviewPort = {
      container_port: portNum,
      hostname,
      protected: b?.protected !== false,
      created_at: new Date().toISOString(),
    }
    sbx.preview_ports = [...(sbx.preview_ports ?? []).filter((p) => p.container_port !== portNum), entry]
    return json(201, {
      port: entry,
      url: `https://${hostname}`,
      ...(entry.protected ? { access_token: `sbx_tok_${Math.random().toString(36).slice(2, 14)}` } : {}),
    })
  })

  on('DELETE', '/orgs/:org/sandboxes/:sandbox/ports/:port', (m) => {
    const denied = requireOperate()
    if (denied) return denied
    const sbx = mockSandboxes.find((s) => s.org_id === m[1] && s.id === m[2])
    if (!sbx) return err(404, 'not_found', 'sandbox not found')
    const portNum = Number(m[3])
    sbx.preview_ports = (sbx.preview_ports ?? []).filter((p) => p.container_port !== portNum)
    return new Response(null, { status: 204 })
  })

  on('POST', '/orgs/:org/sandboxes/:sandbox/snapshots', (m, b) => {
    const denied = requireOperate()
    if (denied) return denied
    const sbx = mockSandboxes.find((s) => s.org_id === m[1] && s.id === m[2])
    if (!sbx) return err(404, 'not_found', 'sandbox not found')
    const name = String(b?.name || '').trim()
    if (!name) return err(422, 'invalid', 'snapshot name is required', 'name')
    const snap: SandboxSnapshot = {
      id: nextId('snx'),
      org_id: m[1]!,
      sandbox_id: sbx.id,
      name,
      template: sbx.template,
      image: sbx.image,
      storage_key: `sandboxes/${m[1]}/${name}.tar.gz.enc`,
      sha256: 'e3b0c44298fc1c149afbf4c8996fb924',
      size_bytes: 2_048_576,
      created_by: 'usr_lin',
      created_at: new Date().toISOString(),
    }
    mockSnapshots.unshift(snap)
    return json(201, snap)
  })
}

export class MockSandboxExecWebSocket {
  static readonly CONNECTING = 0
  static readonly OPEN = 1
  static readonly CLOSING = 2
  static readonly CLOSED = 3
  readyState = 0
  onopen: ((e: Event) => void) | null = null
  onmessage: ((e: MessageEvent) => void) | null = null
  onclose: ((e: CloseEvent) => void) | null = null
  onerror: ((e: Event) => void) | null = null
  private timer: ReturnType<typeof setTimeout> | null = null

  constructor(_url: string) {
    setTimeout(() => {
      if (this.readyState !== 0) return
      this.readyState = 1
      this.onopen?.(new Event('open'))
    }, 80)
  }

  send(data: string) {
    if (this.readyState !== 1) return
    try {
      const msg = JSON.parse(data) as { type?: string; cmd?: string; cwd?: string }
      if (msg.type === 'cancel') {
        if (this.timer) {
          clearTimeout(this.timer)
          this.timer = null
          this.emit({ type: 'stderr', data: '^C cancelled\n' })
          this.emit({ type: 'exit', exit_code: 130, duration_ms: 42, timed_out: false, truncated: false, error_code: '', error_message: '' })
        }
        return
      }
      if (msg.type === 'exec') {
        const cmd = (msg.cmd ?? '').trim()
        const cwd = msg.cwd || '/home/user'
        const started = Date.now()
        this.emit({ type: 'stdout', data: `[${cwd}] $ ${cmd}\n` })
        this.timer = setTimeout(() => {
          this.timer = null
          if (cmd.startsWith('fail')) {
            this.emit({ type: 'stderr', data: 'mock command failed\n' })
            this.emit({ type: 'exit', exit_code: 1, duration_ms: Date.now() - started, timed_out: false, truncated: false, error_code: '', error_message: '' })
          } else {
            this.emit({ type: 'stdout', data: `ok (${cmd || 'noop'})\n` })
            this.emit({ type: 'exit', exit_code: 0, duration_ms: Date.now() - started, timed_out: false, truncated: false, error_code: '', error_message: '' })
          }
        }, 120)
      }
    } catch {
      // ignore malformed frame
    }
  }

  close(code = 1000) {
    if (this.timer) clearTimeout(this.timer)
    if (this.readyState >= 2) return
    this.readyState = 3
    setTimeout(() => this.onclose?.(new CloseEvent('close', { code, wasClean: true })), 0)
  }

  private emit(payload: unknown) {
    if (this.readyState !== 1) return
    this.onmessage?.(new MessageEvent('message', { data: JSON.stringify(payload) }))
  }
}

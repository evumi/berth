import * as React from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import {
  ArrowLeft,
  ArrowUp,
  Camera,
  ChevronDown,
  ChevronRight,
  Container,
  Globe,
  KeyRound,
  Layers,
  Plus,
  Search,
  ShieldCheck,
  ShieldOff,
  Trash2,
} from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { can } from '@/lib/rbac'
import type {
  CustomSandboxTemplate,
  Role,
  Sandbox,
  SandboxCreateInput,
  SandboxNetworkMode,
  SandboxRootfsMode,
  SandboxRuntimeMode,
  SandboxSnapshot,
  SandboxTemplate,
} from '@/lib/types'
import { cn, fmtBytes, fmtCpu, fmtMem } from '@/lib/utils'
import { errorText, useT } from '@/i18n'
import { useSandboxText } from '@/i18n/sandboxes'
import { toastError, useMe, useOrgRole } from '@/components/shell'
import { Mono } from '@/components/common'
import { SandboxTemplateIcon } from '@/components/sandbox-icons'
import { Badge, Chip } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Callout, toast } from '@/components/ui/feedback'
import { Field, Input, NativeSelect, Textarea } from '@/components/ui/input'

/** Matches backend GET /orgs/{org}/registry-credentials RBAC (owner only). */
export function canListSandboxRegistryCredentials(role: Role): boolean {
  return can(role, 'owner')
}

const FALLBACK_TEMPLATES: SandboxTemplate[] = [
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
  { key: 'alpine', name: 'Alpine 3.21', description: 'Minimal Alpine Linux container (~3.6 MB)', category: 'linux', image: 'alpine:3.21', default_cpu_milli: 1000, default_memory_mb: 512, default_disk_mb: 256 },
  { key: 'void', name: 'Void Linux', description: 'Minimal musl Void Linux (~19.5 MB)', category: 'linux', image: 'ghcr.io/void-linux/void-musl:latest', default_cpu_milli: 1000, default_memory_mb: 512, default_disk_mb: 256 },
  { key: 'debian', name: 'Debian 12 Slim', description: 'Minimal Debian 12 slim glibc Linux (~28 MB)', category: 'linux', image: 'debian:bookworm-slim', default_cpu_milli: 1000, default_memory_mb: 512, default_disk_mb: 256 },
  { key: 'arch', name: 'Arch Linux', description: 'Minimal rolling Arch Linux base image', category: 'linux', image: 'archlinux:base', default_cpu_milli: 1000, default_memory_mb: 512, default_disk_mb: 256 },
  { key: 'base', name: 'Base (Ubuntu 24.04)', description: 'Ubuntu 24.04 Linux environment', category: 'linux', image: 'ubuntu:24.04', default_cpu_milli: 1000, default_memory_mb: 512, default_disk_mb: 256 },
  { key: 'python', name: 'Python 3.13', description: 'Python 3.13 slim interpreter', category: 'runtime', image: 'python:3.13-slim', default_cpu_milli: 1000, default_memory_mb: 512, default_disk_mb: 256 },
  { key: 'node', name: 'Node.js 22', description: 'Node.js 22 LTS slim runtime', category: 'runtime', image: 'node:22-slim', default_cpu_milli: 1000, default_memory_mb: 512, default_disk_mb: 256 },
  { key: 'bun', name: 'Bun', description: 'Bun JS/TS runtime', category: 'runtime', image: 'oven/bun:1-slim', default_cpu_milli: 1000, default_memory_mb: 512, default_disk_mb: 256 },
  { key: 'go', name: 'Go 1.25', description: 'Go 1.25 Alpine toolchain', category: 'runtime', image: 'golang:1.25-alpine', default_cpu_milli: 1000, default_memory_mb: 512, default_disk_mb: 256 },
  { key: 'rust', name: 'Rust 1.86', description: 'Rust 1.86 slim toolchain', category: 'runtime', image: 'rust:1.86-slim', default_cpu_milli: 1000, default_memory_mb: 512, default_disk_mb: 256 },
]

const CATEGORY_ORDER = ['agent', 'linux', 'runtime'] as const
const ENV_KEY_RE = /^[A-Za-z_][A-Za-z0-9_]{0,127}$/
const TIMEOUT_PRESETS = [300, 900, 1800, 3600] as const

interface EnvRow {
  id: number
  key: string
  value: string
}

function parseAllowlist(raw: string): string[] {
  return Array.from(
    new Set(
      raw
        .split(/[\s,]+/)
        .map((s) => s.trim().toLowerCase().replace(/\.$/, ''))
        .filter(Boolean),
    ),
  )
}

/** Heuristic: detects whether a search string looks like a Docker/OCI image reference. */
export function looksLikeImageRef(raw: string): boolean {
  const s = raw.trim()
  if (!s || /\s/.test(s)) return false
  return s.includes(':') || s.includes('/')
}

function templateCategory(tpl: SandboxTemplate): (typeof CATEGORY_ORDER)[number] {
  if (tpl.category === 'agent' || tpl.category === 'linux' || tpl.category === 'runtime') {
    return tpl.category
  }
  if (tpl.key === 'claude-code' || tpl.key === 'codex') return 'agent'
  if (tpl.key === 'alpine' || tpl.key === 'void' || tpl.key === 'debian' || tpl.key === 'arch' || tpl.key === 'base') {
    return 'linux'
  }
  return 'runtime'
}

export function SandboxCreateDialog({
  org,
  open,
  onOpenChange,
  initialSnapshot,
  initialCustomTemplate,
  snapshots = [],
  onCreateCustomTemplate,
  onCreated,
}: {
  org: string
  open: boolean
  onOpenChange: (v: boolean) => void
  initialSnapshot?: SandboxSnapshot | null
  initialCustomTemplate?: CustomSandboxTemplate | null
  snapshots?: SandboxSnapshot[]
  onCreateCustomTemplate?: () => void
  onCreated?: (sandbox: Sandbox) => void
}) {
  const t = useT()
  const st = useSandboxText()
  const qc = useQueryClient()
  const me = useMe()
  const orgRole = useOrgRole(org)
  const canListRegistryCreds = canListSandboxRegistryCredentials(orgRole)

  const [step, setStep] = React.useState<'pick' | 'configure'>('pick')
  const [query, setQuery] = React.useState('')

  const [name, setName] = React.useState('')
  const [sourceMode, setSourceMode] = React.useState<'template' | 'custom_template' | 'image'>('template')
  const [templateKey, setTemplateKey] = React.useState('python')
  const [customTemplateId, setCustomTemplateId] = React.useState('')
  const [customImage, setCustomImage] = React.useState('')
  const [registryCredId, setRegistryCredId] = React.useState('')
  const [snapshotId, setSnapshotId] = React.useState('')
  const [networkMode, setNetworkMode] = React.useState<SandboxNetworkMode>('isolated')
  const [allowlistRaw, setAllowlistRaw] = React.useState('')
  const [showAdvanced, setShowAdvanced] = React.useState(false)
  const [cpuMilli, setCpuMilli] = React.useState('1000')
  const [memoryMb, setMemoryMb] = React.useState('512')
  const [diskMb, setDiskMb] = React.useState('256')
  const [rootfsMode, setRootfsMode] = React.useState<SandboxRootfsMode>('readonly')
  const [idleTimeout, setIdleTimeout] = React.useState('300')
  const [nodeId, setNodeId] = React.useState('')
  const [runtimeMode, setRuntimeMode] = React.useState<SandboxRuntimeMode>('runsc')
  // Hard Rule 3: Write-only env values and create requests bypass TanStack MutationCache so
  // plaintext secrets live strictly in ephemeral React component state, never storage/cache.
  const [envRows, setEnvRows] = React.useState<EnvRow[]>([])
  const [validationError, setValidationError] = React.useState('')
  const [creating, setCreating] = React.useState(false)
  const [createError, setCreateError] = React.useState<unknown>(null)
  const rowSeq = React.useRef(1)
  const creatingRef = React.useRef(false)
  const submitAbortRef = React.useRef<AbortController | null>(null)
  const searchInputRef = React.useRef<HTMLInputElement | null>(null)

  const templatesQ = useQuery({ ...q.sandboxTemplates(org), enabled: open })
  const nodesQ = useQuery({ ...q.nodes(), enabled: open && me.platform_admin, retry: false })
  const credsQ = useQuery({
    queryKey: qk.registryCredentials(org),
    queryFn: () => api.registryCredentials(org),
    enabled: open && canListRegistryCreds && sourceMode === 'image',
    retry: false,
  })

  const templates = templatesQ.data?.items.length ? templatesQ.data.items : FALLBACK_TEMPLATES
  const templatesRef = React.useRef(templates)
  templatesRef.current = templates
  const wasOpenRef = React.useRef(false)
  const customTemplates = templatesQ.data?.custom_templates ?? []
  const allowStandardRuntime = templatesQ.data?.defaults?.allow_standard_runtime

  const applyBuiltinTemplate = React.useCallback((tpl: SandboxTemplate, preserveSnapshot = false) => {
    setSourceMode('template')
    setTemplateKey(tpl.key)
    setCustomTemplateId('')
    setCustomImage('')
    setRegistryCredId('')
    if (!preserveSnapshot) setSnapshotId('')
    setCpuMilli(String(tpl.default_cpu_milli || 1000))
    setMemoryMb(String(tpl.default_memory_mb || 512))
    setDiskMb(String(tpl.default_disk_mb || 256))
    setRootfsMode('readonly')
    setIdleTimeout('300')
    setRuntimeMode('runsc')
    if (tpl.default_network_mode === 'allowlist' && tpl.default_egress_allowlist?.length) {
      setNetworkMode('allowlist')
      setAllowlistRaw(tpl.default_egress_allowlist.join('\n'))
    } else if (tpl.default_network_mode) {
      setNetworkMode(tpl.default_network_mode)
      setAllowlistRaw('')
    } else {
      setNetworkMode('isolated')
      setAllowlistRaw('')
    }
    if (tpl.recommended_env_keys?.length) {
      setEnvRows(
        tpl.recommended_env_keys.map((key) => ({
          id: rowSeq.current++,
          key,
          value: '',
        })),
      )
    } else {
      setEnvRows([])
    }
    setValidationError('')
    setCreateError(null)
    setStep('configure')
  }, [])

  const applyCustomTemplate = React.useCallback((ctpl: CustomSandboxTemplate, preserveSnapshot = false) => {
    setSourceMode('custom_template')
    setCustomTemplateId(ctpl.id)
    setCustomImage('')
    setRegistryCredId('')
    if (!preserveSnapshot) setSnapshotId('')
    setNetworkMode(ctpl.network_mode || 'isolated')
    setAllowlistRaw((ctpl.egress_allowlist ?? []).join('\n'))
    setCpuMilli(String(ctpl.cpu_milli || 1000))
    setMemoryMb(String(ctpl.memory_mb || 512))
    setDiskMb(String(ctpl.disk_mb || 256))
    setRootfsMode(ctpl.rootfs_mode || 'readonly')
    setIdleTimeout(String(ctpl.idle_timeout_seconds || 300))
    setRuntimeMode(ctpl.runtime_mode || 'runsc')
    setEnvRows([])
    setValidationError('')
    setCreateError(null)
    setStep('configure')
  }, [])

  const selectCustomImage = React.useCallback((img = '', preserveSnapshot = false) => {
    setSourceMode('image')
    setCustomTemplateId('')
    setCustomImage(img.trim())
    if (!preserveSnapshot) setSnapshotId('')
    setNetworkMode('isolated')
    setAllowlistRaw('')
    setCpuMilli('1000')
    setMemoryMb('512')
    setDiskMb('256')
    setRootfsMode('readonly')
    setIdleTimeout('300')
    setRuntimeMode('runsc')
    setEnvRows([])
    setValidationError('')
    setCreateError(null)
    setStep('configure')
  }, [])

  const resetForm = React.useCallback(
    (snap?: SandboxSnapshot | null, ctpl?: CustomSandboxTemplate | null) => {
      setQuery('')
      setName('')
      setRegistryCredId('')
      setNetworkMode('isolated')
      setAllowlistRaw('')
      setShowAdvanced(false)
      setCpuMilli('1000')
      setMemoryMb('512')
      setDiskMb('256')
      setRootfsMode('readonly')
      setIdleTimeout('300')
      setNodeId('')
      setRuntimeMode('runsc')
      setEnvRows([])
      setValidationError('')
      setCreateError(null)
      setCustomTemplateId('')
      if (ctpl) {
        setSnapshotId('')
        applyCustomTemplate(ctpl)
      } else if (snap) {
        setSnapshotId(snap.id)
        const builtinMatch = snap.template && templatesRef.current.find((f) => f.key === snap.template)
        if (builtinMatch) {
          applyBuiltinTemplate(builtinMatch, true)
        } else {
          selectCustomImage(snap.image, true)
        }
      } else {
        setSnapshotId('')
        setSourceMode('template')
        setTemplateKey('python')
        setCustomImage('')
        setStep('pick')
      }
    },
    [applyBuiltinTemplate, applyCustomTemplate, selectCustomImage],
  )

  // Only reset when the dialog transitions closed -> open so background template refetches never wipe user input.
  React.useEffect(() => {
    if (open && !wasOpenRef.current) {
      resetForm(initialSnapshot, initialCustomTemplate)
    } else if (!open && wasOpenRef.current) {
      // Wipe any entered write-only secret env values and stale errors immediately on close.
      setEnvRows([])
      setValidationError('')
      setCreateError(null)
    }
    wasOpenRef.current = open
  }, [open, initialSnapshot, initialCustomTemplate, resetForm])

  React.useEffect(() => {
    if (open && step === 'pick') {
      const id = window.setTimeout(() => searchInputRef.current?.focus(), 40)
      return () => window.clearTimeout(id)
    }
  }, [open, step])

  React.useEffect(() => () => {
    submitAbortRef.current?.abort()
    submitAbortRef.current = null
    creatingRef.current = false
    setEnvRows([])
    setCreateError(null)
  }, [])

  const selectedBuiltin = templates.find((tpl) => tpl.key === templateKey)
  const selectedCustomTpl = customTemplates.find((ct) => ct.id === customTemplateId)
  const selectedSnapshot = snapshots.find((s) => s.id === snapshotId) ?? (initialSnapshot?.id === snapshotId ? initialSnapshot : undefined)
  const hasRecommendedEnv = sourceMode === 'template' && (selectedBuiltin?.recommended_env_keys?.length ?? 0) > 0

  const eligibleNodes = React.useMemo(
    () => (nodesQ.data?.items ?? []).filter((n) => n.status === 'online' && n.worker && !n.cordoned),
    [nodesQ.data],
  )

  const qNorm = query.trim().toLowerCase()
  const filteredBuiltins = React.useMemo(() => {
    if (!qNorm) return templates
    return templates.filter((tpl) => {
      const desc = st.templates[tpl.key] || tpl.description
      return (
        tpl.key.toLowerCase().includes(qNorm) ||
        tpl.name.toLowerCase().includes(qNorm) ||
        tpl.image.toLowerCase().includes(qNorm) ||
        desc.toLowerCase().includes(qNorm)
      )
    })
  }, [templates, qNorm, st.templates])

  const filteredCustomTemplates = React.useMemo(() => {
    if (!qNorm) return customTemplates
    return customTemplates.filter(
      (ct) =>
        ct.name.toLowerCase().includes(qNorm) ||
        ct.image.toLowerCase().includes(qNorm) ||
        (ct.description ?? '').toLowerCase().includes(qNorm),
    )
  }, [customTemplates, qNorm])

  const groupedBuiltins = React.useMemo(() => {
    return CATEGORY_ORDER.map((cat) => ({
      category: cat,
      items: filteredBuiltins.filter((tpl) => templateCategory(tpl) === cat),
    })).filter((g) => g.items.length > 0)
  }, [filteredBuiltins])

  const handlePaletteEnter = (e: React.FormEvent) => {
    e.preventDefault()
    const trimmed = query.trim()
    if (!trimmed) return
    if (looksLikeImageRef(trimmed)) {
      selectCustomImage(trimmed)
      return
    }
    if (filteredBuiltins.length > 0) {
      applyBuiltinTemplate(filteredBuiltins[0]!)
      return
    }
    if (filteredCustomTemplates.length > 0) {
      applyCustomTemplate(filteredCustomTemplates[0]!)
      return
    }
    selectCustomImage(trimmed)
  }

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (creatingRef.current) return
    setValidationError('')
    setCreateError(null)

    if (sourceMode === 'image' && !customImage.trim()) {
      setValidationError(t.errors.invalid)
      return
    }
    if (sourceMode === 'custom_template' && !customTemplateId) {
      setValidationError(t.errors.invalid)
      return
    }

    const allowlist = parseAllowlist(allowlistRaw)
    if (networkMode === 'allowlist' && allowlist.length === 0) {
      setValidationError(st.createDialog.allowlistRequired)
      return
    }

    const envMap: Record<string, string> = {}
    for (const row of envRows) {
      const k = row.key.trim()
      // Skip blank placeholder rows (e.g. pre-populated recommended env key left empty).
      if (!k || !row.value) {
        if (!k && !row.value) continue
        if (!k && row.value) {
          setValidationError(st.createDialog.envInvalidKey)
          return
        }
        continue
      }
      if (!ENV_KEY_RE.test(k) || k.toUpperCase().startsWith('BERTH_')) {
        setValidationError(st.createDialog.envInvalidKey)
        return
      }
      envMap[k] = row.value
    }

    const payload: SandboxCreateInput = {
      ...(name.trim() ? { name: name.trim() } : {}),
      ...(sourceMode === 'template'
        ? { template: templateKey }
        : sourceMode === 'custom_template'
          ? { template_id: customTemplateId }
          : {
              image: customImage.trim(),
              ...(registryCredId ? { registry_credential_id: registryCredId } : {}),
            }),
      ...(snapshotId ? { from_snapshot_id: snapshotId } : {}),
      network_mode: networkMode,
      ...(networkMode === 'allowlist' ? { egress_allowlist: allowlist } : {}),
      cpu_milli: Number(cpuMilli) || 1000,
      memory_mb: Number(memoryMb) || 512,
      disk_mb: Number(diskMb) || 256,
      rootfs_mode: rootfsMode,
      idle_timeout_seconds: Number(idleTimeout) || 300,
      runtime_mode: runtimeMode,
      ...(nodeId ? { node_id: nodeId } : {}),
      ...(Object.keys(envMap).length > 0 ? { env: envMap } : {}),
    }

    const ctl = new AbortController()
    submitAbortRef.current = ctl
    creatingRef.current = true
    setCreating(true)
    try {
      const sbx = await api.createSandbox(org, payload, ctl.signal)
      if (submitAbortRef.current !== ctl || ctl.signal.aborted) return
      setEnvRows([])
      void qc.invalidateQueries({ queryKey: qk.sandboxesLists(org) })
      void qc.invalidateQueries({ queryKey: qk.quota(org) })
      toast(st.created)
      onOpenChange(false)
      onCreated?.(sbx)
    } catch (err) {
      if (submitAbortRef.current !== ctl || ctl.signal.aborted) return
      setCreateError(err)
      toastError(t, err)
    } finally {
      if (submitAbortRef.current === ctl) {
        submitAbortRef.current = null
      }
      creatingRef.current = false
      setCreating(false)
    }
  }

  const addEnvRow = () => {
    setEnvRows((prev) => [...prev, { id: rowSeq.current++, key: '', value: '' }])
  }
  const updateEnvRow = (id: number, patch: Partial<EnvRow>) => {
    setEnvRows((prev) => prev.map((r) => (r.id === id ? { ...r, ...patch } : r)))
  }
  const removeEnvRow = (id: number) => {
    setEnvRows((prev) => prev.filter((r) => r.id !== id))
  }

  const stepDots = (
    <div className="flex items-center gap-1.5" aria-hidden>
      <span className={cn('h-1.5 rounded-full transition-all', step === 'pick' ? 'w-5 bg-primary' : 'w-1.5 bg-fill-strong')} />
      <span className={cn('h-1.5 rounded-full transition-all', step === 'configure' ? 'w-5 bg-primary' : 'w-1.5 bg-fill-strong')} />
    </div>
  )

  return (
    <Dialog open={open} onOpenChange={(v) => { if (!creating) onOpenChange(v) }}>
      <DialogContent
        title={
          <span className="flex items-center justify-between gap-4 pr-6">
            <span>{st.createDialog.title}</span>
            {stepDots}
          </span>
        }
        description={step === 'pick' ? st.createDialog.description : undefined}
        className="sm:max-w-2xl"
        dismissible={!creating}
        footer={
          step === 'configure' ? (
            <>
              <Button type="button" disabled={creating} onClick={() => setStep('pick')}>
                <ArrowLeft className="size-3.5" />
                {st.launcher.changeTemplate}
              </Button>
              <Button type="button" variant="ghost" disabled={creating} onClick={() => onOpenChange(false)}>
                {t.common.cancel}
              </Button>
              <Button type="submit" form="sandbox-create-form" variant="primary" loading={creating}>
                {creating ? st.creating : st.createDialog.submit}
              </Button>
            </>
          ) : (
            <Button type="button" variant="ghost" onClick={() => onOpenChange(false)}>
              {t.common.cancel}
            </Button>
          )
        }
      >
        {step === 'pick' ? (
          <div className="flex flex-col gap-4">
            {/* Unified search / Docker image bar */}
            <form onSubmit={handlePaletteEnter} className="relative flex items-center">
              <Search className="pointer-events-none absolute left-3.5 size-4 text-description" />
              <input
                ref={searchInputRef}
                type="text"
                value={query}
                onChange={(e) => setQuery(e.target.value)}
                placeholder={st.launcher.searchPlaceholder}
                className="h-11 w-full rounded-xl border border-border bg-surface pl-10 pr-12 font-desc text-sm text-title outline-none transition-colors placeholder:text-description focus:border-primary focus:ring-2 focus:ring-primary/20"
              />
              <button
                type="submit"
                aria-label={st.createDialog.submit}
                disabled={!query.trim()}
                className={cn(
                  'absolute right-1.5 grid size-8 place-items-center rounded-lg transition-colors',
                  query.trim()
                    ? 'bg-primary text-on-primary hover:opacity-90'
                    : 'bg-fill-medium text-description opacity-60',
                )}
              >
                <ArrowUp className="size-4" />
              </button>
            </form>

            <div className="max-h-[58vh] space-y-4 overflow-y-auto pr-1">
              {/* Pasted Docker image direct launch row */}
              {query.trim() && (looksLikeImageRef(query) || (filteredBuiltins.length === 0 && filteredCustomTemplates.length === 0)) && (
                <button
                  type="button"
                  onClick={() => selectCustomImage(query)}
                  className="flex items-center justify-between gap-3 rounded-xl border border-primary/40 bg-primary/5 px-3.5 py-2.5 text-left transition-colors hover:bg-primary/10"
                >
                  <span className="flex min-w-0 items-center gap-3">
                    <SandboxTemplateIcon image={query} size="sm" />
                    <span className="min-w-0">
                      <span className="block truncate text-sm font-medium text-title">
                        {st.launcher.usePastedImage(query.trim())}
                      </span>
                      <span className="block truncate font-desc text-xs text-description">
                        {st.launcher.useCustomImageDesc}
                      </span>
                    </span>
                  </span>
                  <ChevronRight className="size-4 shrink-0 text-description" />
                </button>
              )}

              {/* Quick actions */}
              {!qNorm && (
                <div className="divide-y divide-border-light overflow-hidden rounded-xl border border-border-light bg-fill-weak/40">
                  <button
                    type="button"
                    onClick={() => selectCustomImage('')}
                    className="flex w-full items-center justify-between gap-3 px-3.5 py-2.5 text-left transition-colors hover:bg-fill-weak"
                  >
                    <span className="flex min-w-0 items-center gap-3">
                      <span className="grid size-8 shrink-0 place-items-center rounded-lg border border-border-light bg-surface text-subtitle">
                        <Container className="size-4" strokeWidth={1.8} />
                      </span>
                      <span className="min-w-0">
                        <span className="block text-sm font-medium text-title">{st.launcher.useCustomImage}</span>
                        <span className="block truncate font-desc text-xs text-description">{st.launcher.useCustomImageDesc}</span>
                      </span>
                    </span>
                    <ChevronRight className="size-4 shrink-0 text-description" />
                  </button>

                  {snapshots.length > 0 && (
                    <button
                      type="button"
                      onClick={() => {
                        const first = snapshots[0]!
                        setSnapshotId(first.id)
                        const match = first.template ? templates.find((tpl) => tpl.key === first.template) : undefined
                        if (match) applyBuiltinTemplate(match, true)
                        else selectCustomImage(first.image, true)
                      }}
                      className="flex w-full items-center justify-between gap-3 px-3.5 py-2.5 text-left transition-colors hover:bg-fill-weak"
                    >
                      <span className="flex min-w-0 items-center gap-3">
                        <span className="grid size-8 shrink-0 place-items-center rounded-lg border border-border-light bg-surface text-subtitle">
                          <Camera className="size-4" strokeWidth={1.8} />
                        </span>
                        <span className="min-w-0">
                          <span className="block text-sm font-medium text-title">{st.launcher.restoreSnapshot}</span>
                          <span className="block truncate font-desc text-xs text-description">
                            {st.launcher.restoreSnapshotDesc(snapshots.length)}
                          </span>
                        </span>
                      </span>
                      <ChevronRight className="size-4 shrink-0 text-description" />
                    </button>
                  )}

                  {onCreateCustomTemplate && (
                    <button
                      type="button"
                      onClick={() => {
                        onOpenChange(false)
                        onCreateCustomTemplate()
                      }}
                      className="flex w-full items-center justify-between gap-3 px-3.5 py-2.5 text-left transition-colors hover:bg-fill-weak"
                    >
                      <span className="flex min-w-0 items-center gap-3">
                        <span className="grid size-8 shrink-0 place-items-center rounded-lg border border-border-light bg-surface text-subtitle">
                          <Layers className="size-4" strokeWidth={1.8} />
                        </span>
                        <span className="min-w-0">
                          <span className="block text-sm font-medium text-title">{st.launcher.createCustomTemplate}</span>
                          <span className="block truncate font-desc text-xs text-description">
                            {st.launcher.createCustomTemplateDesc}
                          </span>
                        </span>
                      </span>
                      <ChevronRight className="size-4 shrink-0 text-description" />
                    </button>
                  )}
                </div>
              )}

              {/* Categorized built-in templates */}
              {groupedBuiltins.map(({ category, items }) => (
                <div key={category} className="space-y-1.5">
                  <div className="px-1 font-mono text-[11px] font-medium uppercase tracking-wider text-description">
                    {st.categories[category]}
                  </div>
                  <div className="divide-y divide-border-light overflow-hidden rounded-xl border border-border-light bg-surface/60">
                    {items.map((tpl) => {
                      const desc = st.templates[tpl.key] || tpl.description
                      return (
                        <button
                          key={tpl.key}
                          type="button"
                          onClick={() => applyBuiltinTemplate(tpl)}
                          className="group flex w-full items-center justify-between gap-3 px-3.5 py-2.5 text-left transition-colors hover:bg-fill-weak"
                        >
                          <span className="flex min-w-0 items-center gap-3">
                            <SandboxTemplateIcon template={tpl.key} image={tpl.image} size="md" />
                            <span className="min-w-0">
                              <span className="flex flex-wrap items-center gap-2">
                                <span className="text-sm font-medium text-title">{tpl.name}</span>
                                <Mono className="text-[11px] text-description">{tpl.image}</Mono>
                                {tpl.default_network_mode === 'allowlist' && (
                                  <Badge tone="progress">{st.network.allowlist}</Badge>
                                )}
                                {tpl.recommended_env_keys?.map((k) => (
                                  <Chip key={k} mono>{k}</Chip>
                                ))}
                              </span>
                              <span className="mt-0.5 block truncate font-desc text-xs text-description">
                                {desc}
                              </span>
                            </span>
                          </span>
                          <span className="flex shrink-0 items-center gap-2">
                            <span className="hidden font-mono text-[11px] tabular-nums text-description sm:inline">
                              {fmtCpu(tpl.default_cpu_milli)}c · {fmtMem(tpl.default_memory_mb)}
                            </span>
                            <ChevronRight className="size-4 text-description transition-transform group-hover:translate-x-0.5" />
                          </span>
                        </button>
                      )
                    })}
                  </div>
                </div>
              ))}

              {/* Organization custom templates */}
              {filteredCustomTemplates.length > 0 && (
                <div className="space-y-1.5">
                  <div className="px-1 font-mono text-[11px] font-medium uppercase tracking-wider text-description">
                    {st.categories.custom}
                  </div>
                  <div className="divide-y divide-border-light overflow-hidden rounded-xl border border-border-light bg-surface/60">
                    {filteredCustomTemplates.map((ct) => (
                      <button
                        key={ct.id}
                        type="button"
                        onClick={() => applyCustomTemplate(ct)}
                        className="group flex w-full items-center justify-between gap-3 px-3.5 py-2.5 text-left transition-colors hover:bg-fill-weak"
                      >
                        <span className="flex min-w-0 items-center gap-3">
                          <SandboxTemplateIcon image={ct.image} isCustomTemplate size="md" />
                          <span className="min-w-0">
                            <span className="flex flex-wrap items-center gap-2">
                              <span className="text-sm font-medium text-title">{ct.name}</span>
                              <Mono className="text-[11px] text-description">{ct.image}</Mono>
                              {ct.env.length > 0 && <Chip>{st.customTemplates.envCount(ct.env.length)}</Chip>}
                            </span>
                            <span className="mt-0.5 block truncate font-desc text-xs text-description">
                              {ct.description || `${fmtCpu(ct.cpu_milli)} vCPU · ${fmtMem(ct.memory_mb)} · ${st.network[ct.network_mode]}`}
                            </span>
                          </span>
                        </span>
                        <ChevronRight className="size-4 shrink-0 text-description transition-transform group-hover:translate-x-0.5" />
                      </button>
                    ))}
                  </div>
                </div>
              )}

              {qNorm && filteredBuiltins.length === 0 && filteredCustomTemplates.length === 0 && !looksLikeImageRef(query) && (
                <p className="px-2 py-4 text-center font-desc text-xs text-description">{st.launcher.noSearchMatch}</p>
              )}
            </div>

            <Callout tone="info">{st.retentionNote}</Callout>
          </div>
        ) : (
          <form id="sandbox-create-form" onSubmit={handleSubmit} className="flex flex-col gap-4">
            {/* Selected source summary */}
            <div className="flex items-center justify-between gap-3 rounded-xl border border-border-light bg-fill-weak/50 px-3.5 py-2.5">
              <div className="flex min-w-0 items-center gap-3">
                <SandboxTemplateIcon
                  template={sourceMode === 'template' ? templateKey : undefined}
                  image={sourceMode === 'template' ? selectedBuiltin?.image : sourceMode === 'custom_template' ? selectedCustomTpl?.image : customImage}
                  isCustomTemplate={sourceMode === 'custom_template'}
                  size="md"
                />
                <div className="min-w-0">
                  <div className="truncate text-sm font-medium text-title">
                    {sourceMode === 'template'
                      ? selectedBuiltin?.name ?? templateKey
                      : sourceMode === 'custom_template'
                        ? selectedCustomTpl?.name ?? st.createDialog.sourceCustomTemplate
                        : st.createDialog.sourceImage}
                  </div>
                  <Mono className="block truncate text-xs text-description">
                    {sourceMode === 'template'
                      ? selectedBuiltin?.image ?? ''
                      : sourceMode === 'custom_template'
                        ? selectedCustomTpl?.image ?? ''
                        : customImage || st.createDialog.imagePlaceholder}
                  </Mono>
                </div>
              </div>
              <Button type="button" size="sm" variant="ghost" disabled={creating} onClick={() => setStep('pick')}>
                {st.launcher.changeTemplate}
              </Button>
            </div>

            {selectedSnapshot && (
              <Callout tone="info">{st.createDialog.snapshotBanner(selectedSnapshot.name)}</Callout>
            )}

            {hasRecommendedEnv && (
              <Callout tone="info">{st.launcher.presetHint}</Callout>
            )}

            {sourceMode === 'custom_template' && (selectedCustomTpl?.env.length ?? 0) > 0 && (
              <Callout tone="info">{st.createDialog.customTemplateEnvNote}</Callout>
            )}

            <Field label={st.createDialog.nameLabel} hint={st.createDialog.optional}>
              <Input
                value={name}
                onChange={(e) => setName(e.target.value)}
                placeholder={st.createDialog.namePlaceholder}
                maxLength={64}
              />
            </Field>

            {sourceMode === 'image' && (
              <div className="grid gap-3 sm:grid-cols-2">
                <Field label={st.createDialog.imageLabel} hint={st.createDialog.imageHint} className={canListRegistryCreds ? '' : 'sm:col-span-2'}>
                  <Input
                    value={customImage}
                    onChange={(e) => setCustomImage(e.target.value)}
                    placeholder={st.createDialog.imagePlaceholder}
                    className="font-mono"
                    required
                  />
                </Field>
                {canListRegistryCreds && (
                  <Field label={st.createDialog.registryCredLabel}>
                    <NativeSelect value={registryCredId} onChange={(e) => setRegistryCredId(e.target.value)}>
                      <option value="">{st.createDialog.registryCredNone}</option>
                      {(credsQ.data?.items ?? []).map((c) => (
                        <option key={c.id} value={c.id}>
                          {c.name} ({c.server})
                        </option>
                      ))}
                    </NativeSelect>
                  </Field>
                )}
              </div>
            )}

            {snapshots.length > 0 && (
              <Field label={st.createDialog.snapshotLabel}>
                <NativeSelect value={snapshotId} onChange={(e) => setSnapshotId(e.target.value)}>
                  <option value="">{st.createDialog.snapshotNone}</option>
                  {snapshots.map((s) => (
                    <option key={s.id} value={s.id}>
                      {s.name} ({s.template || s.image} · {fmtBytes(s.size_bytes)})
                    </option>
                  ))}
                </NativeSelect>
              </Field>
            )}

            <div className="space-y-2">
              <label className="block text-sm font-medium text-title">{st.createDialog.networkLabel}</label>
              <div className="grid gap-2 sm:grid-cols-3">
                {(
                  [
                    { mode: 'isolated', icon: ShieldOff, label: st.network.isolated, hint: st.network.isolatedHint },
                    { mode: 'allowlist', icon: ShieldCheck, label: st.network.allowlist, hint: st.network.allowlistHint },
                    { mode: 'internet', icon: Globe, label: st.network.internet, hint: st.network.internetHint },
                  ] as const
                ).map(({ mode, icon: Icon, label, hint }) => {
                  const selected = networkMode === mode
                  return (
                    <button
                      key={mode}
                      type="button"
                      onClick={() => setNetworkMode(mode)}
                      className={cn(
                        'flex flex-col gap-1 rounded-lg border p-2.5 text-left transition-colors',
                        selected
                          ? 'border-primary bg-fill-weak ring-1 ring-primary/20'
                          : 'border-border-light bg-surface hover:border-border',
                      )}
                    >
                      <span className="inline-flex items-center gap-1.5 text-sm font-medium text-title">
                        <Icon className="size-3.5 text-subtitle" />
                        {label}
                      </span>
                      <span className="font-desc text-xs leading-snug text-description">{hint}</span>
                    </button>
                  )
                })}
              </div>

              {networkMode === 'allowlist' && (
                <Field label={st.createDialog.allowlistLabel} hint={st.createDialog.allowlistHint} className="pt-1">
                  <Textarea
                    rows={3}
                    value={allowlistRaw}
                    onChange={(e) => setAllowlistRaw(e.target.value)}
                    placeholder={st.createDialog.allowlistPlaceholder}
                    className="font-mono text-xs"
                  />
                </Field>
              )}
            </div>

            {/* Promote write-only secret env section directly when template recommends API keys */}
            {hasRecommendedEnv && (
              <div className="space-y-2 rounded-xl border border-border-light bg-fill-weak/40 p-3">
                <div className="flex items-center justify-between">
                  <span className="inline-flex items-center gap-1.5 text-sm font-medium text-title">
                    <KeyRound className="size-3.5 text-subtitle" />
                    {st.createDialog.envLabel}
                  </span>
                  <Button type="button" size="xs" variant="ghost" onClick={addEnvRow}>
                    <Plus />
                    {st.createDialog.envAdd}
                  </Button>
                </div>
                <p className="font-desc text-xs text-description">{st.createDialog.envHint}</p>
                <div className="space-y-1.5">
                  {envRows.map((row) => (
                    <div key={row.id} className="flex items-center gap-1.5">
                      <Input
                        value={row.key}
                        onChange={(e) => updateEnvRow(row.id, { key: e.target.value })}
                        placeholder={st.createDialog.envKeyPlaceholder}
                        className="w-2/5 font-mono text-xs"
                        autoComplete="off"
                      />
                      <Input
                        type="password"
                        value={row.value}
                        onChange={(e) => updateEnvRow(row.id, { value: e.target.value })}
                        placeholder={st.createDialog.envValPlaceholder}
                        className="flex-1 font-mono text-xs"
                        autoComplete="new-password"
                      />
                      <Button
                        type="button"
                        size="icon-sm"
                        variant="ghost"
                        aria-label={t.common.delete}
                        onClick={() => removeEnvRow(row.id)}
                      >
                        <Trash2 className="size-3.5" />
                      </Button>
                    </div>
                  ))}
                </div>
              </div>
            )}

            <button
              type="button"
              onClick={() => setShowAdvanced((v) => !v)}
              className="flex items-center gap-1.5 self-start text-sm font-medium text-subtitle transition-colors hover:text-title"
            >
              <ChevronDown className={cn('size-4 transition-transform', showAdvanced && 'rotate-180')} />
              {showAdvanced ? st.createDialog.advancedHide : st.createDialog.advancedShow}
            </button>

            {showAdvanced && (
              <div className="space-y-4 rounded-xl border border-border-light bg-fill-weak/50 p-3.5">
                <div className="grid gap-3 sm:grid-cols-3">
                  <Field label={st.createDialog.cpuLabel} hint={st.createDialog.cpuHint}>
                    <Input type="number" min={100} max={16000} step={100} value={cpuMilli} onChange={(e) => setCpuMilli(e.target.value)} />
                  </Field>
                  <Field label={st.createDialog.memoryLabel} hint={st.createDialog.memoryHint}>
                    <Input type="number" min={128} max={16384} step={128} value={memoryMb} onChange={(e) => setMemoryMb(e.target.value)} />
                  </Field>
                  <Field label={st.createDialog.diskLabel} hint={st.createDialog.diskHint}>
                    <Input type="number" min={64} max={4096} step={64} value={diskMb} onChange={(e) => setDiskMb(e.target.value)} />
                  </Field>
                </div>

                <div className="grid gap-3 sm:grid-cols-2">
                  <Field label={st.createDialog.rootfsLabel} hint={rootfsMode === 'readonly' ? st.rootfs.readonlyHint : st.rootfs.writableHint}>
                    <NativeSelect value={rootfsMode} onChange={(e) => setRootfsMode(e.target.value as SandboxRootfsMode)}>
                      <option value="readonly">{st.rootfs.readonly}</option>
                      <option value="writable">{st.rootfs.writable}</option>
                    </NativeSelect>
                  </Field>
                  <Field label={st.createDialog.timeoutLabel} hint={st.createDialog.timeoutHint}>
                    <div className="flex items-center gap-2">
                      <Input
                        type="number"
                        min={60}
                        max={3600}
                        value={idleTimeout}
                        onChange={(e) => setIdleTimeout(e.target.value)}
                        className="w-28"
                      />
                      <div className="flex flex-wrap gap-1">
                        {TIMEOUT_PRESETS.map((sec) => (
                          <button
                            key={sec}
                            type="button"
                            onClick={() => setIdleTimeout(String(sec))}
                            className={cn(
                              'rounded-md border px-2 py-1 text-xs transition-colors',
                              idleTimeout === String(sec)
                                ? 'border-primary bg-surface font-medium text-title'
                                : 'border-border-light text-description hover:text-title',
                            )}
                          >
                            {sec / 60}m
                          </button>
                        ))}
                      </div>
                    </div>
                  </Field>
                </div>

                <div className="grid gap-3 sm:grid-cols-2">
                  {me.platform_admin && (
                    <Field label={st.createDialog.nodeLabel} hint={st.createDialog.nodeHint}>
                      <NativeSelect value={nodeId} onChange={(e) => setNodeId(e.target.value)}>
                        <option value="">{st.nodeAuto}</option>
                        {eligibleNodes.map((n) => (
                          <option key={n.id} value={n.id}>
                            {n.name}
                          </option>
                        ))}
                      </NativeSelect>
                    </Field>
                  )}
                  <Field
                    label={st.createDialog.runtimeLabel}
                    hint={allowStandardRuntime === false ? st.createDialog.runtimeStandardDisabled : st.runtime.runscHint}
                  >
                    <NativeSelect
                      value={runtimeMode}
                      onChange={(e) => setRuntimeMode(e.target.value as SandboxRuntimeMode)}
                    >
                      <option value="runsc">{st.runtime.runsc}</option>
                      <option value="standard" disabled={allowStandardRuntime === false}>
                        {st.runtime.standard}
                      </option>
                    </NativeSelect>
                  </Field>
                </div>

                {!hasRecommendedEnv && (
                  <div className="space-y-2">
                    <div className="flex items-center justify-between">
                      <span className="text-sm font-medium text-title">{st.createDialog.envLabel}</span>
                      <Button type="button" size="xs" variant="ghost" onClick={addEnvRow}>
                        <Plus />
                        {st.createDialog.envAdd}
                      </Button>
                    </div>
                    <p className="font-desc text-xs text-description">{st.createDialog.envHint}</p>
                    {envRows.length > 0 && (
                      <div className="space-y-1.5">
                        {envRows.map((row) => (
                          <div key={row.id} className="flex items-center gap-1.5">
                            <Input
                              value={row.key}
                              onChange={(e) => updateEnvRow(row.id, { key: e.target.value })}
                              placeholder={st.createDialog.envKeyPlaceholder}
                              className="w-2/5 font-mono text-xs"
                              autoComplete="off"
                            />
                            <Input
                              type="password"
                              value={row.value}
                              onChange={(e) => updateEnvRow(row.id, { value: e.target.value })}
                              placeholder={st.createDialog.envValPlaceholder}
                              className="flex-1 font-mono text-xs"
                              autoComplete="new-password"
                            />
                            <Button
                              type="button"
                              size="icon-sm"
                              variant="ghost"
                              aria-label={t.common.delete}
                              onClick={() => removeEnvRow(row.id)}
                            >
                              <Trash2 className="size-3.5" />
                            </Button>
                          </div>
                        ))}
                      </div>
                    )}
                  </div>
                )}
              </div>
            )}

            <Callout tone="info">{st.retentionNote}</Callout>

            {validationError && <Callout tone="danger">{validationError}</Callout>}
            {createError != null && !validationError && (
              <Callout tone="danger">{errorText(t, createError)}</Callout>
            )}
          </form>
        )}
      </DialogContent>
    </Dialog>
  )
}

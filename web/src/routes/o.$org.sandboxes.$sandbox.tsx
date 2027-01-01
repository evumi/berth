import { PublishSandbox } from '@/components/static-site/publish-sandbox'
import * as React from 'react'
import { Link, createFileRoute, useNavigate } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  ArrowLeft,
  Camera,
  Clock,
  ExternalLink,
  Folder,
  FolderOpen,
  GitFork,
  Globe,
  HardDrive,
  ImageUp,
  KeyRound,
  Lock,
  Pause,
  Play,
  Server,
  Square,
  SquareTerminal,
  Trash2,
} from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { can } from '@/lib/rbac'
import type { Sandbox, SandboxMountUsage, SandboxTokenIssueResponse } from '@/lib/types'
import { cn, fmtBytes, fmtCpu, fmtMem, safeHttpUrl, shortId } from '@/lib/utils'
import { fmtDateTime, relTime, useLang, useT } from '@/i18n'
import { useSandboxText } from '@/i18n/sandboxes'
import { toastError } from '@/components/toast-error'
import {
  canAccessSandboxes,
  canOperateSandboxes,
  useOrgMembership,
  useOrgRole,
} from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { CopyButton, ErrorState, Mono, PageHeader } from '@/components/common'
import { ConfirmDialog } from '@/components/confirm'
import {
  SandboxCountdown,
  SandboxNetworkBadge,
  SandboxRestrictedNotice,
  SandboxRuntimeBadge,
  SandboxStatusBadge,
  isValidExtendTimeout,
  sandboxTitle,
  useNodeNameMap,
} from '@/components/sandbox-common'
import { SandboxFilesPanel } from '@/components/sandbox-files'
import { SandboxConsolePanel } from '@/components/sandbox-console'
import { SandboxTemplateIcon } from '@/components/sandbox-icons'
import { SandboxChangeImageDialog } from '@/components/sandbox-change-image-dialog'
import { SandboxStartupSection } from '@/components/sandbox-startup'
import { SandboxMicroBar, SandboxUsageBars, computeUsagePercent } from '@/components/sandbox-metrics'
import { SandboxPortsPanel } from '@/components/sandbox-ports'
import { SandboxProcessesPanel } from '@/components/sandbox-processes-panel'
import { Badge, Chip } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Callout, Skeleton, toast } from '@/components/ui/feedback'
import { Field, Input } from '@/components/ui/input'

export const Route = createFileRoute('/o/$org/sandboxes/$sandbox')({
  ...pageDefaults,
  component: SandboxDetailPage,
})

const EXTEND_PRESETS = [300, 900, 1800, 3600] as const

function fallbackMounts(sbx: Sandbox): SandboxMountUsage[] {
  const diskMb = sbx.disk_mb || 256
  const tmpMb = Math.min(256, Math.max(32, Math.floor(diskMb / 2)))
  return [
    {
      path: '/home/user',
      label: 'workspace',
      fstype: sbx.storage_mode === 'volume' ? 'volume' : 'tmpfs',
      read_only: sbx.workspace_mode === 'read-only',
      used_bytes: -1,
      limit_bytes: diskMb * 1024 * 1024,
    },
    {
      path: '/tmp',
      label: 'tmp',
      fstype: 'tmpfs',
      read_only: false,
      used_bytes: -1,
      limit_bytes: tmpMb * 1024 * 1024,
    },
    {
      path: '/',
      label: 'rootfs',
      fstype: 'overlay',
      read_only: sbx.rootfs_mode !== 'writable',
      used_bytes: -1,
      limit_bytes: 0,
    },
  ]
}

function SandboxDetailPage() {
  const t = useT()
  const st = useSandboxText()
  const lang = useLang()
  const { org, sandbox: sandboxId } = Route.useParams()
  const navigate = useNavigate()
  const qc = useQueryClient()

  const membership = useOrgMembership(org)
  const allowed = canAccessSandboxes(membership)
  const canOperate = canOperateSandboxes(membership)
  const isOwner = can(useOrgRole(org), 'owner')

  const [deleted, setDeleted] = React.useState(false)
  const sandboxQ = useQuery({ ...q.sandbox(org, sandboxId), enabled: allowed && !deleted })
  const isRunningStatus = sandboxQ.data?.status === 'running'
  const statsQ = useQuery({
    ...q.sandboxStats(org, sandboxId, isRunningStatus),
    enabled: allowed && !deleted && !!sandboxQ.data,
  })
  const nodeNames = useNodeNameMap()

  const [currentDir, setCurrentDir] = React.useState('/home/user')
  const [jumpDir, setJumpDir] = React.useState<{ path: string; seq: number } | null>(null)
  const [terminalExpanded, setTerminalExpanded] = React.useState(false)
  const [extendOpen, setExtendOpen] = React.useState(false)
  const [extendSeconds, setExtendSeconds] = React.useState('900')
  const [snapshotOpen, setSnapshotOpen] = React.useState(false)
  const [snapshotName, setSnapshotName] = React.useState('')
  const [imageOpen, setImageOpen] = React.useState(false)
  const [killOpen, setKillOpen] = React.useState(false)
  const [deleteOpen, setDeleteOpen] = React.useState(false)
  const [tokenOpen, setTokenOpen] = React.useState(false)
  // Hard Rule 3: issued bst_v1 token stays in ephemeral React state only, never cached/stored
  // (bypasses TanStack MutationCache via direct async fetch + AbortController).
  const [issuedToken, setIssuedToken] = React.useState<SandboxTokenIssueResponse | null>(null)
  const [issuingToken, setIssuingToken] = React.useState(false)
  const issuingTokenRef = React.useRef(false)
  const tokenAbortRef = React.useRef<AbortController | null>(null)

  const filesRef = React.useRef<HTMLDivElement>(null)
  const terminalRef = React.useRef<HTMLDivElement>(null)
  const portsRef = React.useRef<HTMLDivElement>(null)

  // Reset local page state & abort any in-flight token issue when navigating between sandboxes.
  React.useEffect(() => {
    tokenAbortRef.current?.abort()
    tokenAbortRef.current = null
    issuingTokenRef.current = false
    setIssuingToken(false)
    setDeleted(false)
    setCurrentDir('/home/user')
    setJumpDir(null)
    setTerminalExpanded(false)
    setExtendOpen(false)
    setSnapshotOpen(false)
    setImageOpen(false)
    setKillOpen(false)
    setDeleteOpen(false)
    setTokenOpen(false)
    setIssuedToken(null)
  }, [org, sandboxId])

  React.useEffect(() => () => {
    tokenAbortRef.current?.abort()
    tokenAbortRef.current = null
    issuingTokenRef.current = false
    setIssuedToken(null)
  }, [])

  const stopMut = useMutation({
    mutationFn: () => api.stopSandbox(org, sandboxId),
    onMutate: () => {
      void qc.cancelQueries({ queryKey: qk.sandboxProcesses(org, sandboxId) })
      void qc.cancelQueries({ queryKey: qk.sandboxFiles(org, sandboxId, currentDir) })
    },
    onSuccess: (updated) => {
      qc.setQueryData(qk.sandbox(org, sandboxId), updated)
      void qc.invalidateQueries({ queryKey: qk.sandboxesLists(org) })
      void qc.invalidateQueries({ queryKey: qk.quota(org) })
      toast(st.platformOps.stoppedMsg)
    },
    onError: (e) => toastError(t, e),
  })

  const startMut = useMutation({
    mutationFn: () => api.startSandbox(org, sandboxId),
    onSuccess: (updated) => {
      qc.setQueryData(qk.sandbox(org, sandboxId), updated)
      void qc.invalidateQueries({ queryKey: qk.sandboxesLists(org) })
      void qc.invalidateQueries({ queryKey: qk.quota(org) })
      toast(st.platformOps.startedMsg)
    },
    onError: (e) => toastError(t, e),
  })

  const pauseMut = useMutation({
    mutationFn: () => api.pauseSandbox(org, sandboxId, {}),
    onSuccess: (updated) => {
      qc.setQueryData(qk.sandbox(org, sandboxId), updated)
      void qc.invalidateQueries({ queryKey: qk.sandboxesLists(org) })
      void qc.invalidateQueries({ queryKey: qk.quota(org) })
      toast(st.platformOps.pausedMsg)
    },
    onError: (e) => toastError(t, e),
  })

  const resumeMut = useMutation({
    mutationFn: () => api.resumeSandbox(org, sandboxId, { fallback: 'cold_start' }),
    onSuccess: (res) => {
      if (res.sandbox) qc.setQueryData(qk.sandbox(org, sandboxId), res.sandbox)
      void qc.invalidateQueries({ queryKey: qk.sandboxesLists(org) })
      void qc.invalidateQueries({ queryKey: qk.quota(org) })
      toast(st.platformOps.resumedMsg)
    },
    onError: (e) => toastError(t, e),
  })

  const forkMut = useMutation({
    mutationFn: () => api.forkSandbox(org, sandboxId, {}),
    onSuccess: (created) => {
      void qc.invalidateQueries({ queryKey: qk.sandboxesLists(org) })
      void qc.invalidateQueries({ queryKey: qk.quota(org) })
      toast(st.platformOps.forkedMsg)
      void navigate({ to: '/o/$org/sandboxes/$sandbox', params: { org, sandbox: created.id } })
    },
    onError: (e) => toastError(t, e),
  })

  const handleIssueToken = React.useCallback(async () => {
    if (issuingTokenRef.current) return
    tokenAbortRef.current?.abort()
    const ctl = new AbortController()
    tokenAbortRef.current = ctl
    issuingTokenRef.current = true
    setIssuingToken(true)
    try {
      const res = await api.issueSandboxToken(
        org,
        sandboxId,
        {
          capabilities: ['exec', 'files:read', 'files:write', 'pty', 'processes', 'watch', 'interpreter', 'stats'],
          ttl_seconds: 900,
        },
        ctl.signal,
      )
      if (tokenAbortRef.current !== ctl || ctl.signal.aborted) return
      setIssuedToken(res)
      setTokenOpen(true)
    } catch (e) {
      if (tokenAbortRef.current !== ctl || ctl.signal.aborted) return
      toastError(t, e)
    } finally {
      if (tokenAbortRef.current === ctl) {
        tokenAbortRef.current = null
      }
      issuingTokenRef.current = false
      setIssuingToken(false)
    }
  }, [org, sandboxId, t])

  const revokeTokensMut = useMutation({
    mutationFn: () => api.revokeSandboxTokens(org, sandboxId, { all: true }),
    onSuccess: () => {
      setIssuedToken(null)
      setTokenOpen(false)
      void qc.invalidateQueries({ queryKey: qk.sandbox(org, sandboxId) })
      toast(st.platformOps.tokenRevoked)
    },
    onError: (e) => toastError(t, e),
  })

  const extend = useMutation({
    mutationFn: (sec: number) => api.setSandboxTimeout(org, sandboxId, sec),
    onSuccess: (updated) => {
      setExtendOpen(false)
      qc.setQueryData(qk.sandbox(org, sandboxId), updated)
      void qc.invalidateQueries({ queryKey: qk.sandboxesLists(org) })
      toast(st.detail.extendSaved)
    },
    onError: (e) => toastError(t, e),
  })

  const snapshot = useMutation({
    mutationFn: (name: string) => api.createSandboxSnapshot(org, sandboxId, name),
    onSuccess: () => {
      setSnapshotOpen(false)
      setSnapshotName('')
      void qc.invalidateQueries({ queryKey: qk.sandboxSnapshots(org) })
      toast(st.detail.snapshotSaved)
    },
    onError: (e) => toastError(t, e),
  })

  const kill = useMutation({
    mutationFn: () => api.killSandbox(org, sandboxId),
    onSuccess: (updated) => {
      setKillOpen(false)
      qc.setQueryData(qk.sandbox(org, sandboxId), updated)
      void qc.invalidateQueries({ queryKey: qk.sandboxesLists(org) })
      void qc.invalidateQueries({ queryKey: qk.quota(org) })
      toast(st.killed)
    },
    onError: (e) => {
      setKillOpen(false)
      toastError(t, e)
    },
  })

  const del = useMutation({
    mutationFn: () => api.deleteSandbox(org, sandboxId),
    onSuccess: () => {
      setDeleteOpen(false)
      setDeleted(true)
      void qc.cancelQueries({ queryKey: qk.sandbox(org, sandboxId) })
      qc.removeQueries({ queryKey: qk.sandbox(org, sandboxId) })
      void qc.invalidateQueries({ queryKey: qk.sandboxesLists(org) })
      void qc.invalidateQueries({ queryKey: qk.quota(org) })
      toast(st.deleted)
      void navigate({ to: '/o/$org/sandboxes', params: { org } })
    },
    onError: (e) => {
      setDeleteOpen(false)
      toastError(t, e)
    },
  })

  const handleActivity = React.useCallback(() => {
    void qc.invalidateQueries({ queryKey: qk.sandbox(org, sandboxId) })
    void qc.invalidateQueries({ queryKey: qk.sandboxStats(org, sandboxId) })
  }, [qc, org, sandboxId])

  const handleCommandFinished = React.useCallback(() => {
    void qc.invalidateQueries({ queryKey: qk.sandbox(org, sandboxId) })
    void qc.invalidateQueries({ queryKey: qk.sandboxStats(org, sandboxId) })
    void qc.invalidateQueries({ queryKey: qk.sandboxFiles(org, sandboxId, currentDir) })
  }, [qc, org, sandboxId, currentDir])

  const scrollToFilesAfterReflow = React.useCallback(() => {
    window.requestAnimationFrame(() => {
      filesRef.current?.scrollIntoView({ behavior: 'smooth', block: 'start' })
    })
  }, [])

  const jumpToMount = (path: string) => {
    setTerminalExpanded(false)
    setJumpDir((prev) => ({ path, seq: (prev?.seq ?? 0) + 1 }))
    scrollToFilesAfterReflow()
  }

  if (!allowed) {
    return (
      <>
        <PageHeader title={st.title} />
        <SandboxRestrictedNotice />
      </>
    )
  }

  if (sandboxQ.isPending) {
    return (
      <div className="flex flex-col gap-6">
        <Skeleton className="h-10 w-64" />
        <Skeleton className="h-20 w-full rounded-xl" />
        <Skeleton className="h-24 w-full rounded-xl" />
        <div className="grid gap-5 lg:grid-cols-12">
          <Skeleton className="h-96 rounded-xl lg:col-span-5" />
          <Skeleton className="h-96 rounded-xl lg:col-span-7" />
        </div>
      </div>
    )
  }

  if (sandboxQ.isError) {
    return (
      <div className="flex flex-col gap-4">
        <Link
          to="/o/$org/sandboxes"
          params={{ org }}
          className="inline-flex items-center gap-1.5 self-start text-sm text-description hover:text-title"
        >
          <ArrowLeft className="size-4" />
          {st.backToList}
        </Link>
        <ErrorState error={sandboxQ.error} onRetry={() => void sandboxQ.refetch()} />
      </div>
    )
  }

  const sbx = sandboxQ.data
  const title = sandboxTitle(sbx, st.unnamed)
  const isRunning = sbx.status === 'running'
  const isActive = sbx.status === 'creating' || sbx.status === 'running'
  const nodeLabel = sbx.node_id ? nodeNames.get(sbx.node_id) || shortId(sbx.node_id) : '—'

  const liveUsage = statsQ.data
    ? {
        cpu_milli: statsQ.data.cpu_milli,
        memory_mb: statsQ.data.memory_mb,
        net_rx_bytes: statsQ.data.net_rx_bytes,
        net_tx_bytes: statsQ.data.net_tx_bytes,
        sampled_at: statsQ.data.sampled_at,
      }
    : sbx.usage

  const cpuPct = isRunning ? computeUsagePercent(liveUsage?.cpu_milli, sbx.cpu_milli) : null
  const ramPct = isRunning ? computeUsagePercent(liveUsage?.memory_mb, sbx.memory_mb) : null
  const mounts = statsQ.data?.mounts?.length ? statsQ.data.mounts : fallbackMounts(sbx)
  // Only owners may change the image of a sandbox that pulls with a registry credential.
  const canChangeImage =
    canOperate && sbx.status === 'stopped' && sbx.storage_mode === 'volume' && (isOwner || !sbx.registry_credential_id)
  const primaryPort = sbx.preview_ports?.[0]
  const primaryPortUrl = primaryPort ? safeHttpUrl(`https://${primaryPort.hostname}`) : undefined

  const mountDisplayName = (m: SandboxMountUsage) => {
    if (m.path === '/home/user') return st.detail.mountWorkspace
    if (m.path === '/tmp') return st.detail.mountTmp
    if (m.path === '/') return st.detail.mountRootfs
    return m.label || m.path
  }

  return (
    <div className="flex flex-col gap-6">
      {/* Hero header */}
      <PageHeader
        className="sm:flex-col sm:items-stretch"
        eyebrow={
          <Link
            to="/o/$org/sandboxes"
            params={{ org }}
            className="inline-flex items-center gap-1.5 text-sm text-description transition-colors hover:text-title"
          >
            <ArrowLeft className="size-3.5" />
            {st.backToList}
          </Link>
        }
        title={
          <span className="flex items-center gap-3">
            <SandboxTemplateIcon template={sbx.template} image={sbx.image} size="lg" />
            <span className="min-w-0">
              <span className="block truncate">{title}</span>
              <span className="mt-0.5 flex flex-wrap items-center gap-1.5 font-mono text-xs font-normal text-description">
                <span>{sbx.id}</span>
                <CopyButton value={sbx.id} className="-ml-0.5 size-5" />
                {sbx.template && (
                  <>
                    <span aria-hidden>·</span>
                    <span>{sbx.template}</span>
                  </>
                )}
              </span>
            </span>
          </span>
        }
        actions={
          canOperate && (
            <>
              {isRunning && (
                <>
                  <PublishSandbox org={org} sandbox={sbx} path={currentDir} />
                  <Button
                    type="button"
                    size="sm"
                    variant="secondary"
                    onClick={() => {
                      setExtendSeconds(String(sbx.idle_timeout_seconds || 300))
                      setExtendOpen(true)
                    }}
                  >
                    <Clock />
                    {st.detail.extendTimeout}
                  </Button>
                  <Button
                    type="button"
                    size="sm"
                    variant="secondary"
                    onClick={() => {
                      setSnapshotName(`${sbx.name || sbx.template || 'workspace'}-snap`)
                      setSnapshotOpen(true)
                    }}
                  >
                    <Camera />
                    {st.detail.snapshot}
                  </Button>
                  <Button
                    type="button"
                    size="sm"
                    variant="secondary"
                    loading={pauseMut.isPending}
                    onClick={() => pauseMut.mutate()}
                  >
                    <Pause className="size-3.5" />
                    {st.platformOps.pause}
                  </Button>
                  {sbx.storage_mode === 'volume' && (
                    <Button
                      type="button"
                      size="sm"
                      variant="secondary"
                      loading={stopMut.isPending}
                      onClick={() => stopMut.mutate()}
                    >
                      <Square className="size-3" />
                      {st.platformOps.stop}
                    </Button>
                  )}
                  <Button
                    type="button"
                    size="sm"
                    variant="secondary"
                    loading={issuingToken}
                    onClick={() => void handleIssueToken()}
                  >
                    <KeyRound className="size-3.5" />
                    {st.platformOps.tokenBtn}
                  </Button>
                </>
              )}
              {sbx.status === 'paused' && (
                <Button
                  type="button"
                  size="sm"
                  variant="primary"
                  loading={resumeMut.isPending}
                  onClick={() => resumeMut.mutate()}
                >
                  <Play className="size-3.5" />
                  {st.platformOps.resume}
                </Button>
              )}
              {sbx.status === 'stopped' && sbx.storage_mode === 'volume' && (
                <Button
                  type="button"
                  size="sm"
                  variant="primary"
                  loading={startMut.isPending}
                  onClick={() => startMut.mutate()}
                >
                  <Play className="size-3.5" />
                  {st.platformOps.start}
                </Button>
              )}
              {canChangeImage && (
                <Button type="button" size="sm" variant="secondary" onClick={() => setImageOpen(true)}>
                  <ImageUp className="size-3.5" />
                  {st.changeImage.action}
                </Button>
              )}
              {isRunning && (
                <Button
                  type="button"
                  size="sm"
                  variant="secondary"
                  loading={forkMut.isPending}
                  onClick={() => forkMut.mutate()}
                >
                  <GitFork className="size-3.5" />
                  {st.platformOps.fork}
                </Button>
              )}
              {isActive && (
                <Button type="button" size="sm" variant="danger" onClick={() => setKillOpen(true)}>
                  <Square className="size-3 fill-current" />
                  {st.kill}
                </Button>
              )}
              <Button
                type="button"
                size="sm"
                variant="danger-ghost"
                onClick={() => setDeleteOpen(true)}
              >
                <Trash2 />
                {st.delete}
              </Button>
            </>
          )
        }
      />

      {sbx.error && sbx.error !== 'stopped' && <Callout tone="danger">{sbx.error}</Callout>}
      {!isRunning && (!sbx.error || sbx.error === 'stopped') && <Callout tone="info">{st.detail.notRunningBanner}</Callout>}

      {/* Cloady-style 4-column top status strip */}
      <dl className="grid divide-y divide-border-light overflow-hidden rounded-xl border border-border-light bg-surface/60 sm:grid-cols-2 sm:divide-y-0 lg:grid-cols-4 lg:divide-x">
        <div className="flex flex-col justify-between gap-1.5 p-4">
          <dt className="font-mono text-[11px] font-medium uppercase tracking-wider text-description">
            {st.detail.kpiStatus}
          </dt>
          <dd className="flex flex-wrap items-center gap-2">
            <SandboxStatusBadge status={sbx.status} size="lg" />
            {isActive ? (
              <SandboxCountdown key={sbx.id} sandbox={sbx} />
            ) : (
              <span className="font-mono text-xs text-description" title={fmtDateTime(lang, sbx.stopped_at || sbx.created_at)}>
                {relTime(lang, sbx.stopped_at || sbx.created_at)}
              </span>
            )}
          </dd>
        </div>

        <div className="flex flex-col justify-between gap-1.5 border-t border-border-light p-4 sm:border-l sm:border-t-0 lg:border-l-0">
          <dt className="font-mono text-[11px] font-medium uppercase tracking-wider text-description">
            {st.detail.kpiAddress}
          </dt>
          <dd className="min-w-0">
            {primaryPort && primaryPortUrl ? (
              <div className="flex items-center gap-1.5">
                <a
                  href={primaryPortUrl}
                  target="_blank"
                  rel="noreferrer"
                  className="inline-flex min-w-0 items-center gap-1 truncate font-mono text-xs font-medium text-title hover:underline"
                >
                  <span className="truncate">{primaryPort.hostname}</span>
                  <ExternalLink className="size-3 shrink-0 text-description" />
                </a>
                <CopyButton value={primaryPortUrl} className="size-5 shrink-0" />
              </div>
            ) : (
              <span className="font-mono text-xs text-description">—</span>
            )}
          </dd>
        </div>

        <div className="flex flex-col justify-between gap-1.5 border-t border-border-light p-4 lg:border-t-0">
          <dt className="font-mono text-[11px] font-medium uppercase tracking-wider text-description">
            {st.detail.kpiUsage}
          </dt>
          <dd className="space-y-0.5">
            {isRunning ? (
              <>
                <div className="font-mono text-sm font-medium tabular-nums text-title">
                  {`cpu ${cpuPct === null ? '—' : `${cpuPct}%`} · ram ${ramPct === null ? '—' : `${ramPct}%`}`}
                </div>
                <div className="font-mono text-[11px] tabular-nums text-description">
                  {`${liveUsage ? fmtMem(liveUsage.memory_mb) : '—'} / ${fmtMem(sbx.memory_mb)} · ${fmtCpu(sbx.cpu_milli)} vCPU`}
                </div>
              </>
            ) : (
              <div className="font-mono text-xs tabular-nums text-description">
                {`${fmtCpu(sbx.cpu_milli)} vCPU · ${fmtMem(sbx.memory_mb)} · ${fmtMem(sbx.disk_mb)}`}
              </div>
            )}
          </dd>
        </div>

        <div className="flex flex-col justify-between gap-1.5 border-t border-border-light p-4 sm:border-l lg:border-l-0 lg:border-t-0">
          <dt className="font-mono text-[11px] font-medium uppercase tracking-wider text-description">
            {st.detail.kpiRuntime}
          </dt>
          <dd className="min-w-0 space-y-1.5">
            <Mono className="block truncate text-xs text-title">{sbx.image}</Mono>
            <div className="flex flex-wrap items-center gap-1.5">
              <SandboxRuntimeBadge mode={sbx.runtime_mode} />
              <SandboxNetworkBadge mode={sbx.network_mode} allowlist={sbx.egress_allowlist} />
              {nodeLabel !== '—' && (
                <span className="inline-flex items-center gap-1 font-mono text-[11px] text-description">
                  <Server className="size-3" />
                  {nodeLabel}
                </span>
              )}
            </div>
          </dd>
        </div>
      </dl>

      {/* Instance section (Cloady Services row) */}
      <section className="space-y-2.5">
        <div className="flex items-center gap-2">
          <h2 className="text-sm font-semibold text-title">{st.detail.runtimeSection}</h2>
          <span className="font-mono text-xs text-description">1</span>
        </div>
        <div className="overflow-hidden rounded-xl border border-border-light bg-surface/60">
          <div className="hidden grid-cols-[minmax(0,1.5fr)_110px_minmax(190px,1.2fr)_110px_148px] items-center gap-4 border-b border-border-light bg-fill-weak/50 px-4 py-2 font-mono text-[11px] font-medium uppercase tracking-wider text-description md:grid">
            <span>{st.detail.colService}</span>
            <span>{st.detail.kpiStatus}</span>
            <span>{st.detail.colUsage}</span>
            <span>{st.detail.colPort}</span>
            <span className="sr-only">{st.detail.colActions}</span>
          </div>
          <div className="flex flex-col gap-3 px-4 py-3.5 md:grid md:grid-cols-[minmax(0,1.5fr)_110px_minmax(190px,1.2fr)_110px_148px] md:items-center md:gap-4">
            <div className="flex min-w-0 items-center gap-3">
              <SandboxTemplateIcon template={sbx.template} image={sbx.image} size="md" />
              <div className="min-w-0">
                <div className="truncate text-sm font-medium text-title">{sbx.template || title}</div>
                <Mono className="block truncate text-xs text-description">{sbx.image}</Mono>
              </div>
            </div>
            <div>
              <SandboxStatusBadge status={sbx.status} />
            </div>
            <div className="min-w-0">
              <SandboxUsageBars sandbox={sbx} usage={liveUsage} />
            </div>
            <div className="font-mono text-xs text-description">
              {sbx.preview_ports?.length
                ? sbx.preview_ports.map((p) => `:${p.container_port}`).join(', ')
                : '—'}
            </div>
            <div className="flex shrink-0 items-center justify-end gap-1">
              <Button
                type="button"
                size="icon-sm"
                variant="outline"
                className="bg-surface"
                title={st.detail.focusTerminal}
                aria-label={st.detail.focusTerminal}
                onClick={() => terminalRef.current?.scrollIntoView({ behavior: 'smooth', block: 'start' })}
              >
                <SquareTerminal className="size-3.5" />
              </Button>
              <Button
                type="button"
                size="icon-sm"
                variant="outline"
                className="bg-surface"
                title={st.detail.focusFiles}
                aria-label={st.detail.focusFiles}
                onClick={() => {
                  setTerminalExpanded(false)
                  scrollToFilesAfterReflow()
                }}
              >
                <FolderOpen className="size-3.5" />
              </Button>
              {sbx.network_mode !== 'isolated' && (
                <Button
                  type="button"
                  size="icon-sm"
                  variant="outline"
                  className="bg-surface"
                  title={st.detail.focusPorts}
                  aria-label={st.detail.focusPorts}
                  onClick={() => portsRef.current?.scrollIntoView({ behavior: 'smooth', block: 'start' })}
                >
                  <Globe className="size-3.5" />
                </Button>
              )}
              {isRunning && canOperate && (
                <Button
                  type="button"
                  size="icon-sm"
                  variant="outline"
                  className="bg-surface"
                  title={st.detail.extendTimeout}
                  aria-label={st.detail.extendTimeout}
                  onClick={() => {
                    setExtendSeconds(String(sbx.idle_timeout_seconds || 300))
                    setExtendOpen(true)
                  }}
                >
                  <Clock className="size-3.5" />
                </Button>
              )}
            </div>
          </div>
        </div>
      </section>

      {/* Mounts & Workspace section (Cloady Volumes card) */}
      <section className="space-y-2.5">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div className="flex items-center gap-2">
            <h2 className="text-sm font-semibold text-title">{st.detail.mountsSection}</h2>
            <span className="font-mono text-xs text-description">{mounts.length}</span>
          </div>
          <div className="flex flex-wrap items-center gap-3 font-mono text-[11px] text-description">
            <span>{`${st.detail.createdAt}: ${relTime(lang, sbx.created_at)}`}</span>
            <span aria-hidden>·</span>
            <span>
              {sbx.hard_expires_at && Date.parse(sbx.hard_expires_at) > 0
                ? `${st.detail.hardExpires}: ${fmtDateTime(lang, sbx.hard_expires_at)}`
                : st.platformOps.persistentNoHardCap}
            </span>
          </div>
        </div>
        <div className="overflow-hidden rounded-xl border border-border-light bg-surface/60">
          <div className="hidden grid-cols-[minmax(0,1.2fr)_130px_minmax(190px,1.4fr)_140px_48px] items-center gap-4 border-b border-border-light bg-fill-weak/50 px-4 py-2 font-mono text-[11px] font-medium uppercase tracking-wider text-description md:grid">
            <span>{st.detail.colMount}</span>
            <span>{st.detail.colMode}</span>
            <span>{st.detail.colUsed}</span>
            <span>{st.detail.colSize}</span>
            <span className="sr-only">{st.detail.colBrowse}</span>
          </div>
          <ul className="divide-y divide-border-light">
            {mounts.map((m) => {
              const browsable = m.path === '/home/user' || m.path === '/tmp'
              const pct = computeUsagePercent(m.used_bytes >= 0 ? m.used_bytes : undefined, m.limit_bytes > 0 ? m.limit_bytes : undefined)
              return (
                <li
                  key={m.path}
                  className="flex flex-col gap-2.5 px-4 py-3 md:grid md:grid-cols-[minmax(0,1.2fr)_130px_minmax(190px,1.4fr)_140px_48px] md:items-center md:gap-4"
                >
                  <div className="flex min-w-0 items-center gap-3">
                    <span className="grid size-8 shrink-0 place-items-center rounded-lg border border-border-light bg-fill-weak/80 text-subtitle">
                      {browsable ? <Folder className="size-4" strokeWidth={1.8} /> : <HardDrive className="size-4" strokeWidth={1.8} />}
                    </span>
                    <div className="min-w-0">
                      <div className="truncate text-sm font-medium text-title">{mountDisplayName(m)}</div>
                      <Mono className="block truncate text-xs text-description">{m.path}</Mono>
                    </div>
                  </div>
                  <div className="flex items-center gap-1.5 font-mono text-xs text-description">
                    <span>{m.fstype}</span>
                    <Badge tone={m.read_only ? 'neutral' : 'ok'}>
                      {m.read_only ? (
                        <>
                          <Lock className="size-2.5" />
                          ro
                        </>
                      ) : (
                        'rw'
                      )}
                    </Badge>
                  </div>
                  <div className="min-w-0">
                    {m.limit_bytes > 0 ? (
                      <SandboxMicroBar
                        label={st.detail.barUsed}
                        percent={pct}
                        title={m.used_bytes >= 0 ? `${fmtBytes(m.used_bytes)} / ${fmtBytes(m.limit_bytes)}` : fmtBytes(m.limit_bytes)}
                      />
                    ) : (
                      <span className="font-mono text-xs text-description">
                        {m.read_only ? st.detail.readOnlyImage : st.detail.writableImage}
                      </span>
                    )}
                  </div>
                  <div className="font-mono text-xs tabular-nums text-subtitle">
                    {m.limit_bytes > 0
                      ? m.used_bytes >= 0
                        ? `${fmtBytes(m.used_bytes)} / ${fmtBytes(m.limit_bytes)}`
                        : fmtBytes(m.limit_bytes)
                      : '—'}
                  </div>
                  <div className="flex justify-end">
                    {browsable ? (
                      <Button
                        type="button"
                        size="icon-sm"
                        variant="outline"
                        className="bg-surface"
                        disabled={!isRunning || !canOperate}
                        title={st.detail.browseMount}
                        aria-label={`${st.detail.browseMount}: ${m.path}`}
                        onClick={() => jumpToMount(m.path)}
                      >
                        <Folder className="size-3.5" />
                      </Button>
                    ) : (
                      <span className="size-7" aria-hidden />
                    )}
                  </div>
                </li>
              )
            })}
          </ul>
        </div>
      </section>

      {sbx.startup && <SandboxStartupSection startup={sbx.startup} />}

      {/* Env / Allowlist / Snapshot compact tags */}
      {((sbx.env?.length ?? 0) > 0 || (sbx.egress_allowlist?.length ?? 0) > 0 || sbx.from_snapshot_id) && (
        <div className="flex flex-wrap items-center gap-x-4 gap-y-2 rounded-xl border border-border-light bg-fill-weak/40 px-4 py-2.5 text-xs text-description">
          {(sbx.env?.length ?? 0) > 0 && (
            <div className="flex flex-wrap items-center gap-1.5">
              <span className="inline-flex items-center gap-1 font-medium text-subtitle">
                <KeyRound className="size-3.5" />
                {st.detail.envSummary}:
              </span>
              {sbx.env.map((v) => (
                <Chip key={v.key} mono>
                  {v.key}={v.last4 ? `••••${v.last4}` : '••••'}
                </Chip>
              ))}
            </div>
          )}
          {(sbx.egress_allowlist?.length ?? 0) > 0 && (
            <div className="flex flex-wrap items-center gap-1.5">
              <span className="font-medium text-subtitle">{st.detail.allowlistSummary}:</span>
              {sbx.egress_allowlist!.map((d) => (
                <Chip key={d} mono>
                  {d}
                </Chip>
              ))}
            </div>
          )}
          {sbx.from_snapshot_id && (
            <div className="flex items-center gap-1.5">
              <span className="font-medium text-subtitle">{st.detail.fromSnapshot}:</span>
              <Chip mono>{shortId(sbx.from_snapshot_id)}</Chip>
            </div>
          )}
        </div>
      )}

      {/* Interactive Workspace: Files + Ghostty PTY Terminal */}
      <div className="grid gap-5 lg:grid-cols-12">
        <div
          ref={terminalRef}
          className={cn(
            'min-w-0',
            terminalExpanded ? 'order-1 lg:col-span-12' : 'order-2 lg:order-2 lg:col-span-7',
          )}
        >
          <SandboxConsolePanel
            key={sbx.id}
            org={org}
            sandbox={sbx}
            canOperate={canOperate}
            expanded={terminalExpanded}
            onToggleExpand={() => setTerminalExpanded((v) => !v)}
            onSessionActivity={handleCommandFinished}
          />
        </div>
        <div
          ref={filesRef}
          className={cn(
            'min-w-0',
            terminalExpanded ? 'order-2 lg:col-span-12' : 'order-1 lg:order-1 lg:col-span-5',
          )}
        >
          <SandboxFilesPanel
            key={sbx.id}
            org={org}
            sandbox={sbx}
            canOperate={canOperate}
            navigateToDir={jumpDir}
            onDirChange={setCurrentDir}
            onActivity={handleActivity}
          />
        </div>
      </div>

      {sbx.network_mode !== 'isolated' && (
        <div ref={portsRef}>
          <SandboxPortsPanel key={sbx.id} org={org} sandbox={sbx} canOperate={canOperate} />
        </div>
      )}

      <SandboxProcessesPanel key={`procs-${sbx.id}`} org={org} sandbox={sbx} canOperate={canOperate} />

      <Dialog
        open={tokenOpen}
        onOpenChange={(v) => {
          setTokenOpen(v)
          if (!v) setIssuedToken(null)
        }}
      >
        <DialogContent
          title={st.platformOps.tokenTitle}
          description={st.platformOps.tokenDesc}
          className="sm:max-w-lg"
          footer={
            <>
              <Button
                type="button"
                variant="danger-ghost"
                loading={revokeTokensMut.isPending}
                onClick={() => revokeTokensMut.mutate()}
              >
                {st.platformOps.tokenRevokeAll}
              </Button>
              <Button
                type="button"
                variant="primary"
                onClick={() => {
                  setTokenOpen(false)
                  setIssuedToken(null)
                }}
              >
                {t.common.close}
              </Button>
            </>
          }
        >
          {issuedToken && (
            <div className="flex flex-col gap-3">
              <Callout tone="warn">{st.platformOps.tokenOnceHint}</Callout>
              <Field label="Token (bst_v1)">
                <div className="flex items-center gap-1.5">
                  <Input readOnly value={issuedToken.token} className="font-mono text-xs" />
                  <CopyButton value={issuedToken.token} />
                </div>
              </Field>
              {issuedToken.data_url && (
                <Field label={st.platformOps.dataUrlLabel}>
                  <div className="flex items-center gap-1.5">
                    <Input readOnly value={issuedToken.data_url} className="font-mono text-xs" />
                    <CopyButton value={issuedToken.data_url} />
                  </div>
                </Field>
              )}
            </div>
          )}
        </DialogContent>
      </Dialog>

      <Dialog open={extendOpen} onOpenChange={(v) => { if (!extend.isPending) setExtendOpen(v) }}>
        <DialogContent
          title={st.detail.extendTitle}
          description={st.detail.extendBody}
          className="sm:max-w-md"
          dismissible={!extend.isPending}
          footer={
            <>
              <Button type="button" disabled={extend.isPending} onClick={() => setExtendOpen(false)}>
                {t.common.cancel}
              </Button>
              <Button
                type="submit"
                form="sbx-extend-form"
                variant="primary"
                loading={extend.isPending}
                disabled={!isValidExtendTimeout(extendSeconds)}
              >
                {st.detail.extendSave}
              </Button>
            </>
          }
        >
          <form
            id="sbx-extend-form"
            className="flex flex-col gap-3"
            onSubmit={(e) => {
              e.preventDefault()
              if (!isValidExtendTimeout(extendSeconds)) return
              extend.mutate(Number(extendSeconds.trim()))
            }}
          >
            <Field label={st.createDialog.timeoutLabel} hint={st.createDialog.timeoutHint}>
              <Input
                type="number"
                min={60}
                max={3600}
                step={1}
                value={extendSeconds}
                onChange={(e) => setExtendSeconds(e.target.value)}
                required
              />
            </Field>
            <div className="flex flex-wrap gap-1.5">
              {EXTEND_PRESETS.map((sec) => (
                <button
                  key={sec}
                  type="button"
                  onClick={() => setExtendSeconds(String(sec))}
                  className={
                    extendSeconds === String(sec)
                      ? 'rounded-md border border-primary bg-fill-weak px-2.5 py-1 text-xs font-medium text-title'
                      : 'rounded-md border border-border-light px-2.5 py-1 text-xs text-description hover:text-title'
                  }
                >
                  {sec / 60}m
                </button>
              ))}
            </div>
          </form>
        </DialogContent>
      </Dialog>

      <Dialog open={snapshotOpen} onOpenChange={(v) => { if (!snapshot.isPending) setSnapshotOpen(v) }}>
        <DialogContent
          title={st.detail.snapshotTitle}
          description={st.detail.snapshotBody}
          className="sm:max-w-md"
          dismissible={!snapshot.isPending}
          footer={
            <>
              <Button type="button" disabled={snapshot.isPending} onClick={() => setSnapshotOpen(false)}>
                {t.common.cancel}
              </Button>
              <Button
                type="submit"
                form="sbx-snap-form"
                variant="primary"
                loading={snapshot.isPending}
                disabled={!snapshotName.trim()}
              >
                {st.detail.snapshotSave}
              </Button>
            </>
          }
        >
          <form
            id="sbx-snap-form"
            className="flex flex-col gap-3"
            onSubmit={(e) => {
              e.preventDefault()
              if (snapshotName.trim()) snapshot.mutate(snapshotName.trim())
            }}
          >
            <Field label={st.detail.snapshotNameLabel}>
              <Input
                value={snapshotName}
                onChange={(e) => setSnapshotName(e.target.value)}
                placeholder={st.detail.snapshotNamePlaceholder}
                maxLength={64}
                required
              />
            </Field>
          </form>
        </DialogContent>
      </Dialog>

      {imageOpen && canChangeImage && (
        <SandboxChangeImageDialog key={sbx.id} org={org} sandbox={sbx} onClose={() => setImageOpen(false)} />
      )}

      <ConfirmDialog
        open={killOpen}
        onOpenChange={setKillOpen}
        title={st.killConfirmTitle(title)}
        body={sbx.storage_mode === 'volume' ? st.volumeLossBody : st.killConfirmBody}
        confirmLabel={st.kill}
        danger
        loading={kill.isPending}
        onConfirm={() => kill.mutate()}
      />

      <ConfirmDialog
        open={deleteOpen}
        onOpenChange={setDeleteOpen}
        title={st.deleteConfirmTitle(title)}
        body={sbx.storage_mode === 'volume' ? st.volumeLossBody : st.deleteConfirmBody}
        confirmLabel={st.delete}
        danger
        loading={del.isPending}
        onConfirm={() => del.mutate()}
      />
    </div>
  )
}

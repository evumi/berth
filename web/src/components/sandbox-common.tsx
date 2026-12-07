import * as React from 'react'
import { useQuery } from '@tanstack/react-query'
import { Clock, Cpu, Globe, Lock, Shield, ShieldCheck, ShieldOff } from 'lucide-react'
import { q } from '@/lib/queries'
import type { Sandbox, SandboxNetworkMode, SandboxRuntimeMode, SandboxStatus } from '@/lib/types'
import { cn, fmtCpu, fmtMem, shortId } from '@/lib/utils'
import { fmtDateTime, useLang } from '@/i18n'
import { useSandboxText } from '@/i18n/sandboxes'
import { useMe } from '@/components/shell'
import { Badge, StatusPill, type StatusTone } from '@/components/ui/badge'
import { Tooltip } from '@/components/ui/menu'

const statusToneMap: Record<SandboxStatus, StatusTone> = {
  creating: 'building',
  running: 'live',
  stopping: 'pending',
  stopped: 'idle',
  starting: 'building',
  pausing: 'pending',
  paused: 'sleeping',
  resuming: 'building',
  expired: 'sleeping',
  failed: 'failed',
}

export function SandboxStatusBadge({ status, size }: { status: SandboxStatus; size?: 'md' | 'lg' }) {
  const st = useSandboxText()
  return (
    <StatusPill tone={statusToneMap[status] ?? 'idle'} size={size}>
      {st.status[status] ?? status}
    </StatusPill>
  )
}

export function SandboxNetworkBadge({ mode, allowlist }: { mode: SandboxNetworkMode; allowlist?: string[] }) {
  const st = useSandboxText()
  const Icon = mode === 'isolated' ? ShieldOff : mode === 'allowlist' ? ShieldCheck : Globe
  const tone = mode === 'isolated' ? 'neutral' : mode === 'allowlist' ? 'progress' : 'warn'
  const label =
    mode === 'allowlist' && allowlist?.length
      ? `${st.network.allowlist} (${allowlist.length})`
      : st.network[mode] ?? mode
  const hint =
    mode === 'allowlist' && allowlist?.length
      ? `${st.network.allowlistHint} ${allowlist.join(', ')}`
      : mode === 'isolated'
        ? st.network.isolatedHint
        : mode === 'internet'
          ? st.network.internetHint
          : st.network.allowlistHint
  return (
    <Tooltip content={hint}>
      <Badge tone={tone}>
        <Icon className="size-3" />
        {label}
      </Badge>
    </Tooltip>
  )
}

export function SandboxRuntimeBadge({ mode }: { mode: SandboxRuntimeMode }) {
  const st = useSandboxText()
  const isRunsc = mode !== 'standard'
  const Icon = isRunsc ? Shield : Cpu
  return (
    <Tooltip content={isRunsc ? st.runtime.runscHint : st.runtime.standardHint}>
      <Badge tone={isRunsc ? 'ok' : 'warn'}>
        <Icon className="size-3" />
        {isRunsc ? st.runtime.runsc : st.runtime.standard}
      </Badge>
    </Tooltip>
  )
}

export function formatCountdown(ms: number): string {
  const totalSec = Math.max(0, Math.floor(ms / 1000))
  const hours = Math.floor(totalSec / 3600)
  const mins = Math.floor((totalSec % 3600) / 60)
  const secs = totalSec % 60
  const pad = (n: number) => String(n).padStart(2, '0')
  return hours > 0 ? `${hours}:${pad(mins)}:${pad(secs)}` : `${pad(mins)}:${pad(secs)}`
}

export function effectiveExpiryMs(sandbox: Pick<Sandbox, 'expires_at' | 'hard_expires_at'>): number {
  const idle = Date.parse(sandbox.expires_at)
  const hardRaw = sandbox.hard_expires_at ? Date.parse(sandbox.hard_expires_at) : Number.NaN
  const hard = Number.isFinite(hardRaw) && hardRaw > 0 ? hardRaw : Number.NaN
  if (Number.isFinite(idle) && Number.isFinite(hard)) return Math.min(idle, hard)
  if (Number.isFinite(idle)) return idle
  if (Number.isFinite(hard)) return hard
  return 0
}

/** Live ticking countdown for an active sandbox's remaining idle/hard TTL. */
export function SandboxCountdown({ sandbox, className }: { sandbox: Sandbox; className?: string }) {
  const st = useSandboxText()
  const lang = useLang()
  const active = sandbox.status === 'creating' || sandbox.status === 'running'
  const [now, setNow] = React.useState(() => Date.now())

  React.useEffect(() => {
    if (!active) return
    setNow(Date.now())
    const id = window.setInterval(() => setNow(Date.now()), 1_000)
    return () => window.clearInterval(id)
  }, [active, sandbox.expires_at, sandbox.hard_expires_at])

  if (!active) return null
  const exp = effectiveExpiryMs(sandbox)
  if (!exp) return null
  const remaining = Math.max(0, exp - now)
  const urgent = remaining <= 30_000
  const warning = !urgent && remaining <= 120_000
  const hardMs = sandbox.hard_expires_at ? Date.parse(sandbox.hard_expires_at) : Number.NaN
  const hardLabel =
    sandbox.hard_expires_at && Number.isFinite(hardMs) && hardMs > 0
      ? st.ttlHardCap(fmtDateTime(lang, sandbox.hard_expires_at))
      : st.platformOps.persistentNoHardCap

  return (
    <Tooltip content={hardLabel}>
      <span
        className={cn(
          'inline-flex items-center gap-1 whitespace-nowrap font-mono text-xs tabular-nums',
          urgent ? 'font-semibold text-danger-fg' : warning ? 'font-medium text-warning-fg' : 'text-subtitle',
          className,
        )}
      >
        <Clock className="size-3 shrink-0" />
        {remaining > 0 ? st.ttlRemaining(formatCountdown(remaining)) : st.ttlExpired}
      </span>
    </Tooltip>
  )
}

export function sandboxTitle(sbx: Pick<Sandbox, 'id' | 'name'>, fallback: string): string {
  const n = sbx.name?.trim()
  return n || `${fallback} ${shortId(sbx.id)}`
}

export function sandboxResourceLine(sbx: Pick<Sandbox, 'cpu_milli' | 'memory_mb' | 'disk_mb'>): string {
  return `${fmtCpu(sbx.cpu_milli)} vCPU · ${fmtMem(sbx.memory_mb)} · ${fmtMem(sbx.disk_mb)}`
}

/** Validates an idle-timeout input string (strict integer seconds in [60, 3600]). */
export function isValidExtendTimeout(raw: string): boolean {
  const trimmed = raw.trim()
  if (!trimmed) return false
  const n = Number(trimmed)
  return Number.isInteger(n) && n >= 60 && n <= 3600
}

/** Resolves node IDs to human-readable node names for platform admins without triggering 403s for non-admins. */
export function useNodeNameMap() {
  const me = useMe()
  const nodesQ = useQuery({ ...q.nodes(), enabled: me.platform_admin, retry: false })
  return React.useMemo(() => {
    const map = new Map<string, string>()
    for (const n of nodesQ.data?.items ?? []) map.set(n.id, n.name)
    return map
  }, [nodesQ.data])
}

export function SandboxRestrictedNotice() {
  const st = useSandboxText()
  return (
    <div className="flex flex-col items-center justify-center rounded-xl border border-border-light bg-fill-weak px-6 py-12 text-center">
      <span className="grid size-12 place-items-center rounded-xl border border-border-light bg-surface text-title shadow-xs">
        <Lock className="size-5" strokeWidth={1.8} />
      </span>
      <h2 className="mt-4 text-xl font-medium text-title">{st.restrictedTitle}</h2>
      <p className="mt-1 max-w-md text-pretty font-desc text-base text-description">{st.restrictedBody}</p>
    </div>
  )
}

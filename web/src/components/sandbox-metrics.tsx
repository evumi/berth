import type { Sandbox, SandboxLiveUsage } from '@/lib/types'
import { cn, fmtCpu, fmtMem } from '@/lib/utils'

/** Computes an integer percentage in [0, 100], or null when usage or limit is unavailable. */
export function computeUsagePercent(used: number | undefined, limit: number | undefined): number | null {
  if (used === undefined || used < 0 || !limit || limit <= 0) return null
  return Math.max(0, Math.min(100, Math.round((used / limit) * 100)))
}

function barTone(pct: number | null): { dot: string; fill: string; text: string } {
  if (pct === null) {
    return { dot: 'bg-fill-strong/60', fill: 'bg-fill-strong/50', text: 'text-description' }
  }
  if (pct >= 90) {
    return { dot: 'bg-danger', fill: 'bg-danger', text: 'text-danger-fg' }
  }
  if (pct >= 75) {
    return { dot: 'bg-warning', fill: 'bg-warning', text: 'text-warning-fg' }
  }
  return { dot: 'bg-success', fill: 'bg-success', text: 'text-subtitle' }
}

/** Single-line hairline usage progress bar with label, indicator dot, scaled fill, and right-aligned percentage. */
export function SandboxMicroBar({
  label,
  percent,
  title,
  className,
}: {
  label: string
  percent: number | null
  title?: string
  className?: string
}) {
  const tone = barTone(percent)
  const scale = percent === null ? 0 : Math.max(percent > 0 ? 0.02 : 0, Math.min(1, percent / 100))
  return (
    <div className={cn('flex items-center gap-2 font-mono text-[11px] leading-none', className)} title={title}>
      <span className="w-8 shrink-0 text-description">{label}</span>
      <span className={cn('size-1.5 shrink-0 rounded-full', tone.dot)} aria-hidden />
      <div className="relative h-1 min-w-16 flex-1 overflow-hidden rounded-full bg-fill-medium">
        <div
          className={cn('h-full w-full origin-left rounded-full transition-transform duration-300 ease-out', tone.fill)}
          style={{ transform: `scaleX(${scale})` }}
        />
      </div>
      <span className={cn('w-8 shrink-0 text-right tabular-nums', tone.text)}>
        {percent === null ? '—' : `${percent}%`}
      </span>
    </div>
  )
}

/** Paired CPU + RAM micro progress bars for running sandboxes, or compact quota summary when stopped. */
export function SandboxUsageBars({
  sandbox,
  usage,
  className,
}: {
  sandbox: Pick<Sandbox, 'status' | 'cpu_milli' | 'memory_mb' | 'disk_mb' | 'usage'>
  usage?: SandboxLiveUsage | null
  className?: string
}) {
  const live = usage ?? sandbox.usage
  const running = sandbox.status === 'running'
  if (!running) {
    return (
      <div className={cn('font-mono text-xs tabular-nums text-description', className)}>
        {fmtCpu(sandbox.cpu_milli)} vCPU · {fmtMem(sandbox.memory_mb)}
      </div>
    )
  }
  const cpuPct = computeUsagePercent(live?.cpu_milli, sandbox.cpu_milli)
  const ramPct = computeUsagePercent(live?.memory_mb, sandbox.memory_mb)
  const cpuTitle =
    live !== undefined
      ? `${fmtCpu(live.cpu_milli)} / ${fmtCpu(sandbox.cpu_milli)} vCPU`
      : `— / ${fmtCpu(sandbox.cpu_milli)} vCPU`
  const ramTitle =
    live !== undefined
      ? `${fmtMem(live.memory_mb)} / ${fmtMem(sandbox.memory_mb)}`
      : `— / ${fmtMem(sandbox.memory_mb)}`

  return (
    <div className={cn('flex flex-col gap-1.5', className)}>
      <SandboxMicroBar label="cpu" percent={cpuPct} title={cpuTitle} />
      <SandboxMicroBar label="ram" percent={ramPct} title={ramTitle} />
    </div>
  )
}

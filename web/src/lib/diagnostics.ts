// Small pure helpers for the instance diagnostics view (components/instance-diagnostics.tsx).
import type { InstanceDiagnostics } from './types'

/** Memory in use as a whole percent of the limit; null without a limit or a reading. */
export function memoryPercent(d: Pick<InstanceDiagnostics, 'memory_usage_bytes' | 'memory_limit_bytes'>): number | null {
  if (d.memory_usage_bytes == null || d.memory_limit_bytes <= 0) return null
  return Math.min(999, Math.round((d.memory_usage_bytes / d.memory_limit_bytes) * 100))
}

/** One argv as a line: elements with spaces or quotes are quoted so the boundaries stay visible. */
export function argvLine(argv: string[] | undefined): string {
  return (argv ?? []).map((a) => (a === '' || /[\s"'\\]/.test(a) ? JSON.stringify(a) : a)).join(' ')
}

/** The digest of the image: the first repo digest's sha256, else the image id. */
export function imageDigest(d: Pick<InstanceDiagnostics, 'repo_digests' | 'image_id'>): string {
  const first = d.repo_digests?.[0]
  const at = first?.indexOf('@') ?? -1
  if (first && at >= 0) return first.slice(at + 1)
  return d.image_id ?? ''
}

/** The sandbox is gVisor's: the engine only sees the sandbox's own processes, so process listing is omitted. */
export function isGvisor(d: Pick<InstanceDiagnostics, 'runtime'>): boolean {
  return d.runtime === 'runsc'
}

/** Whether entrypoint/command were withheld for redaction, present, or left at the image default. */
export function commandState(d: Pick<InstanceDiagnostics, 'entrypoint' | 'command' | 'command_omitted'>): 'omitted' | 'present' | 'none' {
  if (d.command_omitted) return 'omitted'
  if ((d.entrypoint?.length ?? 0) + (d.command?.length ?? 0) > 0) return 'present'
  return 'none'
}

/** Cores with at most two decimals, from milli-cores. */
export function cpuCores(milli: number): string {
  return String(Number((milli / 1000).toFixed(milli < 1000 ? 2 : 1)))
}

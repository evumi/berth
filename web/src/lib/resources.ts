import type { Resources } from './types'

/** Matches core.Resources.CPURequest: zero/omitted keeps older services compatible. */
export function cpuRequest(r: Resources): number {
  return r.cpu_request_milli && r.cpu_request_milli > 0 ? r.cpu_request_milli : Math.min(100, r.cpu_milli > 0 ? r.cpu_milli : 1000)
}

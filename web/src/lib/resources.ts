import type { Resources } from './types'

/** Matches core.Resources.CPURequest: zero/omitted keeps older services compatible. */
export function cpuRequest(r: Resources): number {
  return r.cpu_request_milli && r.cpu_request_milli > 0 ? r.cpu_request_milli : Math.min(100, r.cpu_milli > 0 ? r.cpu_milli : 1000)
}

/** Smallest value of a reservation field: 0 (the whole limit) or, once set, core.MinMemoryRequest of the limit. */
export function minMemoryRequest(request: number, limit: number): number {
  return request > 0 && limit > 0 ? Math.ceil(limit / 4) : 0
}

/** Matches core.Resources.MemoryRequest: zero/omitted reserves the whole limit. */
export function memoryRequest(r: Resources): number {
  return r.memory_request_mb && r.memory_request_mb > 0 ? Math.min(r.memory_request_mb, r.memory_mb) : r.memory_mb
}

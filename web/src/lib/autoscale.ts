// Automatic scaling: which services can use it and the form <-> API conversions.
import type { Autoscale, Service } from './types'

export const AUTOSCALE_MAX = 20

/** Why a service cannot scale automatically, decided from the fields the service already has. */
export type AutoscaleBlock = 'database' | 'worker' | 'volumes'

export function autoscaleBlock(s: Pick<Service, 'source' | 'volumes' | 'stateful' | 'd2'>): AutoscaleBlock | undefined {
  if (s.source.type === 'database' || s.d2) return 'database'
  if (s.source.type === 'worker') return 'worker'
  if (s.stateful || (s.volumes?.length ?? 0) > 0) return 'volumes'
  return undefined
}

export interface AutoscaleForm {
  min: string
  max: string
  cpu: string
  memory: string
  qps: string
}

export function toAutoscaleForm(a: Autoscale | null | undefined): AutoscaleForm {
  return {
    min: String(a?.min ?? 1),
    max: String(a?.max ?? 4),
    cpu: a?.cpu_percent ? String(a.cpu_percent) : '',
    memory: a?.memory_percent ? String(a.memory_percent) : '',
    qps: a?.qps_per_replica ? String(a.qps_per_replica) : '',
  }
}

const int = (v: string) => (v.trim() === '' ? NaN : Number(v))

export type AutoscaleField = 'min' | 'max' | 'targets' | 'cpu' | 'memory' | 'qps'

/** The first field the form gets wrong (the server checks again and may say more). */
export function autoscaleProblem(f: AutoscaleForm): AutoscaleField | undefined {
  const min = int(f.min)
  const max = int(f.max)
  if (!Number.isInteger(min) || min < 1 || min > AUTOSCALE_MAX) return 'min'
  if (!Number.isInteger(max) || max < min || max > AUTOSCALE_MAX) return 'max'
  const cpu = int(f.cpu)
  const memory = int(f.memory)
  const qps = int(f.qps)
  if (Number.isNaN(cpu) && Number.isNaN(memory) && Number.isNaN(qps)) return 'targets'
  if (!Number.isNaN(cpu) && (!Number.isInteger(cpu) || cpu < 10 || cpu > 95)) return 'cpu'
  if (!Number.isNaN(memory) && (!Number.isInteger(memory) || memory < 10 || memory > 95)) return 'memory'
  if (!Number.isNaN(qps) && (!Number.isInteger(qps) || qps < 1 || qps > 100000)) return 'qps'
  return undefined
}

/** The PATCH value: only the targets that are filled in go out. */
export function toAutoscale(f: AutoscaleForm): Autoscale {
  const cpu = int(f.cpu)
  const memory = int(f.memory)
  const qps = int(f.qps)
  return {
    min: Number(f.min),
    max: Number(f.max),
    ...(Number.isNaN(cpu) ? {} : { cpu_percent: cpu }),
    ...(Number.isNaN(memory) ? {} : { memory_percent: memory }),
    ...(Number.isNaN(qps) ? {} : { qps_per_replica: qps }),
  }
}

export const sameAutoscale = (a: Autoscale | null | undefined, f: AutoscaleForm) => JSON.stringify(toAutoscaleForm(a)) === JSON.stringify(f)

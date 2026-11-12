import { describe, expect, it } from 'vitest'
import type { Service } from '@/lib/types'
import { kindFields, kindPatch } from './service-kind'

const svc = (p: Partial<Service>): Service =>
  ({
    id: 'svc_1', source: { type: 'image', image: 'app:1' }, port: 8080, public: true,
    health: { path: '/healthz', interval_seconds: 2, timeout_seconds: 2, healthy_threshold: 2, start_timeout_seconds: 120 },
    ...p,
  }) as Service

describe('kindPatch', () => {
  it('a background service drops its port, public flag and instance addressing, and keeps the argv as typed', () => {
    const s = svc({ instance_addressing: true })
    expect(kindPatch(s, { ...kindFields(s), kind: 'background', healthCommand: [' /check ', '', 'a,b'] }, { port: 8080, public: true, healthPath: '/healthz' })).toEqual({
      kind: 'background', port: 0, public: false, instance_addressing: false,
      health: { path: '', grpc_service: '', command: [' /check ', 'a,b'] },
    })
  })
  it('grpc clears the HTTP path and the argv', () => {
    const s = svc({ kind: 'background', health: { ...svc({}).health, command: ['/check'] } })
    expect(kindPatch(s, { ...kindFields(s), kind: 'grpc', grpcService: ' pkg.Svc ' }, { port: 50051, public: true, healthPath: '' })).toMatchObject({
      kind: 'grpc', port: 50051, public: true, health: { path: '', grpc_service: 'pkg.Svc', command: [] },
    })
  })
  it('databases and Workers never send a kind', () => {
    const db = svc({ source: { type: 'database', database_kind: 'postgres' } })
    const patch = kindPatch(db, { ...kindFields(db), kind: 'background' }, { port: 5432, public: false, healthPath: '' })
    expect(patch).not.toHaveProperty('kind')
    expect(patch.port).toBe(5432)
  })
  it('an older panel without kind reads as http', () => {
    expect(kindFields(svc({})).kind).toBe('http')
  })
})

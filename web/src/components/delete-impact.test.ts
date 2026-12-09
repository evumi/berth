import { describe, expect, it } from 'vitest'
import { en } from '@/i18n/en'
import { zh } from '@/i18n/zh'
import type { Service } from '@/lib/types'
import { projectDeleteImpact, serviceDeleteImpact } from './delete-impact'

const app = { source: { type: 'image', image: 'nginx:1' }, volumes: [] } as unknown as Service
const withVolume = { source: { type: 'image', image: 'app:1' }, volumes: [{ name: 'uploads', mount_path: '/u' }] } as unknown as Service
const db = { source: { type: 'database', database_kind: 'postgres' }, volumes: [{ name: 'data', mount_path: '/var/lib/postgresql/data' }] } as unknown as Service

describe('serviceDeleteImpact', () => {
  it('says containers and domains go for every service, and nothing about data without volumes', () => {
    const lines = serviceDeleteImpact(en, app, {})
    expect(lines.map((l) => l.text)).toEqual([en.deleteImpact.containers, en.deleteImpact.domains])
    expect(lines.every((l) => l.tone === 'info')).toBe(true)
  })
  it('warns that volumes and their data are deleted', () => {
    const lines = serviceDeleteImpact(en, withVolume, {})
    const v = lines.find((l) => l.tone === 'danger')
    expect(v?.text).toContain('uploads')
    expect(v?.text).toContain('cannot be undone')
  })
  it('for a database: backups kept, the public port closed, linked services and their variables named', () => {
    const lines = serviceDeleteImpact(zh, db, { linked: ['web', 'worker'], linkVariables: ['POSTGRES_URL'], externalPort: 25432 })
    const text = lines.map((l) => l.text).join('\n')
    expect(text).toContain(zh.deleteImpact.backupsKept)
    expect(text).toContain('25432')
    const linked = lines.find((l) => l.text.includes('POSTGRES_URL'))
    expect(linked?.tone).toBe('danger')
    expect(linked?.text).toContain('web、worker')
  })
  it('does not mention links or a port when there are none', () => {
    const text = serviceDeleteImpact(en, db, { linked: [] }).map((l) => l.text).join('\n')
    expect(text).not.toContain('linked services')
    expect(text).not.toContain('public port')
  })
})

describe('shared volumes', () => {
  const follower = { source: { type: 'image', image: 'a:1' }, volumes: [{ name: 'system', mount_path: '/s', from_service: 'svc_web' }, { name: 'own', mount_path: '/o' }] } as unknown as Service
  it('deletes only own volumes and notes the shared one stays with its owner', () => {
    const lines = serviceDeleteImpact(en, follower, { siblings: [{ id: 'svc_web', name: 'web' }] })
    const danger = lines.find((l) => l.tone === 'danger')
    expect(danger?.text).toContain('own')
    expect(danger?.text).not.toContain('system')
    expect(lines.map((l) => l.text).join('\n')).toContain('system (web)')
  })
  it('a pure follower deletes no volume', () => {
    const pure = { ...follower, volumes: [follower.volumes![0]] } as Service
    expect(serviceDeleteImpact(en, pure, {}).some((l) => l.tone === 'danger')).toBe(false)
    expect(projectDeleteImpact(en, [{ name: 'worker', volumes: pure.volumes }], 0).some((l) => l.tone === 'danger')).toBe(false)
  })
  it('warns when sibling services still mount the owner service volumes', () => {
    const owner = { id: 'svc_web', source: { type: 'image', image: 'web:1' }, volumes: [{ name: 'uploads', mount_path: '/u' }] } as unknown as Service
    const siblings = [
      { id: 'svc_web', name: 'web', volumes: owner.volumes },
      { id: 'svc_worker', name: 'worker', volumes: [{ name: 'uploads', mount_path: '/u', from_service: 'svc_web' }] },
      { id: 'svc_cron', name: 'cron', volumes: [{ name: 'uploads', mount_path: '/u', from_service: 'svc_web' }] },
    ]
    const lines = serviceDeleteImpact(en, owner, { siblings })
    const blocked = lines.find((l) => l.tone === 'danger' && l.text.includes('worker, cron'))
    expect(blocked?.text).toContain('Cannot delete')
    const single = serviceDeleteImpact(zh, owner, { siblings: siblings.slice(0, 2) })
    expect(single.some((l) => l.tone === 'danger' && l.text.includes('worker'))).toBe(true)
    const noFollowers = serviceDeleteImpact(en, owner, { siblings: [siblings[0]!] })
    expect(noFollowers.some((l) => l.text.includes('Cannot delete'))).toBe(false)
  })
})

describe('projectDeleteImpact', () => {
  it('counts services and previews and names the services with data', () => {
    const lines = projectDeleteImpact(en, [{ name: 'web', volumes: [] }, { name: 'pg', volumes: [{ name: 'data', mount_path: '/d' }] }] as unknown as Service[], 2)
    expect(lines[0]?.text).toBe('Stops and removes every container of 2 services in production and 2 previews.')
    expect(lines.find((l) => l.tone === 'danger')?.text).toContain('pg')
    expect(projectDeleteImpact(en, [], 0)[0]?.text).toBe('Stops and removes every container of 0 services in production.')
  })
})

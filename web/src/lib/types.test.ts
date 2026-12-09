import { describe, expect, it } from 'vitest'
import {
  ownVolumes,
  sharedVolumeOwnerName,
  type CreateServiceInput,
  type ImportResult,
  type InstanceDiagnostics,
  type NodeCleanupState,
  type PlannedService,
  type TemplateDatabase,
  type TemplateVariable,
} from './types'

describe('shared volumes', () => {
  const vols = [{ name: 'system', mount_path: '/s', from_service: 'svc_web' }, { name: 'data', mount_path: '/d' }]
  it('ownVolumes drops shared entries', () => {
    expect(ownVolumes({ volumes: vols }).map((v) => v.name)).toEqual(['data'])
    expect(ownVolumes({})).toEqual([])
  })
  it('sharedVolumeOwnerName resolves the owner, falls back to the id, and is empty for own volumes', () => {
    expect(sharedVolumeOwnerName(vols[0]!, [{ id: 'svc_web', name: 'web' }])).toBe('web')
    expect(sharedVolumeOwnerName(vols[0]!, [])).toBe('svc_web')
    expect(sharedVolumeOwnerName(vols[1]!, [])).toBeUndefined()
  })
})

describe('contract types', () => {
  it('carry service user, diagnostics command_omitted, template bcrypt/image, early_cleanups and compose files/public_ports', () => {
    const svcInput: CreateServiceInput = { name: 'app', source: { type: 'image', image: 'nginx:1.27' }, user: '1000:1000' }
    const diag: Pick<InstanceDiagnostics, 'command_omitted'> = { command_omitted: true }
    const tv: TemplateVariable = { key: 'HASH', description: { en: 'h', zh: 'h' }, generate: 'bcrypt', from: 'PASS', required: false }
    const td: TemplateDatabase = { name: 'db', kind: 'postgres', link_to: ['web'], env_prefix: 'DB', bind: 'new', image: 'pgvector/pgvector:0.8.0-pg17@sha256:00' }
    const cleanup: Pick<NodeCleanupState, 'early_cleanups'> = {
      early_cleanups: [{ node_id: 'n1', started_at: '', finished_at: '', images_removed: 2, image_bytes: 1024 }],
    }
    const planned: Pick<PlannedService, 'files' | 'public_ports'> = {
      files: [{ path: '/etc/app.yml', mode: 0o444, uid: 0, gid: 0, size: 12 }],
      public_ports: [{ container_port: 2222, protocol: 'tcp' }],
    }
    const res: Pick<ImportResult, 'public_ports'> = {
      public_ports: [{ service: 'web', container_port: 2222, protocol: 'tcp', host_port: 22222, mode: 'direct' }],
    }
    expect([svcInput.user, diag.command_omitted, tv.from, td.image, cleanup.early_cleanups?.length, planned.files?.length, planned.public_ports?.length, res.public_ports?.length]).toEqual([
      '1000:1000',
      true,
      'PASS',
      td.image,
      1,
      1,
      1,
      1,
    ])
  })
})

import { describe, expect, it } from 'vitest'
import { ownVolumes, sharedVolumeOwnerName } from './types'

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

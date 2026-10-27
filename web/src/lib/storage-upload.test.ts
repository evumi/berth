import { describe, expect, it } from 'vitest'
import { folderKey, uploadKey, validObjectKey } from './storage-upload'

describe('storage file and folder paths', () => {
  it('preserves selected root and nested names without URL interpretation', () => {
    expect(uploadKey('images/', { name: 'a + #?.svg', webkitRelativePath: 'icons/中文/a + #?.svg' }, true)).toBe('images/icons/中文/a + #?.svg')
    expect(uploadKey('images', { name: 'a.svg', webkitRelativePath: '' }, false)).toBe('images/a.svg')
    expect(folderKey('images/', 'empty/child')).toBe('images/empty/child/')
  })
  it('refuses malformed relative folders and bounds UTF-8 keys', () => {
    for (const path of ['../x', '/root', 'a/../b', 'a//b', 'a\\b', 'bad\nname']) expect(folderKey('', path)).toBeUndefined()
    expect(uploadKey('', { name: 'a.ts', webkitRelativePath: '../a.ts' }, true)).toBeUndefined()
    expect(validObjectKey('中'.repeat(342))).toBe(false)
    expect(validObjectKey('a'.repeat(1024))).toBe(true)
  })
})

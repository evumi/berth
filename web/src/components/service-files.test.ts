import { describe, expect, it } from 'vitest'
import { fileInput } from './service-files'

const existing = [{ path: '/etc/app.yml', mode: 0o440, uid: 65534, gid: 65533 }]

describe('fileInput', () => {
  it('keeps the owner and mode of the file it replaces when the fields are blank', () => {
    expect(fileInput(existing, { path: ' /etc/app.yml ', content: 'x', mode: '', uid: '', gid: '' })).toEqual({
      path: '/etc/app.yml',
      content: 'x',
      mode: 0o440,
      uid: 65534,
      gid: 65533,
    })
  })

  it('uses what the user typed over the replaced file', () => {
    expect(fileInput(existing, { path: '/etc/app.yml', content: 'x', mode: '600', uid: '0', gid: '' })).toEqual({
      path: '/etc/app.yml',
      content: 'x',
      mode: 0o600,
      uid: 0,
      gid: 65533,
    })
  })

  it('leaves the defaults to the server for a new path', () => {
    expect(fileInput(existing, { path: '/etc/new', content: 'x', mode: '', uid: '', gid: '' })).toEqual({ path: '/etc/new', content: 'x' })
  })
})

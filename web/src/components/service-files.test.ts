import { describe, expect, it } from 'vitest'
import { fileInput, validatePath } from './service-files'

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

describe('validatePath', () => {
  it('accepts clean absolute paths and trims outer whitespace', () => {
    for (const p of ['/etc/app.yml', '/a', ' /etc/app.yml ', '/etc/.env', '/etc/..hidden', '/' + 'a'.repeat(511)]) {
      expect(validatePath(p), p).toBe(true)
    }
  })

  it('rejects relative, root, dot segments, double slashes, system trees, control chars and >512 UTF-8 bytes', () => {
    const bad = [
      '',
      '   ',
      'etc/app.yml',
      '/',
      '/etc/app/',
      '/etc//app.yml',
      ' /etc//app.yml ',
      '/.',
      '/..',
      '/etc/./app.yml',
      '/etc/../app.yml',
      '/etc/app/.',
      '/etc/app/..',
      '/proc',
      '/proc/self/environ',
      '/sys',
      '/sys/kernel',
      '/dev',
      '/dev/null',
      '/etc/a\x00b',
      '/etc/a\nb',
      '/etc/a\tb',
      '/etc/a\x7fb',
      '/etc/a\u0085b',
      '/' + 'a'.repeat(512),
      '/' + '中'.repeat(171), // 1 + 513 UTF-8 bytes despite length 172
    ]
    for (const p of bad) {
      expect(validatePath(p), JSON.stringify(p)).toBe(false)
    }
  })
})

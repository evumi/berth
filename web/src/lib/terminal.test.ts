import { describe, expect, it } from 'vitest'
import { canUseTerminal, clampCols, clampRows, parseControl, terminalProtocols, terminalUrl } from './terminal'

describe('parseControl', () => {
  it('reads the server control frames', () => {
    expect(parseControl('{"type":"ready","shell":"/bin/sh"}')).toEqual({ type: 'ready', shell: '/bin/sh' })
    expect(parseControl('{"type":"exit","code":130}')).toEqual({ type: 'exit', code: 130 })
    expect(parseControl('{"type":"error","code":"node_offline","message":"node is offline"}')).toEqual({
      type: 'error',
      code: 'node_offline',
      message: 'node is offline',
    })
  })
  it('maps unknown error codes to internal and ignores junk', () => {
    expect(parseControl('{"type":"error","code":"weird"}')).toEqual({ type: 'error', code: 'internal', message: '' })
    expect(parseControl('{"type":"exit"}')).toBeNull()
    expect(parseControl('{"type":"resize"}')).toBeNull()
    expect(parseControl('not json')).toBeNull()
    expect(parseControl('42')).toBeNull()
  })
})

describe('canUseTerminal', () => {
  it('owners always, eng/admin when allowed, qa preview-only, viewers never', () => {
    expect(canUseTerminal('owner', { terminal_for_members: false })).toBe(true)
    expect(canUseTerminal('member', { terminal_for_members: false })).toBe(false)
    expect(canUseTerminal('member', { terminal_for_members: true })).toBe(true)
    expect(canUseTerminal('eng', { terminal_for_members: true }, 'production')).toBe(true)
    expect(canUseTerminal('qa', { terminal_for_members: true }, 'production')).toBe(false)
    expect(canUseTerminal('qa', { terminal_for_members: true }, 'preview')).toBe(true)
    expect(canUseTerminal('qa', { terminal_for_members: false }, 'preview')).toBe(false)
    expect(canUseTerminal('member', undefined)).toBe(false)
    expect(canUseTerminal('viewer', { terminal_for_members: true })).toBe(false)
  })
})

describe('terminalUrl', () => {
  it('uses wss on https, clamps the size and carries the shell', () => {
    const u = new URL(terminalUrl('org_a', 'ins_b', { cols: 9999, rows: 0, shell: 'bash' }, { protocol: 'https:', host: 'panel.example.com' }))
    expect(u.protocol).toBe('wss:')
    expect(u.pathname).toBe('/api/v1/orgs/org_a/instances/ins_b/terminal')
    expect(u.searchParams.get('cols')).toBe('500')
    expect(u.searchParams.get('rows')).toBe('24')
    expect(u.searchParams.get('shell')).toBe('bash')
    expect(u.searchParams.has('csrf')).toBe(false)
    expect(terminalProtocols('tok_123')).toEqual(['berth-terminal.v1', 'berth-csrf.tok_123'])
    expect(terminalProtocols(undefined)).toEqual(['berth-terminal.v1'])
    expect(new URL(terminalUrl('o', 'i', { cols: 80, rows: 24 }, { protocol: 'http:', host: 'x:7000' })).protocol).toBe('ws:')
  })
  it('clamps', () => {
    expect(clampCols(0.4)).toBe(80)
    expect(clampCols(-3)).toBe(1)
    expect(clampRows(300)).toBe(200)
  })
})

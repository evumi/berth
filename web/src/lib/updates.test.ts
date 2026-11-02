import { describe, expect, it } from 'vitest'
import { FAST_POLL, NODE_POLL, SLOW_POLL, fmtVersion, isActive, parseNotes, pollInterval, restartPending, updateCheckState, updateErrorKey, validWindowTime } from './updates'
import type { UpdateStatus } from './types'

const base = (over: Partial<UpdateStatus> = {}): UpdateStatus => ({
  current: 'v0.0.1',
  dev: false,
  latest: 'v0.0.2',
  available: true,
  publishing: false,
  signed: true,
  notes: '',
  settings: { release_base_url: 'https://releases.evumi.dev/berth', auto_upgrade: false, window_start: '03:00', window_end: '05:00', prerelease: false, },
  restart: 'systemd',
  upgrade: { state: 'idle' },
  last_result: null,
  nodes: [],
  ...over,
})

describe('upgrade state', () => {
  it('active states', () => {
    for (const s of ['downloading', 'verifying', 'backing_up', 'installing', 'restarting', 'agents'] as const) expect(isActive(s)).toBe(true)
    for (const s of ['idle', 'done', 'failed'] as const) expect(isActive(s)).toBe(false)
    expect(isActive(undefined)).toBe(false)
  })
  it('polls fast while running and while the panel restarts', () => {
    expect(pollInterval(undefined, true)).toBe(SLOW_POLL)
    expect(pollInterval(base(), false)).toBe(SLOW_POLL)
    expect(pollInterval(base({ upgrade: { state: 'verifying', target: 'v0.0.2' } }), false)).toBe(FAST_POLL)
    // The last status said "restarting" and requests now fail: keep asking.
    expect(pollInterval(base({ upgrade: { state: 'restarting', target: 'v0.0.2' } }), true)).toBe(FAST_POLL)
    // A failed check on an idle panel does not hammer it.
    expect(pollInterval(base(), true)).toBe(SLOW_POLL)
  })
  it('follows nodes behind the panel, which roll as their agents reconnect after the restart', () => {
    const n = (update: UpdateStatus['nodes'][number]['update']): UpdateStatus['nodes'][number] => ({ id: 'n1', name: 'n1', ingress: true, status: 'online', version: 'v0.0.1', update })
    expect(pollInterval(base({ current: 'v0.0.2', nodes: [n('offline')] }), false)).toBe(NODE_POLL)
    expect(pollInterval(base({ current: 'v0.0.2', nodes: [n('pending')] }), false)).toBe(NODE_POLL)
    expect(pollInterval(base({ current: 'v0.0.2', nodes: [n('updating')] }), false)).toBe(NODE_POLL)
    expect(pollInterval(base({ current: 'v0.0.2', nodes: [n('current'), n('manual')] }), false)).toBe(SLOW_POLL)
  })
  it('restart pending until the panel runs the target', () => {
    expect(restartPending(base({ upgrade: { state: 'restarting', target: 'v0.0.2' } }))).toBe(true)
    expect(restartPending(base({ current: 'v0.0.2', upgrade: { state: 'restarting', target: 'v0.0.2' } }))).toBe(false)
    expect(restartPending(base({ upgrade: { state: 'agents', target: 'v0.0.2' } }))).toBe(false)
  })
})

describe('formatting and validation', () => {
  it('does not call a discovered version current when the private release check failed', () => {
    const discovered = base({ current: 'v0.0.3', latest: 'v0.0.5', available: false })
    expect(updateCheckState({ ...discovered, error_code: 'token_missing' })).toBe('error')
    expect(updateCheckState({ ...discovered, error: 'network unavailable' })).toBe('error')
    expect(updateCheckState({ ...discovered, available: true, error_code: 'token_invalid' })).toBe('error')
    expect(updateCheckState({ ...discovered, available: true })).toBe('available')
    expect(updateCheckState({ ...discovered, publishing: true })).toBe('publishing')
    expect(updateCheckState(base({ latest: 'v0.0.1', available: false }))).toBe('current')
    expect(updateCheckState(base({ latest: '', available: false }))).toBe('unknown')
  })
  it('versions get one leading v', () => {
    expect(fmtVersion('v0.0.2')).toBe('v0.0.2')
    expect(fmtVersion('0.4.2')).toBe('v0.4.2')
    expect(fmtVersion('dev')).toBe('dev')
    expect(fmtVersion('')).toBe('—')
  })
  it('window times are HH:MM', () => {
    expect(validWindowTime('03:00')).toBe(true)
    expect(validWindowTime('23:59')).toBe(true)
    expect(validWindowTime('24:00')).toBe(false)
    expect(validWindowTime('3:00')).toBe(false)
    expect(validWindowTime('03:60')).toBe(false)
  })
  it('error codes map to known keys or other', () => {
    expect(updateErrorKey('token_missing')).toBe('token_missing')
    expect(updateErrorKey('token_invalid')).toBe('token_invalid')
    expect(updateErrorKey('repo_unavailable')).toBe('repo_unavailable')
    expect(updateErrorKey('not_found')).toBe('not_found')
    expect(updateErrorKey('invalid_manifest')).toBe('invalid_manifest')
    expect(updateErrorKey('')).toBe('other')
    expect(updateErrorKey(undefined)).toBe('other')
    expect(updateErrorKey('something_new')).toBe('other')
  })
})

describe('release notes', () => {
  it('reads headings, items, paragraphs and code as plain text', () => {
    const blocks = parseNotes(
      [
        "## What's new",
        '',
        '- **Self-update** for `berth-panel`',
        '* see [docs](https://example.com/x)',
        '1. numbered',
        '',
        'A paragraph',
        'that wraps.',
        '```',
        '<b>raw</b>',
        '```',
        '<!-- hidden -->',
      ].join('\r\n'),
    )
    expect(blocks).toEqual([
      { kind: 'heading', text: "What's new" },
      { kind: 'item', text: 'Self-update for berth-panel' },
      { kind: 'item', text: 'see docs (https://example.com/x)' },
      { kind: 'item', text: 'numbered' },
      { kind: 'para', text: 'A paragraph that wraps.' },
      { kind: 'code', text: '<b>raw</b>' },
    ])
  })
  it('keeps HTML as literal text (React escapes it)', () => {
    expect(parseNotes('<script>alert(1)</script>')).toEqual([{ kind: 'para', text: '<script>alert(1)</script>' }])
  })
  it('preserves explicit fenced languages without interpreting code as markup', () => {
    expect(parseNotes('```ts\nconst x = "<script>"\n```\n```sql\nSELECT 1;\n```')).toEqual([
      { kind: 'code', text: 'const x = "<script>"', language: 'ts' },
      { kind: 'code', text: 'SELECT 1;', language: 'sql' },
    ])
  })
  it('empty notes have no blocks', () => {
    expect(parseNotes('')).toEqual([])
    expect(parseNotes('\n\n')).toEqual([])
  })
})

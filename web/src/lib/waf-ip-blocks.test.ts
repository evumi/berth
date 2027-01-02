import { describe, expect, it } from 'vitest'
import { blockActive, blockReason, ipv6Prefix64 } from './waf-ip-blocks'

describe('ipv6Prefix64', () => {
  it.each([
    ['2001:db8:9:1::5', '2001:db8:9:1::/64'],
    ['2001:db8::1', '2001:db8::/64'],
    ['2001:0db8:0000:0001:2:3:4:5/128', '2001:db8:0:1::/64'],
    ['2001:db8:9:1::/64', null],
    ['203.0.113.7', null],
    ['::ffff:203.0.113.7', null],
    ['2001:db8:::1', null],
    ['2001:db8', null],
  ])('%s', (input, want) => expect(ipv6Prefix64(input)).toBe(want))
})

describe('blockActive', () => {
  const now = Date.parse('2027-01-02T00:00:00Z')
  it('is in force until removed or expired', () => {
    expect(blockActive({}, now)).toBe(true)
    expect(blockActive({ expires_at: '2027-01-02T01:00:00Z' }, now)).toBe(true)
    expect(blockActive({ expires_at: '2027-01-01T23:00:00Z' }, now)).toBe(false)
    expect(blockActive({ removed_at: '2027-01-01T23:00:00Z' }, now)).toBe(false)
  })
})

describe('blockReason', () => {
  it('stays within 200 bytes without splitting a character', () => {
    expect(blockReason('短'.repeat(100))).toBe('短'.repeat(66))
  })
})

import { describe, expect, it } from 'vitest'
import { cidrFamily, isOpenCidr, isValidCidr, localizeUrlTemplate, reservedPort } from './dbconn'

describe('localizeUrlTemplate', () => {
  it('replaces every placeholder', () => {
    expect(localizeUrlTemplate('postgres://app:<password>@main-db:5432/app?sslmode=disable', '<密码>')).toBe(
      'postgres://app:<密码>@main-db:5432/app?sslmode=disable',
    )
    expect(localizeUrlTemplate('a<password>b<password>', 'X')).toBe('aXbX')
    expect(localizeUrlTemplate('redis://default@h:6379/0', 'X')).toBe('redis://default@h:6379/0')
  })
})

describe('cidrFamily', () => {
  it.each([
    ['203.0.113.0/24', 4],
    ['203.0.113.7', 4],
    ['0.0.0.0/0', 4],
    ['10.0.0.1/32', 4],
    ['2001:db8::/32', 6],
    ['::/0', 6],
    ['::1', 6],
    ['fe80::1:2:3:4', 6],
    ['::ffff:192.0.2.1/128', 6],
    ['1:2:3:4:5:6:7:8', 6],
    [' 192.168.1.0/24 ', 4],
  ] as const)('%s is IPv%i', (s, fam) => expect(cidrFamily(s)).toBe(fam))

  it.each(['', '256.1.1.1', '1.2.3', '1.2.3.4/33', '1.2.3.4/', '1.2.3.4/8/1', '2001:db8::/129', '1::2::3', 'fe80::1%eth0', '1:2:3:4:5:6:7:8:9', 'example.com', '01.2.3.4', '1.2.3.4/-1'])(
    '%s is invalid',
    (s) => expect(isValidCidr(s)).toBe(false),
  )
})

describe('isOpenCidr / reservedPort', () => {
  it('flags everyone ranges', () => {
    expect(isOpenCidr('0.0.0.0/0')).toBe(true)
    expect(isOpenCidr('::/0')).toBe(true)
    expect(isOpenCidr('10.0.0.0/8')).toBe(false)
  })
  it('knows reserved ports', () => {
    for (const p of [22, 80, 443, 7000, 7001, 8082, 8083, 8090, 18080, 18083, 18090, 18443, 32768, 45000, 60999, 41641]) expect(reservedPort(p)).toBe(true)
    for (const p of [1024, 5432, 20001, 29999, 61000, 18084]) expect(reservedPort(p)).toBe(false)
  })
})

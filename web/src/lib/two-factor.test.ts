import { describe, expect, it } from 'vitest'
import { cleanCode, cleanRecoveryCode, formatRecoveryCode, groupSecret, isCode, isRecoveryCode, recoveryCodesFile, secondsToNextStep } from './two-factor'

describe('two-factor helpers', () => {
  it('cleanCode keeps six digits', () => {
    expect(cleanCode('123 456')).toBe('123456')
    expect(cleanCode('12-34-56-78')).toBe('123456')
    expect(cleanCode('abc')).toBe('')
    expect(isCode('123456')).toBe(true)
    expect(isCode('12345')).toBe(false)
    expect(isCode('12345a')).toBe(false)
  })

  it('recovery codes are cleaned and shown in two groups', () => {
    expect(cleanRecoveryCode(' ABCDEF-ghjkmn ')).toBe('abcdefghjkmn')
    expect(cleanRecoveryCode('abcdefghjkmnpqr')).toBe('abcdefghjkmn')
    expect(formatRecoveryCode('abcdefghjkmn')).toBe('abcdef-ghjkmn')
    expect(formatRecoveryCode('abc')).toBe('abc')
    expect(isRecoveryCode('abcdef-ghjkmn')).toBe(true)
    expect(isRecoveryCode('abcdef-ghjkm')).toBe(false)
  })

  it('groupSecret splits into fours', () => {
    expect(groupSecret('GEZDGNBVGY3TQOJQ')).toBe('GEZD GNBV GY3T QOJQ')
    expect(groupSecret('GEZD GNBV')).toBe('GEZD GNBV')
  })

  it('the download names the panel, the account and every code', () => {
    const text = recoveryCodesFile(['aaaaaa-bbbbbb', 'cccccc-dddddd'], 'panel.example.com', 'ada@example.com', new Date('2026-11-24T10:00:00Z'))
    expect(text).toContain('panel.example.com · ada@example.com')
    expect(text).toContain('Generated 2026-11-24')
    expect(text).toContain('aaaaaa-bbbbbb\ncccccc-dddddd\n')
  })

  it('counts down to the next 30-second step', () => {
    expect(secondsToNextStep(0)).toBe(30)
    expect(secondsToNextStep(29_999)).toBe(1)
    expect(secondsToNextStep(30_000)).toBe(30)
  })
})

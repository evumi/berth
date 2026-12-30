import { describe, expect, it } from 'vitest'
import { en } from './en'
import { es } from './es'
import { ja } from './ja'
import { zh } from './zh'
import { quotaText, quotaWarningText } from './index'

// Server messages from internal/panel/quota: current wording and the one older panels send.
const current = {
  memory: "the org's configured memory reservations would total 3840 MB (replicas x memory reservation, not memory in use); the team limit is 3686 MB",
  cpu: "the org's configured CPU would total 4000 millicores (replicas x CPU reservation); the team limit is 3600 millicores",
  deployMemory: "cannot deploy queue: the org's configured memory reservations total 3840 MB (replicas x memory reservation, not memory in use). Reduce replicas or memory reservations; the team limit is 3686 MB",
  deployCpu: "cannot deploy queue: the org's configured CPU totals 4000 millicores (replicas x CPU reservation). Reduce replicas or CPU reservations; the team limit is 3600 millicores",
  noCapacity: "the org's configured memory reservations would total 64 MB (replicas x memory reservation, not memory in use); no worker with a known capacity is registered, so the inherited team budget is 0. Connect a worker node and try again",
}
// Panels before memory reservations counted limits.
const limits = {
  ...current,
  memory: current.memory.replaceAll('reservation', 'limit'),
  deployMemory: current.deployMemory.replaceAll('memory reservation', 'memory limit'),
}
const legacy = {
  memory: "the org's services would use 3840 MB of memory (replicas x memory limit); the limit is 3686 MB",
  cpu: "the org's services would use 4000 millicores (replicas x CPU reservation); the limit is 3600",
  deployMemory: "cannot deploy queue: the org's services use 3840 MB of memory; the limit is 3686 MB. Reduce replicas or memory limits",
  deployCpu: "cannot deploy queue: the org's services use 4000 millicores; the limit is 3600. Reduce replicas or CPU reservations",
}

describe('quotaText', () => {
  for (const [name, t] of [['en', en], ['zh', zh], ['ja', ja], ['es', es]] as const) {
    it(`${name}: current and legacy server messages`, () => {
      for (const msgs of [current, limits, legacy]) {
        expect(quotaText(t, msgs.memory)).toBe(t.quota.errors.memory(3840, 3686))
        expect(quotaText(t, msgs.cpu)).toBe(t.quota.errors.cpu(4000, 3600))
        expect(quotaText(t, msgs.deployMemory)).toBe(t.quota.errors.deployMemory('queue', 3840, 3686))
        expect(quotaText(t, msgs.deployCpu)).toBe(t.quota.errors.deployCpu('queue', 4000, 3600))
      }
      expect(quotaText(t, 'the org has reached its limit of 100 static sites (it has 99; this would add 2)')).toBe(t.quota.errors.staticSites(100, 99, 2))
      expect(quotaText(t, 'cannot deploy notes: the org has 101 static sites; the limit is 100')).toBe(t.quota.errors.deployStaticSites('notes', 101, 100))
      expect(quotaText(t, current.noCapacity)).toBe(t.quota.errors.noCapacity)
    })
    it(`${name}: configured limits are not called memory in use`, () => {
      const mem = t.quota.errors.memory(1, 2)
      expect(mem).not.toMatch(/would use|要用/)
      const expectedConfigTerm: Record<typeof name, RegExp> = {
        en: /memory reservations.*configuration, not memory in use/i,
        zh: /内存预留/,
        ja: /メモリ予約/,
        es: /reservas de memoria configuradas/i,
      }
      const expectedAvailable: Record<typeof name, RegExp> = {
        en: /from configuration, not measured/i,
        zh: /不是实测空闲/,
        ja: /設定値ベース/,
        es: /según configuración/i,
      }
      expect(mem).toMatch(expectedConfigTerm[name])
      expect(t.resources.available).toMatch(expectedAvailable[name])
    })
  }
})

// Advisories from a budget derived from worker hardware (Berth-Warnings), as the panel words them.
describe('quotaWarningText', () => {
  const save =
    "the org's configured memory reservations would total 3840 MB (replicas x memory reservation, not memory in use), over the team memory budget of 3523 MB derived from worker hardware; workers have 1843 MB of memory free right now. Saved anyway: that budget only advises"
  const short =
    "the org's configured memory reservations would total 3840 MB (replicas x memory reservation, not memory in use), over the team memory budget of 3523 MB derived from worker hardware; workers have 256 MB of memory free right now, less than the 512 MB this change adds, so containers may be OOM-killed under load. Saved anyway: that budget only advises"
  const deploy =
    "deploying web: the org's configured memory reservations total 3840 MB (replicas x memory reservation, not memory in use), over the team memory budget of 3523 MB derived from worker hardware"

  it('says the numbers and measured free memory in all languages', () => {
    for (const t of [zh, en, ja, es]) {
      const s = quotaWarningText(t, save)!
      expect(s).toContain('3840')
      expect(s).toContain('3523')
      expect(s).toContain('1843')
      expect(quotaWarningText(t, short)).toContain('512')
      expect(quotaWarningText(t, deploy)).toContain('web')
      expect(quotaWarningText(t, deploy)).not.toContain('undefined')
    }
  })

  it('reads warnings of panels that counted limits', () => {
    expect(quotaWarningText(en, save.replaceAll('reservation', 'limit'))).toBe(quotaWarningText(en, save))
  })

  it('leaves unknown messages to the caller', () => {
    expect(quotaWarningText(en, 'something else')).toBeUndefined()
  })
})

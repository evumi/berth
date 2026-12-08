import { describe, expect, it } from 'vitest'
import { cliAuthEn, cliAuthEs, cliAuthJa, cliAuthZh } from './cli-auth'

// The Go catalog (internal/panel/oauth/scopes.go) in consent-page order.
const CATALOG = [
  'account:read', 'org:read', 'org:admin', 'projects:read', 'projects:write', 'projects:delete', 'services:read',
  'services:write', 'deploy', 'deploy:approve', 'logs:read', 'previews:access', 'variables:read', 'variables:write', 'capabilities:read',
  'capabilities:write', 'capabilities:reset', 'api_tokens:write', 'secrets:reveal', 'databases:read', 'databases:query',
  'terminal', 'sandboxes:read', 'sandboxes:write', 'platform:admin',
]

describe('CLI sign-in text', () => {
  it('zh, en, ja, and es have the same keys', () => {
    for (const d of [cliAuthEn, cliAuthJa, cliAuthEs]) {
      expect(Object.keys(d).sort()).toEqual(Object.keys(cliAuthZh).sort())
      expect(Object.keys(d.scopeText).sort()).toEqual(Object.keys(cliAuthZh.scopeText).sort())
      expect(Object.keys(d.groups).sort()).toEqual(Object.keys(cliAuthZh.groups).sort())
    }
  })
  it.each([['zh', cliAuthZh], ['en', cliAuthEn], ['ja', cliAuthJa], ['es', cliAuthEs]] as const)('%s labels and describes every catalog scope', (_, d) => {
    for (const name of CATALOG) {
      expect(d.scopeText[name]?.label, name).toBeTruthy()
      expect(d.scopeText[name]?.desc, name).toBeTruthy()
    }
    expect(Object.keys(d.scopeText).sort()).toEqual([...CATALOG].sort())
  })
  it.each([['zh', cliAuthZh], ['en', cliAuthEn], ['ja', cliAuthJa], ['es', cliAuthEs]] as const)('%s names every offered ttl', (_, d) => {
    for (const ttl of ['1h', '24h', '168h']) {
      expect(d.ttls[ttl]).toBeTruthy()
      expect(d.ttlAfter[ttl]).toBeTruthy()
    }
  })
})

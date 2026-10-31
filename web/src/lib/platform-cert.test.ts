import { describe, expect, it } from 'vitest'
import { platformCertGate } from './platform-cert'

describe('platformCertGate', () => {
  it('issued: nothing blocks the save', () => {
    expect(platformCertGate({ enabled: true, status: 'issued' }, false)).toEqual({ blocked: false })
    // Disabling the toggle keeps an issued certificate usable.
    expect(platformCertGate({ enabled: false, status: 'issued' }, true)).toEqual({ blocked: false })
  })
  it('off: blocked before saving; admins are sent to settings, members to an admin', () => {
    expect(platformCertGate({ enabled: false, status: 'off', reason: 'not_enabled' }, true)).toEqual({ blocked: true, message: 'notEnabled', tone: 'warn', action: 'settings' })
    expect(platformCertGate({ enabled: false, status: 'off', reason: 'not_enabled' }, false)).toEqual({ blocked: true, message: 'notEnabled', tone: 'warn', action: 'contact' })
  })
  it('off because nothing can issue it: names the missing DNS provider or base domain', () => {
    expect(platformCertGate({ enabled: true, status: 'off', reason: 'no_default_provider' }, true).message).toBe('noProvider')
    expect(platformCertGate({ enabled: false, status: 'off', reason: 'no_base_domain' }, false).message).toBe('noBaseDomain')
  })
  it('pending: blocked, waiting needs no admin action from members', () => {
    expect(platformCertGate({ enabled: true, status: 'pending', reason: 'issuing' }, false)).toEqual({ blocked: true, message: 'issuing', tone: 'info', action: undefined })
    expect(platformCertGate({ enabled: true, status: 'pending', reason: 'issuing' }, true).action).toBe('settings')
  })
  it('failed: blocked, an admin must look at the error', () => {
    expect(platformCertGate({ enabled: true, status: 'failed', reason: 'failed' }, false)).toEqual({ blocked: true, message: 'failed', tone: 'danger', action: 'contact' })
    expect(platformCertGate({ enabled: true, status: 'failed', reason: 'failed' }, true).action).toBe('settings')
  })
  it('an older panel without the field: treated as not available, never as issued', () => {
    expect(platformCertGate(undefined, false).blocked).toBe(true)
  })
})

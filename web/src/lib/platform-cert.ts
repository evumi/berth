/** The platform's *.db.<base domain> certificate as the connection view reports it. */
export type PlatformCertStatus = 'off' | 'pending' | 'failed' | 'issued'
export type PlatformCertReason = 'not_enabled' | 'no_default_provider' | 'no_base_domain' | 'issuing' | 'failed'
export interface PlatformCertState {
  enabled: boolean
  status: PlatformCertStatus
  reason?: PlatformCertReason | ''
}

/** What blocks choosing the platform certificate, and what the viewer can do about it. */
export interface PlatformCertGate {
  /** The save would be refused: nothing may be submitted with the platform issuer. */
  blocked: boolean
  /** Message key in t.dbConn.platformCert (undefined when not blocked). */
  message?: 'notEnabled' | 'noProvider' | 'noBaseDomain' | 'issuing' | 'failed'
  tone?: 'warn' | 'danger' | 'info'
  /** settings: a platform admin can fix it in Settings > Platform > DNS Provider.
   * contact: a member must ask a platform admin (no platform access is implied). */
  action?: 'settings' | 'contact'
}

export function platformCertGate(state: PlatformCertState | undefined, platformAdmin: boolean): PlatformCertGate {
  const status = state?.status ?? 'off'
  if (status === 'issued') return { blocked: false }
  const action = platformAdmin ? 'settings' : 'contact'
  if (status === 'pending') return { blocked: true, message: 'issuing', tone: 'info', action: platformAdmin ? 'settings' : undefined }
  if (status === 'failed') return { blocked: true, message: 'failed', tone: 'danger', action }
  const message = state?.reason === 'no_default_provider' ? 'noProvider' : state?.reason === 'no_base_domain' ? 'noBaseDomain' : 'notEnabled'
  return { blocked: true, message, tone: 'warn', action }
}

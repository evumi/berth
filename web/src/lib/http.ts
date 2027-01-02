import type { PlacementConflict } from './types'

export const API_BASE = '/api/v1'
export const CSRF_COOKIE = 'berth_csrf'
export const HOST_CSRF_COOKIE = '__Host-berth_csrf'
export const CSRF_HEADER = 'X-Berth-CSRF'

export type ErrorCode =
  | 'not_found'
  | 'conflict'
  | 'version_conflict'
  | 'demo_limit'
  | 'invalid'
  | 'forbidden'
  | 'unauthorized'
  | 'quota_exceeded'
  | 'rate_limited'
  | 'too_large'
  | 'unavailable'
  | 'not_implemented'
  | 'internal'
  | 'github_error'
  | 'confirm_required'
  | 'capability_disabled'
  | 'write_outcome_unknown'
  | 'database_busy'
  | 'database_permission'
  | 'query_timeout'
  | 'network'
  | 'no_provider_for_zone'
  | 'ambiguous_provider'
  | 'shared_name_not_owned'
  | 'provider_in_use'
  | 'provider_shared_in_use'
  | 'certificate_pending'
  | 'publicly_trusted'
  | 'analytics_in_use'
  | 'reauth_required'
  | 'bad_code'
  | 'two_factor_required'
  | 'data_migration_required'
  | 'ip_block_confirm'
  | 'ip_block_refused'
  | 'ip_block_limit'
  | 'release_frozen'
  | 'pitr_unsupported'
  | 'pitr_unavailable'
  | 'pitr_window'
  | 'pitr_out_of_range'
  | 'quorum'
  | 'cluster_busy'
  | 'still_finishing'
  | 'not_ready'

export const KNOWN_CODES = new Set<string>([
  'not_found',
  'conflict',
  'version_conflict',
  'demo_limit',
  'invalid',
  'forbidden',
  'unauthorized',
  'quota_exceeded',
  'rate_limited',
  'too_large',
  'unavailable',
  'not_implemented',
  'internal',
  'github_error',
  'confirm_required',
  'capability_disabled',
  'write_outcome_unknown',
  'no_provider_for_zone',
  'ambiguous_provider',
  'shared_name_not_owned',
  'provider_in_use',
  'provider_shared_in_use',
  'certificate_pending',
  'publicly_trusted',
  'analytics_in_use',
  'reauth_required',
  'bad_code',
  'two_factor_required',
  'database_busy',
  'database_permission',
  'query_timeout',
  'data_migration_required',
  'ip_block_confirm',
  'ip_block_refused',
  'ip_block_limit',
  'release_frozen',
  'pitr_unsupported',
  'pitr_unavailable',
  'pitr_window',
  'pitr_out_of_range',
  'quorum',
  'cluster_busy',
  'still_finishing',
  'not_ready',
])

export const STATUS_CODES: Record<number, ErrorCode> = {
  401: 'unauthorized',
  403: 'forbidden',
  404: 'not_found',
  409: 'conflict',
  413: 'too_large',
  422: 'invalid',
  429: 'rate_limited',
  502: 'github_error',
  501: 'not_implemented',
  503: 'unavailable',
}

/** Why a request was refused, as a code the page can translate (docs/API.md "Mesh"). */
export interface ApiErrorReason { code: string; message: string; params?: Record<string, string> }

export interface BlockProblem { kind: 'proxy' | 'node' | 'allow_list' | 'self' | 'wide'; hard: boolean; value?: string }

/** Error envelope: {"error": {"code", "message", "field?"}}. */
export class ApiError extends Error {
  readonly status: number
  readonly code: ErrorCode
  readonly field?: string
  readonly retryAfter?: number
  /** `ambiguous_provider` only: the DNS provider ids the client may offer to choose from. */
  readonly candidates?: string[]
  /** False when the response had no JSON error envelope (e.g. a proxy's 502 page). */
  readonly envelope: boolean
  /** `data_migration_required` only: why the region list would leave data outside it. */
  readonly conflicts?: PlacementConflict[]
  /** Mesh routes only. */
  readonly reason?: ApiErrorReason
  /** `ip_block_confirm` and `ip_block_refused` only: why the address should or cannot be blocked. */
  readonly problems?: BlockProblem[]
  constructor(
    status: number,
    code: ErrorCode,
    message: string,
    field?: string,
    retryAfter?: number,
    envelope = true,
    candidates?: string[],
    conflicts?: PlacementConflict[],
    reason?: ApiErrorReason,
    problems?: BlockProblem[],
  ) {
    super(message)
    this.name = 'ApiError'
    this.status = status
    this.code = code
    this.field = field
    this.retryAfter = retryAfter
    this.envelope = envelope
    this.candidates = candidates
    this.conflicts = conflicts
    this.reason = reason
    this.problems = problems
  }
}

/** The conflicts of a 409 `data_migration_required`, else undefined. */
export function placementConflicts(err: unknown): PlacementConflict[] | undefined {
  return err instanceof ApiError && err.code === 'data_migration_required' ? (err.conflicts ?? []) : undefined
}

export function readCookie(name: string): string | undefined {
  if (typeof document === 'undefined') return undefined
  let found: string | undefined
  for (const part of document.cookie.split(';')) {
    const [k, ...v] = part.trim().split('=')
    if (k === name) {
      if (found !== undefined) return undefined
      found = decodeURIComponent(v.join('='))
    }
  }
  return found
}

export function readCSRFCookie(): string | undefined {
  return readCookie(HOST_CSRF_COOKIE) ?? readCookie(CSRF_COOKIE)
}

/** Advisories a successful mutating request carried (Berth-Warnings: a JSON string array). */
type WarningListener = (messages: string[]) => void
const warningListeners = new Set<WarningListener>()

export function onServerWarnings(fn: WarningListener): () => void {
  warningListeners.add(fn)
  return () => warningListeners.delete(fn)
}

export function emitWarnings(res: Response) {
  const raw = res.headers?.get('Berth-Warnings')
  if (!raw) return
  try {
    const list = JSON.parse(raw) as unknown
    if (Array.isArray(list) && list.length > 0) warningListeners.forEach((f) => f(list.map(String)))
  } catch {
    // A malformed header is not worth failing a request that succeeded.
  }
}

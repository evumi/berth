/** Error codes. Server codes come from the response body; the last four are raised by the client. */
export type ErrorCode =
  | 'unauthorized'
  | 'capability_disabled'
  | 'not_found'
  | 'bad_request'
  | 'conflict'
  | 'too_large'
  | 'rate_limited'
  | 'quota_exceeded'
  | 'unavailable'
  | 'queue_full'
  | 'timeout'
  | 'network'
  | 'invalid_response'
  | 'missing_env'
  | (string & {});

export class BerthError extends Error {
  override name = 'BerthError';
  readonly code: ErrorCode;
  /** HTTP status, when the error came from a response. */
  readonly status?: number;
  /** Parsed Retry-After, for 429 responses. */
  readonly retryAfterMs?: number;

  constructor(code: ErrorCode, message: string, extra: { status?: number; retryAfterMs?: number; cause?: unknown } = {}) {
    super(message, extra.cause === undefined ? undefined : { cause: extra.cause });
    this.code = code;
    this.status = extra.status;
    this.retryAfterMs = extra.retryAfterMs;
  }
}

const statusCodes: Record<number, ErrorCode> = {
  400: 'bad_request',
  401: 'unauthorized',
  403: 'unauthorized',
  404: 'not_found',
  409: 'conflict',
  413: 'too_large',
  429: 'rate_limited',
  507: 'queue_full',
};

/** Builds an error from a non-2xx response body of the form {"error":{"code","message"}}. */
export function responseError(status: number, body: string, retryAfter: string | null): BerthError {
  let code: ErrorCode = statusCodes[status] ?? (status >= 500 ? 'unavailable' : 'bad_request');
  let message = `request failed with HTTP ${status}`;
  try {
    const e = JSON.parse(body)?.error;
    if (typeof e?.code === 'string' && e.code) code = e.code;
    if (typeof e?.message === 'string' && e.message) message = e.message;
  } catch {
    // Non-JSON error body (proxy page etc.): keep the generic message.
  }
  return new BerthError(code, message, { status, retryAfterMs: status === 429 ? parseRetryAfter(retryAfter) : undefined });
}

/** Retry-After is either delta-seconds or an HTTP date. */
export function parseRetryAfter(v: string | null): number | undefined {
  if (!v) return undefined;
  const s = Number(v);
  if (Number.isFinite(s)) return Math.max(0, s * 1000);
  const t = Date.parse(v);
  return Number.isNaN(t) ? undefined : Math.max(0, t - Date.now());
}

/** Error codes. The first four come from the server; the rest are raised by the client. */
export type ErrorCode =
  | 'unauthorized'
  | 'not_found'
  | 'bad_request'
  | 'unavailable'
  | 'rate_limited'
  | 'timeout'
  | 'network'
  | 'invalid_response'
  | 'missing_env'
  | 'fallback'
  | 'closed'
  | 'subscriber'
  | (string & {});

export class BerthConfigError extends Error {
  override name = 'BerthConfigError';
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

const statusCodes: Record<number, ErrorCode> = { 400: 'bad_request', 401: 'unauthorized', 403: 'unauthorized', 404: 'not_found', 429: 'rate_limited' };

/** Builds an error from a non-2xx/304 response body of the form {"error":{"code","message"}}. */
export function responseError(status: number, body: string, retryAfter: string | null): BerthConfigError {
  let code: ErrorCode = statusCodes[status] ?? (status >= 500 ? 'unavailable' : 'bad_request');
  let message = `config request failed with HTTP ${status}`;
  try {
    const e = JSON.parse(body)?.error;
    if (typeof e?.code === 'string' && status !== 429) code = e.code;
    if (typeof e?.message === 'string' && e.message) message = e.message;
  } catch {
    // Non-JSON error body (proxy page etc.): keep the generic message.
  }
  return new BerthConfigError(code, message, { status, retryAfterMs: parseRetryAfter(retryAfter) });
}

/** Retry-After is either delta-seconds or an HTTP date. */
export function parseRetryAfter(v: string | null): number | undefined {
  if (!v) return undefined;
  const s = Number(v);
  if (Number.isFinite(s)) return Math.max(0, s * 1000);
  const t = Date.parse(v);
  return Number.isNaN(t) ? undefined : Math.max(0, t - Date.now());
}

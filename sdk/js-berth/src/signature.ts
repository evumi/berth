import { hmacSha256, toHex } from './sha256.js';

/** Why a signature was rejected. */
export type SignatureError = 'missing' | 'malformed' | 'expired' | 'mismatch';

export interface VerifyOptions {
  /** The receiver's clock: a Date or unix seconds. Default: now. */
  now?: Date | number;
  /** How far the signature's timestamp may be from now, both ways. Default 300. */
  toleranceSeconds?: number;
}

export type RawBody = string | Uint8Array | ArrayBuffer;

const utf8 = new TextEncoder();
const bytes = (v: RawBody): Uint8Array => (typeof v === 'string' ? utf8.encode(v) : v instanceof Uint8Array ? v : new Uint8Array(v));

const INT64_MAX = (1n << 63n) - 1n;
const INT64_MIN = -(1n << 63n);

/**
 * Checks a Berth-Signature header (`t=<unix>,v1=<hex>`) against the raw request body and says
 * why it fails, or null when it is valid. Synchronous; never throws. Several v1 values are
 * accepted (one must match), so the secret can be rotated; unknown keys are ignored.
 */
export function checkSignature(secret: string | Uint8Array, header: string | null | undefined, rawBody: RawBody, opts: VerifyOptions = {}): SignatureError | null {
  try {
    if (typeof header !== 'string' || header.trim() === '') return 'missing';
    let t: bigint | undefined;
    const sigs: string[] = [];
    for (const part of header.split(',')) {
      const p = part.trim();
      const i = p.indexOf('=');
      if (i < 0) return 'malformed';
      const k = p.slice(0, i);
      const v = p.slice(i + 1);
      if (k === 't') {
        if (t !== undefined || !/^[+-]?[0-9]+$/.test(v)) return 'malformed';
        t = BigInt(v);
        if (t > INT64_MAX || t < INT64_MIN) return 'malformed';
      } else if (k === 'v1') {
        sigs.push(v);
      }
    }
    if (t === undefined || sigs.length === 0) return 'malformed';

    const nowOpt = opts.now ?? Date.now() / 1000;
    const now = BigInt(Math.floor(nowOpt instanceof Date ? nowOpt.getTime() / 1000 : nowOpt));
    const tolerance = BigInt(Math.floor(opts.toleranceSeconds ?? 300));
    const d = now - t;
    if ((d < 0n ? -d : d) > tolerance) return 'expired';

    const key = typeof secret === 'string' ? utf8.encode(secret) : secret;
    if (key.length === 0) return 'mismatch';
    const want = toHex(hmacSha256(key, utf8.encode(t.toString() + '.'), bytes(rawBody)));
    let ok = false;
    for (const s of sigs) if (equal(s.toLowerCase(), want)) ok = true;
    return ok ? null : 'mismatch';
  } catch {
    return 'malformed';
  }
}

/** Constant time for equal lengths; the length of a hex HMAC is public. */
function equal(a: string, b: string): boolean {
  if (a.length !== b.length) return false;
  let diff = 0;
  for (let i = 0; i < a.length; i++) diff |= a.charCodeAt(i) ^ b.charCodeAt(i);
  return diff === 0;
}

/**
 * Whether a Berth-Signature header is valid for the raw request body. Verify the bytes as they
 * arrived, before any JSON parsing. Synchronous; never throws.
 */
export function verifySignature(secret: string | Uint8Array, header: string | null | undefined, rawBody: RawBody, opts?: VerifyOptions): boolean {
  return checkSignature(secret, header, rawBody, opts) === null;
}

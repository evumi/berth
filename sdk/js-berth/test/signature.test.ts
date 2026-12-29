import { createHmac, createHash, randomBytes } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { describe, expect, it } from 'vitest';
import { checkSignature, verifySignature } from '../src/index.js';
import { hmacSha256, hmacSha256Pure, sha256, sha256Pure, toHex } from '../src/sha256.js';

interface Vector {
  name: string;
  secret: string;
  body_base64: string;
  header: string;
  now: number;
  valid: boolean;
  error?: string;
}

const vectors: Vector[] = JSON.parse(readFileSync(new URL('../../testdata/signature-vectors.json', import.meta.url), 'utf8'));

const sign = (secret: string, t: number, body: string | Uint8Array) => createHmac('sha256', secret).update(`${t}.`).update(body).digest('hex');

describe('shared vectors', () => {
  it('has vectors', () => expect(vectors.length).toBeGreaterThan(5));
  for (const v of vectors) {
    it(v.name, () => {
      const body = new Uint8Array(Buffer.from(v.body_base64, 'base64'));
      expect(checkSignature(v.secret, v.header, body, { now: v.now })).toBe(v.valid ? null : v.error);
      expect(verifySignature(v.secret, v.header, body, { now: v.now })).toBe(v.valid);
      expect(verifySignature(v.secret, v.header, body.buffer.slice(body.byteOffset, body.byteOffset + body.byteLength), { now: new Date(v.now * 1000) })).toBe(v.valid);
    });
  }
});

describe('sha256 / hmac', () => {
  it('matches node:crypto for many lengths and keys (native and pure streaming fallback)', () => {
    for (let n = 0; n < 300; n++) {
      const data = randomBytes(n);
      const wantHash = createHash('sha256').update(data).digest('hex');
      expect(toHex(sha256(data))).toBe(wantHash);
      expect(toHex(sha256Pure(data.subarray(0, n >> 2), data.subarray(n >> 2, n >> 1), data.subarray(n >> 1)))).toBe(wantHash);
      const key = randomBytes((n * 7) % 150);
      const wantHmac = createHmac('sha256', key).update(data).digest('hex');
      expect(toHex(hmacSha256(key, data.subarray(0, n >> 1), data.subarray(n >> 1)))).toBe(wantHmac);
      expect(toHex(hmacSha256Pure(key, data.subarray(0, n >> 1), data.subarray(n >> 1)))).toBe(wantHmac);
    }
    const big = randomBytes(300 * 1024);
    const wantBig = createHash('sha256').update(big).digest('hex');
    expect(toHex(sha256(big))).toBe(wantBig);
    expect(toHex(sha256Pure(big.subarray(0, 123), big.subarray(123, 65537), big.subarray(65537)))).toBe(wantBig);
  });
});

describe('verifySignature', () => {
  const secret = 'bsk_test';
  const body = '{"a":"é"}';
  const now = 1761470000;
  const sig = sign(secret, now, body);

  it('accepts string and byte bodies alike', () => {
    expect(verifySignature(secret, `t=${now},v1=${sig}`, body, { now })).toBe(true);
    expect(verifySignature(secret, `t=${now},v1=${sig}`, new TextEncoder().encode(body), { now })).toBe(true);
    expect(verifySignature(new TextEncoder().encode(secret), `t=${now},v1=${sig}`, body, { now })).toBe(true);
  });

  it('defaults now to the clock', () => {
    const t = Math.floor(Date.now() / 1000);
    expect(verifySignature(secret, `t=${t},v1=${sign(secret, t, body)}`, body)).toBe(true);
    expect(verifySignature(secret, `t=${t - 301},v1=${sign(secret, t - 301, body)}`, body)).toBe(false);
  });

  it('honours toleranceSeconds', () => {
    expect(checkSignature(secret, `t=${now},v1=${sig}`, body, { now: now + 100, toleranceSeconds: 60 })).toBe('expired');
    expect(checkSignature(secret, `t=${now},v1=${sig}`, body, { now: now + 100, toleranceSeconds: 100 })).toBe(null);
  });

  it.each([
    [`t=${now},v1=${sig.toUpperCase()}`, null],
    [`t=${now},v1=${sig},`, 'malformed'],
    [`t=${now},t=${now},v1=${sig}`, 'malformed'],
    [`t=abc,v1=${sig}`, 'malformed'],
    [`t=1.5,v1=${sig}`, 'malformed'],
    [`T=${now},v1=${sig}`, 'malformed'],
    [`t=${now},V1=${sig}`, 'malformed'],
    [`t=99999999999999999999,v1=${sig}`, 'malformed'],
    [`t=+${now},v1=${sig}`, null],
    [`t=${now},v1=${sig.slice(1)}`, 'mismatch'],
    [`t=${now + 1},v1=${sig}`, 'mismatch'],
    ['   ', 'missing'],
  ])('%s → %s', (header, want) => {
    expect(checkSignature(secret, header, body, { now })).toBe(want);
  });

  it('never throws', () => {
    expect(verifySignature(secret, null, body)).toBe(false);
    expect(verifySignature(secret, undefined, body)).toBe(false);
    expect(verifySignature(secret, 42 as unknown as string, body)).toBe(false);
    expect(verifySignature(secret, `t=${now},v1=${sig}`, null as unknown as string, { now })).toBe(false);
    expect(verifySignature(secret, `t=${now},v1=${sig}`, body, { now: Number.NaN })).toBe(false);
  });
});

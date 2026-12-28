// Synchronous SHA-256 & HMAC-SHA256.
// On Node.js and Bun, uses native node:crypto via process.getBuiltinModule('node:crypto')
// (zero full-body copy, 50x-100x faster). Falls back to a streaming pure-JS FIPS 180-4
// implementation (also without full-body concatenation) on Workers and browsers.

interface NodeCryptoModule {
  createHash(algorithm: string): { update(data: Uint8Array): unknown; digest(): Uint8Array };
  createHmac(algorithm: string, key: Uint8Array): { update(data: Uint8Array): unknown; digest(): Uint8Array };
}

let nodeCryptoChecked = false;
let cachedNodeCrypto: NodeCryptoModule | null = null;

function getNodeCrypto(): NodeCryptoModule | null {
  if (nodeCryptoChecked) return cachedNodeCrypto;
  nodeCryptoChecked = true;
  const proc = (globalThis as { process?: { getBuiltinModule?: (id: string) => unknown } }).process;
  if (proc && typeof proc.getBuiltinModule === 'function') {
    try {
      const mod = proc.getBuiltinModule('node:crypto') as Partial<NodeCryptoModule> | undefined;
      if (mod && typeof mod.createHash === 'function' && typeof mod.createHmac === 'function') {
        cachedNodeCrypto = mod as NodeCryptoModule;
      }
    } catch {
      // node:crypto unavailable in this runtime; stay on pure-JS streaming fallback.
    }
  }
  return cachedNodeCrypto;
}

const K = new Uint32Array([
  0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
  0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
  0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
  0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
  0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
  0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
  0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
  0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2,
]);

function compressBlock(h: Uint32Array, w: Uint32Array, src: Uint8Array, off: number): void {
  for (let t = 0; t < 16; t++) {
    const p = off + (t << 2);
    w[t] = ((src[p]! << 24) | (src[p + 1]! << 16) | (src[p + 2]! << 8) | src[p + 3]!) >>> 0;
  }
  for (let t = 16; t < 64; t++) {
    const a = w[t - 15]!;
    const b = w[t - 2]!;
    const s0 = ((a >>> 7) | (a << 25)) ^ ((a >>> 18) | (a << 14)) ^ (a >>> 3);
    const s1 = ((b >>> 17) | (b << 15)) ^ ((b >>> 19) | (b << 13)) ^ (b >>> 10);
    w[t] = (w[t - 16]! + s0 + w[t - 7]! + s1) | 0;
  }
  let a = h[0]!, b = h[1]!, c = h[2]!, d = h[3]!, e = h[4]!, f = h[5]!, g = h[6]!, hh = h[7]!;
  for (let t = 0; t < 64; t++) {
    const S1 = ((e >>> 6) | (e << 26)) ^ ((e >>> 11) | (e << 21)) ^ ((e >>> 25) | (e << 7));
    const ch = (e & f) ^ (~e & g);
    const t1 = (hh + S1 + ch + K[t]! + w[t]!) | 0;
    const S0 = ((a >>> 2) | (a << 30)) ^ ((a >>> 13) | (a << 19)) ^ ((a >>> 22) | (a << 10));
    const maj = (a & b) ^ (a & c) ^ (b & c);
    const t2 = (S0 + maj) | 0;
    hh = g;
    g = f;
    f = e;
    e = (d + t1) | 0;
    d = c;
    c = b;
    b = a;
    a = (t1 + t2) | 0;
  }
  h[0] = (h[0]! + a) | 0;
  h[1] = (h[1]! + b) | 0;
  h[2] = (h[2]! + c) | 0;
  h[3] = (h[3]! + d) | 0;
  h[4] = (h[4]! + e) | 0;
  h[5] = (h[5]! + f) | 0;
  h[6] = (h[6]! + g) | 0;
  h[7] = (h[7]! + hh) | 0;
}

/** Pure-JS streaming SHA-256 of the concatenation of parts (zero full-body copy). */
export function sha256Pure(...parts: Uint8Array[]): Uint8Array {
  const h = new Uint32Array([0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a, 0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19]);
  const w = new Uint32Array(64);
  const block = new Uint8Array(64);
  let bufLen = 0;
  let totalLen = 0;

  for (const part of parts) {
    let off = 0;
    const len = part.length;
    totalLen += len;
    if (bufLen > 0) {
      const need = 64 - bufLen;
      if (len < need) {
        block.set(part, bufLen);
        bufLen += len;
        continue;
      }
      block.set(part.subarray(0, need), bufLen);
      compressBlock(h, w, block, 0);
      bufLen = 0;
      off = need;
    }
    while (len - off >= 64) {
      compressBlock(h, w, part, off);
      off += 64;
    }
    if (off < len) {
      block.set(part.subarray(off), 0);
      bufLen = len - off;
    }
  }

  block[bufLen++] = 0x80;
  if (bufLen > 56) {
    block.fill(0, bufLen, 64);
    compressBlock(h, w, block, 0);
    bufLen = 0;
  }
  block.fill(0, bufLen, 56);
  const bits = totalLen * 8;
  const view = new DataView(block.buffer);
  view.setUint32(56, Math.floor(bits / 0x100000000));
  view.setUint32(60, bits >>> 0);
  compressBlock(h, w, block, 0);

  const out = new Uint8Array(32);
  const ov = new DataView(out.buffer);
  for (let i = 0; i < 8; i++) ov.setUint32(i * 4, h[i]!);
  return out;
}

/** Pure-JS streaming HMAC-SHA256(key, concatenation of parts) (zero full-body copy). */
export function hmacSha256Pure(key: Uint8Array, ...parts: Uint8Array[]): Uint8Array {
  const k = key.length > 64 ? sha256Pure(key) : key;
  const ipad = new Uint8Array(64);
  const opad = new Uint8Array(64);
  for (let i = 0; i < 64; i++) {
    const b = i < k.length ? k[i]! : 0;
    ipad[i] = b ^ 0x36;
    opad[i] = b ^ 0x5c;
  }
  return sha256Pure(opad, sha256Pure(ipad, ...parts));
}

/** SHA-256 of the concatenation of parts. */
export function sha256(...parts: Uint8Array[]): Uint8Array {
  const nc = getNodeCrypto();
  if (nc) {
    const hash = nc.createHash('sha256');
    for (const p of parts) hash.update(p);
    const d = hash.digest();
    return new Uint8Array(d.buffer, d.byteOffset, d.byteLength);
  }
  return sha256Pure(...parts);
}

/** HMAC-SHA256(key, concatenation of parts). */
export function hmacSha256(key: Uint8Array, ...parts: Uint8Array[]): Uint8Array {
  const nc = getNodeCrypto();
  if (nc) {
    const hmac = nc.createHmac('sha256', key);
    for (const p of parts) hmac.update(p);
    const d = hmac.digest();
    return new Uint8Array(d.buffer, d.byteOffset, d.byteLength);
  }
  return hmacSha256Pure(key, ...parts);
}

const HEX = '0123456789abcdef';

export function toHex(b: Uint8Array): string {
  let s = '';
  for (const x of b) s += HEX[x >> 4]! + HEX[x & 15]!;
  return s;
}

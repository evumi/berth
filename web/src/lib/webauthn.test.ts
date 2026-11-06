import { describe, expect, it } from 'vitest'
import { b64urlToBytes, bytesToB64url, creationOptionsFromJSON, credentialToJSON, requestOptionsFromJSON, webauthnFailure } from './webauthn'

const bytes = (...b: number[]) => new Uint8Array(b)

describe('base64url', () => {
  it.each([
    [[], ''],
    [[0], 'AA'],
    [[0xff], '_w'],
    [[0xfb, 0xff], '-_8'],
    [[1, 2, 3], 'AQID'],
    [[0xfa, 0xfb, 0xfc, 0xfd], '-vv8_Q'],
  ])('encodes %j as %s without padding', (input, out) => {
    expect(bytesToB64url(bytes(...input))).toBe(out)
    expect([...b64urlToBytes(out)]).toEqual(input)
  })
  it('round-trips every byte value, ArrayBuffers and views into larger buffers', () => {
    const all = Uint8Array.from({ length: 256 }, (_, i) => i)
    expect([...b64urlToBytes(bytesToB64url(all))]).toEqual([...all])
    expect(bytesToB64url(all.buffer)).toBe(bytesToB64url(all))
    expect(bytesToB64url(all.subarray(250, 253))).toBe(bytesToB64url(bytes(250, 251, 252)))
  })
  it('handles inputs larger than one String.fromCharCode chunk', () => {
    const big = Uint8Array.from({ length: 70000 }, (_, i) => (i * 7) % 256)
    expect([...b64urlToBytes(bytesToB64url(big))]).toEqual([...big])
  })
  it('accepts padded and standard-alphabet input', () => {
    expect([...b64urlToBytes('-_8=')]).toEqual([0xfb, 0xff])
    expect([...b64urlToBytes('+/8')]).toEqual([0xfb, 0xff])
  })
  it.each(['a', 'ab$c', 'a b'])('rejects malformed %j', (s) => {
    expect(() => b64urlToBytes(s)).toThrow(TypeError)
  })
})

describe('options from JSON (fallback without parse*OptionsFromJSON)', () => {
  it('decodes challenge, user id and excluded credentials for registration', () => {
    const o = creationOptionsFromJSON({
      challenge: 'AQID', rp: { id: 'panel.example.com', name: 'Berth' },
      user: { id: '_w', name: 'a@example.com', displayName: 'Ada' },
      pubKeyCredParams: [{ type: 'public-key', alg: -7 }],
      excludeCredentials: [{ type: 'public-key', id: 'AA', transports: ['internal'] }],
      authenticatorSelection: { residentKey: 'required', userVerification: 'required' },
    }, false)
    expect([...new Uint8Array(o.challenge as ArrayBuffer)]).toEqual([1, 2, 3])
    expect([...new Uint8Array(o.user.id as ArrayBuffer)]).toEqual([0xff])
    expect(o.user.name).toBe('a@example.com')
    expect(o.rp.id).toBe('panel.example.com')
    expect(o.excludeCredentials?.[0]).toMatchObject({ type: 'public-key', transports: ['internal'] })
    expect([...new Uint8Array(o.excludeCredentials![0]!.id as ArrayBuffer)]).toEqual([0])
    expect(o.authenticatorSelection?.residentKey).toBe('required')
  })
  it('keeps discoverable sign-in discoverable (no allowCredentials)', () => {
    const o = requestOptionsFromJSON({ challenge: 'AQID', rpId: 'panel.example.com', userVerification: 'required' }, false)
    expect('allowCredentials' in o).toBe(false)
    expect([...new Uint8Array(o.challenge as ArrayBuffer)]).toEqual([1, 2, 3])
  })
  it('decodes allowCredentials for step-up', () => {
    const o = requestOptionsFromJSON({ challenge: 'AA', allowCredentials: [{ type: 'public-key', id: '-_8' }] }, false)
    expect([...new Uint8Array(o.allowCredentials![0]!.id as ArrayBuffer)]).toEqual([0xfb, 0xff])
  })
})

describe('credentialToJSON fallback', () => {
  const buf = (...b: number[]) => bytes(...b).buffer
  it('encodes a registration response', () => {
    const json = credentialToJSON({
      id: '-_8', rawId: buf(0xfb, 0xff), type: 'public-key', authenticatorAttachment: 'platform',
      getClientExtensionResults: () => ({ credProps: { rk: true } }),
      response: { clientDataJSON: buf(1), attestationObject: buf(2, 3), getTransports: () => ['internal', 'hybrid'] },
    }, false)
    expect(json).toEqual({
      id: '-_8', rawId: '-_8', type: 'public-key', authenticatorAttachment: 'platform',
      clientExtensionResults: { credProps: { rk: true } },
      response: { clientDataJSON: 'AQ', attestationObject: 'AgM', transports: ['internal', 'hybrid'] },
    })
  })
  it('encodes an assertion response, omitting an absent user handle', () => {
    const base = { id: 'AA', rawId: buf(0), type: 'public-key', response: { clientDataJSON: buf(1), authenticatorData: buf(2), signature: buf(3) } }
    expect(credentialToJSON({ ...base, response: { ...base.response, userHandle: buf(0xff) } }, false)).toEqual({
      id: 'AA', rawId: 'AA', type: 'public-key', authenticatorAttachment: null, clientExtensionResults: {},
      response: { clientDataJSON: 'AQ', authenticatorData: 'Ag', signature: 'Aw', userHandle: '_w' },
    })
    expect((credentialToJSON({ ...base, response: { ...base.response, userHandle: null } }, false).response as object)).not.toHaveProperty('userHandle')
  })
  it('prefers the browser toJSON when present', () => {
    const c = { id: 'x', rawId: buf(0), type: 'public-key', response: { clientDataJSON: buf(0) }, toJSON: () => ({ native: true }) }
    expect(credentialToJSON(c)).toEqual({ native: true })
  })
})

it.each([
  ['AbortError', 'aborted'],
  ['NotAllowedError', 'cancelled'],
  ['InvalidStateError', 'exists'],
  ['SecurityError', 'insecure'],
  ['NotSupportedError', 'unsupported'],
  ['TypeError', undefined],
] as const)('classifies %s', (name, kind) => {
  expect(webauthnFailure(Object.assign(new Error('x'), { name }))).toBe(kind)
})

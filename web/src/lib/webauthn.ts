// WebAuthn helpers for passkeys. The server speaks the JSON encoding of the WebAuthn spec
// (every binary field base64url without padding); browsers want ArrayBuffers. Newer browsers
// convert both ways themselves (parse*OptionsFromJSON / toJSON); older ones use the fallbacks.

/** base64url (RFC 4648 §5) without padding; padded input and standard base64 are accepted too. */
export function bytesToB64url(input: ArrayBuffer | ArrayBufferView): string {
  const bytes = input instanceof ArrayBuffer ? new Uint8Array(input) : new Uint8Array(input.buffer, input.byteOffset, input.byteLength)
  let bin = ''
  for (let i = 0; i < bytes.length; i += 0x8000) bin += String.fromCharCode(...bytes.subarray(i, i + 0x8000))
  return btoa(bin).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')
}

export function b64urlToBytes(s: string): Uint8Array<ArrayBuffer> {
  const clean = s.replace(/=+$/, '').replace(/-/g, '+').replace(/_/g, '/')
  if (!/^[A-Za-z0-9+/]*$/.test(clean) || clean.length % 4 === 1) throw new TypeError('invalid base64url')
  const bin = atob(clean + '='.repeat((4 - (clean.length % 4)) % 4))
  const out = new Uint8Array(bin.length)
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i)
  return out
}

type Json = Record<string, unknown>
type Descriptor = { id: string; type?: string; transports?: string[] }

function descriptors(list: unknown): PublicKeyCredentialDescriptor[] | undefined {
  if (!Array.isArray(list)) return undefined
  return (list as Descriptor[]).map(({ id, transports }) => ({
    type: 'public-key' as const,
    id: b64urlToBytes(id),
    ...(transports ? { transports: transports as AuthenticatorTransport[] } : {}),
  }))
}

type WithJSON = typeof PublicKeyCredential & {
  parseCreationOptionsFromJSON?: (o: Json) => PublicKeyCredentialCreationOptions
  parseRequestOptionsFromJSON?: (o: Json) => PublicKeyCredentialRequestOptions
}
function native(): WithJSON | undefined {
  return typeof PublicKeyCredential === 'undefined' ? undefined : (PublicKeyCredential as WithJSON)
}

/** `options.publicKey` from a passkey registration begin, ready for navigator.credentials.create. */
export function creationOptionsFromJSON(o: Json, useNative = true): PublicKeyCredentialCreationOptions {
  const parse = useNative ? native()?.parseCreationOptionsFromJSON : undefined
  if (parse) return parse(o)
  const user = o.user as Json & { id: string }
  return {
    ...(o as unknown as PublicKeyCredentialCreationOptions),
    challenge: b64urlToBytes(o.challenge as string),
    user: { ...(user as unknown as PublicKeyCredentialUserEntity), id: b64urlToBytes(user.id) },
    excludeCredentials: descriptors(o.excludeCredentials),
  }
}

/** `options.publicKey` from a sign-in or step-up begin, ready for navigator.credentials.get. */
export function requestOptionsFromJSON(o: Json, useNative = true): PublicKeyCredentialRequestOptions {
  const parse = useNative ? native()?.parseRequestOptionsFromJSON : undefined
  if (parse) return parse(o)
  const out: PublicKeyCredentialRequestOptions = {
    ...(o as unknown as PublicKeyCredentialRequestOptions),
    challenge: b64urlToBytes(o.challenge as string),
  }
  const allow = descriptors(o.allowCredentials)
  if (allow) out.allowCredentials = allow
  else delete out.allowCredentials
  return out
}

type CredentialLike = {
  id: string
  rawId: ArrayBuffer
  type: string
  authenticatorAttachment?: string | null
  getClientExtensionResults?: () => unknown
  toJSON?: () => unknown
  response: {
    clientDataJSON: ArrayBuffer
    attestationObject?: ArrayBuffer
    getTransports?: () => string[]
    authenticatorData?: ArrayBuffer
    signature?: ArrayBuffer
    userHandle?: ArrayBuffer | null
  }
}

/** The registration or assertion JSON the server expects (what `credential.toJSON()` returns). */
export function credentialToJSON(c: CredentialLike, useNative = true): Json {
  if (useNative && typeof c.toJSON === 'function') return c.toJSON() as Json
  const r = c.response
  const response: Json = { clientDataJSON: bytesToB64url(r.clientDataJSON) }
  if (r.attestationObject) {
    response.attestationObject = bytesToB64url(r.attestationObject)
    response.transports = r.getTransports?.() ?? []
  } else {
    response.authenticatorData = bytesToB64url(r.authenticatorData!)
    response.signature = bytesToB64url(r.signature!)
    if (r.userHandle) response.userHandle = bytesToB64url(r.userHandle)
  }
  return {
    id: c.id,
    rawId: bytesToB64url(c.rawId),
    type: c.type,
    authenticatorAttachment: c.authenticatorAttachment ?? null,
    clientExtensionResults: c.getClientExtensionResults?.() ?? {},
    response,
  }
}

/** Whether this browser, on this page, can run passkey ceremonies at all. */
export function webauthnSupported(): boolean {
  return typeof window !== 'undefined' && window.isSecureContext && typeof window.PublicKeyCredential === 'function' && !!navigator.credentials
}

/** Passkey suggestions in the username field's autofill (conditional mediation). */
export async function conditionalMediationSupported(): Promise<boolean> {
  if (!webauthnSupported()) return false
  const pkc = window.PublicKeyCredential as WithJSON & { isConditionalMediationAvailable?: () => Promise<boolean> }
  try {
    return (await pkc.isConditionalMediationAvailable?.()) ?? false
  } catch {
    return false
  }
}

export async function createPasskey(publicKey: Json): Promise<Json> {
  const cred = await navigator.credentials.create({ publicKey: creationOptionsFromJSON(publicKey) })
  if (!cred) throw new DOMException('no credential', 'NotAllowedError')
  return credentialToJSON(cred as unknown as CredentialLike)
}

export async function getPasskey(publicKey: Json, opts: { conditional?: boolean; signal?: AbortSignal } = {}): Promise<Json> {
  const cred = await navigator.credentials.get({
    publicKey: requestOptionsFromJSON(publicKey),
    ...(opts.conditional ? { mediation: 'conditional' as CredentialMediationRequirement } : {}),
    signal: opts.signal,
  })
  if (!cred) throw new DOMException('no credential', 'NotAllowedError')
  return credentialToJSON(cred as unknown as CredentialLike)
}

export type WebAuthnFailure = 'aborted' | 'cancelled' | 'exists' | 'insecure' | 'unsupported'

/** Classifies a browser-side ceremony error; undefined for anything else (e.g. an ApiError). */
export function webauthnFailure(e: unknown): WebAuthnFailure | undefined {
  const name = e && typeof e === 'object' && 'name' in e ? String((e as { name: unknown }).name) : ''
  switch (name) {
    case 'AbortError': return 'aborted'
    // The user dismissed the prompt, it timed out, or no matching passkey was chosen.
    case 'NotAllowedError': return 'cancelled'
    case 'InvalidStateError': return 'exists'
    case 'SecurityError': return 'insecure'
    case 'NotSupportedError': return 'unsupported'
    default: return undefined
  }
}

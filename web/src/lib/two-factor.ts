// Pure helpers of the two-factor UI (components/two-factor.tsx, the login page's second step).

/** Digits only, at most six: what a code field keeps from what was typed or pasted. */
export function cleanCode(v: string): string {
  return v.replace(/\D/g, '').slice(0, 6)
}

export const isCode = (v: string) => /^\d{6}$/.test(v)

/** What a recovery-code field keeps: lower case letters and digits, dashes and spaces dropped, 12 at most. */
export function cleanRecoveryCode(v: string): string {
  return v.toLowerCase().replace(/[^a-z0-9]/g, '').slice(0, 12)
}

/** Shows a recovery code as typed in groups: abcdef-ghjkmn. */
export function formatRecoveryCode(v: string): string {
  const c = cleanRecoveryCode(v)
  return c.length > 6 ? `${c.slice(0, 6)}-${c.slice(6)}` : c
}

export const isRecoveryCode = (v: string) => cleanRecoveryCode(v).length === 12

/** A secret in groups of four, for reading it off the screen: GEZD GNBV ... */
export function groupSecret(secret: string): string {
  return secret.replace(/\s+/g, '').replace(/(.{4})/g, '$1 ').trim()
}

/** The text file of recovery codes the user downloads; `host` names the panel they belong to. */
export function recoveryCodesFile(codes: string[], host: string, email: string, when: Date): string {
  return [
    `Berth recovery codes`,
    `${host} · ${email}`,
    `Generated ${when.toISOString().slice(0, 10)}`,
    '',
    'Each code works once, in place of a code from your authenticator app.',
    'Keep them somewhere safe and private.',
    '',
    ...codes,
    '',
  ].join('\n')
}

/** Seconds until the code on the phone changes, for the "next code" hint (30-second steps). */
export function secondsToNextStep(now: number): number {
  return 30 - (Math.floor(now / 1000) % 30)
}

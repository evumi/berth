// Small helpers around TanStack Form so each field renders the same way.
interface FieldLike {
  state: { meta: { errors: unknown[]; isTouched: boolean } }
  form: { state: { submissionAttempts: number } }
}

/** First error message, shown once the user touched the field or tried to submit. */
export function fieldError(f: FieldLike): string | undefined {
  const { errors, isTouched } = f.state.meta
  if (!isTouched && f.form.state.submissionAttempts === 0) return undefined
  const e = errors.find((x) => x)
  if (!e) return undefined
  return typeof e === 'string' ? e : String((e as { message?: string }).message ?? e)
}

export const RE = {
  serviceName: /^[a-z][a-z0-9-]{0,39}$/,
  repoUrl: /^https:\/\/[^\s/]+\/[^\s]+$/,
  image: /^[a-z0-9][a-z0-9._\-/:@]*$/i,
  hostname: /^(?=.{1,253}$)([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$/i,
  // Lowercase is allowed (imported apps use keys like Ghost's database__client).
  varKey: /^[A-Za-z_][A-Za-z0-9_.-]{0,127}$/,
  email: /^[^\s@]+@[^\s@]+\.[^\s@]+$/,
}

export function validVarKey(k: string) {
  // BERTH_ is reserved in any case.
  return RE.varKey.test(k) && !k.toUpperCase().startsWith('BERTH_')
}

/**
 * For inputs that take a secret for a service (variable values, tokens, keys): browsers and
 * password managers must neither offer the user's own passwords there nor save what is typed.
 */
export const secretInputProps = {
  autoComplete: 'new-password',
  'data-1p-ignore': 'true',
  'data-lpignore': 'true',
  'data-bwignore': 'true',
  'data-form-type': 'other',
} as const

/**
 * For plain-text (visible) fields that hold a secret, such as the variable value editor: the
 * value is shown on purpose, but browsers must not autofill, remember, spell-check or
 * "correct" it, and password managers must keep out.
 */
export const plainSecretTextProps = {
  autoComplete: 'off',
  autoCorrect: 'off',
  autoCapitalize: 'off',
  spellCheck: false,
  translate: 'no',
  'data-1p-ignore': 'true',
  'data-lpignore': 'true',
  'data-bwignore': 'true',
  'data-form-type': 'other',
} as const

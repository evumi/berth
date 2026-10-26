// A container command is an argv list. The UI edits it one argument per input, so an argument
// with spaces (`sh -c "npm run migrate && npm start"`) survives an edit untouched.

/** The argv to send: empty inputs (a freshly added row) are dropped, nothing else changes. */
export function cleanArgs(args: readonly string[]): string[] {
  return args.filter((a) => a !== '')
}

export function sameArgs(a: readonly string[] | undefined, b: readonly string[] | undefined): boolean {
  const x = a ?? []
  const y = b ?? []
  return x.length === y.length && x.every((v, i) => v === y[i])
}

/**
 * The `command` field of a service PATCH: undefined (leave it alone) unless the edited argv
 * differs from the stored one. [] clears it (the image's own command).
 */
export function commandPatch(stored: readonly string[] | undefined, edited: readonly string[]): string[] | undefined {
  const next = cleanArgs(edited)
  return sameArgs(stored, next) ? undefined : next
}

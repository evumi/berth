// A container command is an argv list. The UI edits it one argument per input, so an argument
// with spaces (`sh -c "npm run migrate && npm start"`) survives an edit untouched.

/** The argv to send: empty inputs (a freshly added row) are dropped, nothing else changes. */
export function cleanArgs(args: readonly string[]): string[] {
  return args.filter((a) => a !== '')
}

/** One argument as a POSIX shell word: bare when safe, else single-quoted ('' for empty). */
export function shellQuote(arg: string): string {
  if (/^[A-Za-z0-9_@%+=:,./-]+$/.test(arg)) return arg
  return `'${arg.replace(/'/g, `'\\''`)}'`
}

export type ArgvPart = { text: string; kind: 'program' | 'flag' | 'quoted' | 'arg' | 'space' }

/**
 * The argv as one shell-style line, split into parts for highlighting. The boundaries are known
 * (one part per argument), so this needs no lexer and shows exactly how arguments are split.
 */
export function argvPreview(args: readonly string[]): ArgvPart[] {
  const out: ArgvPart[] = []
  cleanArgs(args).forEach((a, i) => {
    if (i > 0) out.push({ text: ' ', kind: 'space' })
    const q = shellQuote(a)
    out.push({ text: q, kind: i === 0 ? 'program' : q !== a ? 'quoted' : a.startsWith('-') ? 'flag' : 'arg' })
  })
  return out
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

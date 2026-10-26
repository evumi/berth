/** A styled run of one line. `color` is a CSS value (here always a `var(--hl-*)` reference). */
export interface Tok {
  text: string
  color?: string
  italic?: boolean
  bold?: boolean
}

/** Languages the Highlights engine lexes for us. */
export type EngineLang = 'json' | 'yaml' | 'bash'

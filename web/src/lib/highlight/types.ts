/** A styled run of one line. `color` is a CSS value (here always a `var(--hl-*)` reference). */
export interface Tok {
  text: string
  color?: string
  italic?: boolean
  bold?: boolean
}

/**
 * Languages the Highlights engine lexes for us. The WebAssembly module carries all its lexers;
 * these are the ones the panel shows (each checked to tokenize in the browser).
 */
export type EngineLang = 'json' | 'yaml' | 'bash' | 'javascript' | 'go' | 'python'

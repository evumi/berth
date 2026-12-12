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
export type EngineLang = 'json' | 'yaml' | 'bash' | 'javascript' | 'typescript' | 'go' | 'python' | 'sql' | 'toml' | 'html' | 'xml' | 'markdown' | 'css' | 'dockerfile'

/** Explicit fenced-code labels only; unknown or absent labels stay plain. */
export function fencedLanguage(label?: string): EngineLang | 'text' {
  const aliases: Record<string, EngineLang> = {
    json: 'json', jsonc: 'json', yaml: 'yaml', yml: 'yaml',
    bash: 'bash', sh: 'bash', shell: 'bash', shellscript: 'bash', zsh: 'bash', dotenv: 'bash', env: 'bash',
    javascript: 'javascript', js: 'javascript', mjs: 'javascript', cjs: 'javascript',
    typescript: 'typescript', ts: 'typescript', go: 'go', golang: 'go', python: 'python', py: 'python',
    sql: 'sql', toml: 'toml', html: 'html', md: 'markdown', markdown: 'markdown', xml: 'xml', svg: 'xml', css: 'css', dockerfile: 'dockerfile', docker: 'dockerfile',
  }
  const name = label?.toLowerCase() ?? ''
  return Object.hasOwn(aliases, name) ? aliases[name]! : 'text'
}

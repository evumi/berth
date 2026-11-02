import { format } from 'prettier/standalone'
import type { Plugin } from 'prettier'
import type { SourceFile } from './protocol'

import { parserFor } from './format-parser'

async function pluginsFor(parser: string): Promise<Plugin[]> {
  switch (parser) {
    case 'typescript': return (await Promise.all([import('prettier/plugins/typescript'), import('prettier/plugins/estree')])).map(module => module.default)
    case 'babel': case 'json': case 'jsonc': case 'json5': return (await Promise.all([import('prettier/plugins/babel'), import('prettier/plugins/estree')])).map(module => module.default)
    case 'css': case 'scss': case 'less': return [(await import('prettier/plugins/postcss')).default]
    case 'html': return [(await import('prettier/plugins/html')).default]
    case 'markdown': case 'mdx': return [(await import('prettier/plugins/markdown')).default]
    case 'yaml': return [(await import('prettier/plugins/yaml')).default]
    default: return []
  }
}

// Only the format-mode Worker imports this module. Neither source nor results leave the browser.
// Syntax parsers preserve comments and numeric literals that JSON.parse/stringify would lose.
export async function formatScript(source: string, path = 'hook.js'): Promise<string> {
  const parser = parserFor(path, source)
  if (!parser || source.includes('\0')) return source
  return format(source, {
    parser, filepath: path, plugins: await pluginsFor(parser), tabWidth: 2, semi: false,
    singleQuote: true, printWidth: 100, proseWrap: 'preserve', embeddedLanguageFormatting: 'off',
  })
}

export async function formatFiles(files: SourceFile[], onFile?: (file: SourceFile) => void): Promise<SourceFile[]> {
  const result: SourceFile[] = []
  for (const file of files) {
    try { result.push({ ...file, content: await formatScript(file.content, file.path) }) }
    catch { result.push(file) }
    onFile?.(result.at(-1)!)
  }
  return result
}

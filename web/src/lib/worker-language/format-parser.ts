export function parserFor(path: string, source: string): string | undefined {
  if (!source.trim() || source.includes('\0')) return
  const name = path.split('/').at(-1)!.toLowerCase()
  const extension = name.split('.').at(-1)
  if (/\.[cm]?tsx?$/.test(name)) return 'typescript'
  if (/\.[cm]?jsx?$/.test(name)) return 'babel'
  if (/^(?:tsconfig|jsconfig)(?:\..+)?\.json$/.test(name) || extension === 'jsonc' || extension === 'code-workspace') return 'jsonc'
  if (['.prettierrc', '.eslintrc', '.babelrc'].includes(name)) return /^(?:[\[{]|\/[/\*])/.test(source.trimStart()) ? 'json5' : 'yaml'
  return ({ json: 'json', json5: 'json5', css: 'css', scss: 'scss', less: 'less', html: 'html', htm: 'html', md: 'markdown', markdown: 'markdown', mdx: 'mdx', yaml: 'yaml', yml: 'yaml' } as Record<string, string>)[extension ?? '']
}

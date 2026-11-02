// Load the existing TypeScript tooling only when the user asks to format.
export async function formatScript(source: string): Promise<string> {
 const ts = await import('typescript')
 const file = 'hook.js'
 const service = ts.createLanguageService({
  getScriptFileNames: () => [file],
  getScriptVersion: () => '1',
  getScriptSnapshot: name => name === file ? ts.ScriptSnapshot.fromString(source) : undefined,
  getCurrentDirectory: () => '/',
  getCompilationSettings: () => ({ allowJs: true, target: ts.ScriptTarget.ESNext, noLib: true }),
  getDefaultLibFileName: () => '',
  fileExists: name => name === file,
  readFile: name => name === file ? source : undefined,
 })
 try {
  const edits = service.getFormattingEditsForDocument(file, { indentSize: 2, tabSize: 2, convertTabsToSpaces: true, newLineCharacter: '\n', insertSpaceAfterCommaDelimiter: true, insertSpaceAfterKeywordsInControlFlowStatements: true, insertSpaceBeforeAndAfterBinaryOperators: true })
  let result = source
  for (const edit of edits.sort((a, b) => b.span.start - a.span.start)) result = result.slice(0, edit.span.start) + edit.newText + result.slice(edit.span.start + edit.span.length)
  return result
 } finally { service.dispose() }
}

// Imported only by the dedicated Worker and unit tests, never by an editor/main-thread module.
import ts from 'typescript'
import type { LanguageProject, LanguageRequest, LanguageResults } from './protocol'

const sourcePath = (path: string) => `/project/${path}`
const normalize = (path: string) => path.replaceAll('\\', '/').replace(/\/$/, '') || '/'

export class WorkerLanguageService {
  private sources = new Map<string, string>()
  private version = 0
  private configEnabled = false
  private readonly declarations: Map<string, string>
  private readonly directories = new Set<string>()
  private readonly options: ts.CompilerOptions = {
    target: ts.ScriptTarget.ES2023, module: ts.ModuleKind.ESNext, moduleResolution: ts.ModuleResolutionKind.Bundler,
    lib: ['lib.es2023.d.ts', 'lib.dom.d.ts', 'lib.dom.iterable.d.ts'], types: ['bun'], typeRoots: ['/node_modules/@types'],
    strict: true, allowJs: true, checkJs: true, resolveJsonModule: true, allowImportingTsExtensions: true,
    allowSyntheticDefaultImports: true, esModuleInterop: true, skipLibCheck: true, noEmit: true,
    paths: { '@/*': ['/project/*'] },
  }
  private readonly service: ts.LanguageService

  constructor(typeFiles: Record<string, string>) {
    this.declarations = new Map(Object.entries(typeFiles))
    for (const path of this.declarations.keys()) this.addDirectories(path)
    const read = (path: string) => {
      path = normalize(path)
      if (!this.configEnabled && path.startsWith('/node_modules/@evumi/berth-config/')) return undefined
      return this.sources.get(path) ?? this.declarations.get(path)
    }
    const host: ts.LanguageServiceHost = {
      getCompilationSettings: () => this.options,
      getScriptFileNames: () => [...this.sources.keys(), '/platform-env.d.ts'],
      getScriptVersion: (path) => this.sources.has(path) ? String(this.version) : '0',
      getScriptSnapshot: (path) => { const text = read(path); return text === undefined ? undefined : ts.ScriptSnapshot.fromString(text) },
      getProjectVersion: () => String(this.version),
      getCurrentDirectory: () => '/project',
      getDefaultLibFileName: () => '/typescript/lib.es2023.d.ts',
      fileExists: (path) => read(path) !== undefined,
      readFile: read,
      directoryExists: (path) => this.directories.has(normalize(path)),
      getDirectories: (path) => [...this.directories].filter((directory) => directory.slice(0, directory.lastIndexOf('/')) === normalize(path)),
      readDirectory: (path, extensions) => [...this.sources.keys(), ...this.declarations.keys()].filter((file) => file.startsWith(`${normalize(path)}/`) && (!extensions || extensions.some((extension) => file.endsWith(extension)))),
      useCaseSensitiveFileNames: () => true,
    }
    this.service = ts.createLanguageService(host, ts.createDocumentRegistry(true, '/project'))
  }

  private addDirectories(path: string) {
    while (path.includes('/')) { path = path.slice(0, path.lastIndexOf('/')); this.directories.add(path || '/') }
  }

  update(project: LanguageProject) {
    // Replace the project map, including deleted/renamed files, rather than retaining old snapshots.
    this.sources = new Map(project.files.map((file) => [sourcePath(file.path), file.content]))
    this.configEnabled = Object.hasOwn(project.dependencies, '@evumi/berth-config')
    this.directories.clear()
    for (const path of [...this.declarations.keys(), ...this.sources.keys()]) {
      if (!this.configEnabled && path.startsWith('/node_modules/@evumi/berth-config/')) continue
      this.addDirectories(path)
    }
    this.version++
    this.service.cleanupSemanticCache()
  }

  run<K extends keyof LanguageResults>(operation: K, path: string, position: number, name?: string): LanguageResults[K] {
    if (operation === 'declaration') {
      const content = this.sdkDeclaration(path)
      return (content === undefined ? null : { path, content }) as LanguageResults[K]
    }
    const filename = sourcePath(path)
    const content = this.sources.get(filename)
    if (content === undefined) throw new Error('File is no longer in the project')
    position = Math.max(0, Math.min(position, content.length))
    let result: LanguageResults[keyof LanguageResults]
    switch (operation) {
      case 'diagnostics':
        result = [...this.service.getSyntacticDiagnostics(filename), ...this.service.getSemanticDiagnostics(filename)].map((diagnostic) => ({
          from: diagnostic.start ?? 0, to: Math.min(content.length, (diagnostic.start ?? 0) + (diagnostic.length ?? 1)),
          severity: diagnostic.category === ts.DiagnosticCategory.Error ? 'error' as const : 'warning' as const,
          message: `TS${diagnostic.code}: ${ts.flattenDiagnosticMessageText(diagnostic.messageText, '\n')}`,
        }))
        break
      case 'completions': {
        const completions = this.service.getCompletionsAtPosition(filename, position, { includeCompletionsForModuleExports: false, includeCompletionsWithInsertText: true })
        result = completions?.entries.map((entry) => ({
          label: entry.name, type: completionType(entry.kind),
          ...(entry.replacementSpan ? { from: entry.replacementSpan.start, to: entry.replacementSpan.start + entry.replacementSpan.length } : {}),
          insertText: entry.insertText,
        })) ?? []
        break
      }
      case 'hover': {
        const info = this.service.getQuickInfoAtPosition(filename, position)
        const imported = this.importAtPosition(filename, position)
        const definition = this.definitionAtPosition(filename, position)
        const target = imported || definition?.readOnly ? definition : null
        result = target && imported ? { from: imported.getStart() + 1, to: imported.getEnd() - 1, display: target.path.replace(/^\/node_modules\//, ''), documentation: '', target }
          : info ? { from: info.textSpan.start, to: info.textSpan.start + info.textSpan.length, display: ts.displayPartsToString(info.displayParts), displayParts: info.displayParts?.map(({ text, kind }) => ({ text, kind })), documentation: ts.displayPartsToString(info.documentation) + (info.tags?.map((tag) => `\n@${tag.name} ${ts.displayPartsToString(tag.text)}`).join('') ?? ''), ...(target ? { target } : {}) } : null
        break
      }
      case 'definition': {
        result = this.definitionAtPosition(filename, position)
        break
      }
      case 'details': {
        const info = name ? this.service.getCompletionEntryDetails(filename, position, name, undefined, undefined, undefined, undefined) : undefined
        result = info ? { display: ts.displayPartsToString(info.displayParts), displayParts: info.displayParts.map(({ text, kind }) => ({ text, kind })), documentation: ts.displayPartsToString(info.documentation) } : null
        break
      }
      default: throw new Error(`Unknown language operation: ${operation satisfies never}`)
    }
    return result as LanguageResults[K]
  }

  handle(request: LanguageRequest) {
    if (request.project) this.update(request.project)
    return this.run(request.operation, request.path, request.position, request.name)
  }

  private sdkDeclaration(path: string) {
    if (!path.endsWith('.d.ts')) return undefined
    if (path.startsWith('/node_modules/@evumi/berth/') || (this.configEnabled && path.startsWith('/node_modules/@evumi/berth-config/'))) return this.declarations.get(path)
    return undefined
  }

  private definitionAtPosition(filename: string, position: number) {
    const definitions = this.service.getDefinitionAtPosition(filename, position) ?? []
    const source = definitions.find((target) => this.sources.has(target.fileName))
    if (source) return { path: source.fileName.slice('/project/'.length), from: source.textSpan.start, to: source.textSpan.start + source.textSpan.length }
    const declaration = definitions.find((target) => this.sdkDeclaration(target.fileName) !== undefined)
    return declaration ? { path: declaration.fileName, from: declaration.textSpan.start, to: declaration.textSpan.start + declaration.textSpan.length, readOnly: true as const } : null
  }

  private importAtPosition(filename: string, position: number) {
    const source = this.service.getProgram()?.getSourceFile(filename)
    if (!source) return undefined
    let imported: ts.StringLiteralLike | undefined
    const visit = (node: ts.Node) => {
      if (position < node.getStart(source) || position >= node.getEnd()) return
      if (ts.isStringLiteralLike(node)) {
        const parent = node.parent
        if (((ts.isImportDeclaration(parent) || ts.isExportDeclaration(parent)) && parent.moduleSpecifier === node)
          || (ts.isCallExpression(parent) && parent.expression.kind === ts.SyntaxKind.ImportKeyword && parent.arguments[0] === node)) imported = node
      } else ts.forEachChild(node, visit)
    }
    visit(source)
    return imported
  }

  dispose() { this.service.dispose(); this.sources.clear() }
}

function completionType(kind: ts.ScriptElementKind): string {
  if ([ts.ScriptElementKind.memberFunctionElement, ts.ScriptElementKind.functionElement, ts.ScriptElementKind.constructSignatureElement].includes(kind)) return 'function'
  if ([ts.ScriptElementKind.interfaceElement, ts.ScriptElementKind.typeElement, ts.ScriptElementKind.classElement].includes(kind)) return 'type'
  if (kind === ts.ScriptElementKind.keyword) return 'keyword'
  if (kind === ts.ScriptElementKind.memberVariableElement) return 'property'
  return 'variable'
}

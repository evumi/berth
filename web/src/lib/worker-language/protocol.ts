export interface SourceFile { path: string; content: string }
export interface LanguageProject { files: SourceFile[]; dependencies: Record<string, string> }
export interface LanguageDiagnostic { from: number; to: number; severity: 'error' | 'warning' | 'info'; message: string }
export interface LanguageCompletion { label: string; type: string; detail?: string; from?: number; to?: number; insertText?: string }
export interface LanguageDisplayPart { text: string; kind: string }
export interface LanguageHover extends LanguageDetails { from: number; to: number; target?: LanguageDefinition }
export interface LanguageDefinition { path: string; from: number; to: number; readOnly?: true }
export interface LanguageDetails { display: string; displayParts?: LanguageDisplayPart[]; documentation: string }
export interface LanguageDeclaration { path: string; content: string }
export interface LanguageResults {
  diagnostics: LanguageDiagnostic[]
  completions: LanguageCompletion[]
  hover: LanguageHover | null
  definition: LanguageDefinition | null
  details: LanguageDetails | null
  declaration: LanguageDeclaration | null
}
export type LanguageOperation = keyof LanguageResults
export interface LanguageRequest { id: number; revision: number; operation: LanguageOperation; path: string; position: number; name?: string; project?: LanguageProject }
export type LanguageResponse = { id: number; revision: number; result?: LanguageResults[LanguageOperation]; error?: true } | LanguageStartup
export type LanguageStartup = { ready: true } | { failed: true }

// The same Worker entry, started under this name, loads only the local formatter.
export const FORMAT_WORKER = 'berth-format'
export type FormatRequest = { id: number; source: string; path?: string } | { id: number; files: SourceFile[] }
export type FormatResponse = { id: number; formatted: string } | { id: number; files: SourceFile[] } | { id: number; file: SourceFile } | { id: number; error: true }

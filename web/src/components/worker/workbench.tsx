import * as React from 'react'
import { FileCode2, Search } from 'lucide-react'
import { fileLanguage } from '@/lib/worker'
import { cn } from '@/lib/utils'
import { Input } from '../ui/input'
import { PanelSeparator, type useWorkerPanels } from './panels'
import { panelDefaults } from './panel-sizes'
import { WorkerFiles } from './files'
import { useWorkerText } from './text'

export const toolbarButton =
  'w-8 rounded-[6px] p-0 text-xs sm:w-auto sm:px-3 has-[>svg:first-child]:pl-0 sm:has-[>svg:first-child]:pl-2'
export function WorkbenchToolbar({ children, className }: React.PropsWithChildren<{ className?: string }>) {
  return (
    <header
      className={cn('flex h-14 shrink-0 items-center gap-2 border-b border-border-light px-2 sm:px-4', className)}
      data-testid="worker-toolbar"
    >
      {children}
    </header>
  )
}

export type WorkspacePane = 'explorer' | 'code' | 'debug'
type PaneProps = {
  panels: ReturnType<typeof useWorkerPanels>
  pane: WorkspacePane
  onSelect: (pane: WorkspacePane) => void
  title: string
  explorer?: React.ReactNode
  side: React.ReactNode
  sideLabel?: string
  resizeSide?: string
  children: React.ReactNode
}

export function WorkbenchPanes({
  panels,
  pane,
  onSelect,
  title,
  explorer,
  side,
  sideLabel,
  resizeSide,
  children,
}: PaneProps) {
  const w = useWorkerText()
  const { sizes } = panels
  const tabs: WorkspacePane[] = explorer ? ['explorer', 'code', 'debug'] : ['code', 'debug']
  return (
    <>
      <div
        className={cn('h-9 max-sm:h-11 shrink-0 border-b border-border-light', sizes.narrow ? 'flex' : 'hidden')}
        aria-label={title}
      >
        {tabs.map((key) => (
          <button
            type="button"
            key={key}
            aria-pressed={pane === key}
            onClick={() => onSelect(key)}
            className={cn(
              'flex-1 border-b-2 border-transparent text-xs text-description',
              pane === key && 'border-primary text-title',
            )}
          >
            {key === 'debug' ? (sideLabel ?? w.debug) : !explorer && key === 'code' ? w.source : w[key]}
          </button>
        ))}
      </div>
      <div
        ref={panels.container}
        className="grid min-h-0 min-w-0 flex-1 overflow-hidden"
        style={{
          gridTemplateColumns: sizes.narrow
            ? 'minmax(0,1fr)'
            : `${explorer ? `${sizes.explorer}px 7px ` : ''}minmax(0,1fr) 7px ${sizes.debug}px`,
          gridTemplateRows: 'minmax(0,1fr)',
        }}
        data-testid="worker-panes"
      >
        {explorer && (
          <aside
            className={cn(
              'min-h-0 min-w-0 flex-col overflow-auto bg-surface-medium',
              !sizes.narrow || pane === 'explorer' ? 'flex' : 'hidden',
            )}
            aria-label={w.files}
            data-testid="worker-explorer"
          >
            {explorer}
          </aside>
        )}
        {explorer && !sizes.narrow && (
          <PanelSeparator
            label={w.resizeExplorer}
            value={sizes.explorer}
            min={168}
            max={sizes.explorerMax}
            defaultValue={panelDefaults.explorer}
            onChange={(value) => panels.update('explorer', value)}
            onCommit={panels.commit}
          />
        )}
        <section
          className={cn('min-h-0 min-w-0 overflow-auto', !sizes.narrow || pane === 'code' ? 'block' : 'hidden')}
          aria-label={w.code}
          data-testid="worker-editor-pane"
        >
          {children}
        </section>
        {!sizes.narrow && (
          <PanelSeparator
            reverse
            label={resizeSide ?? w.resizeDebug}
            value={sizes.debug}
            min={280}
            max={sizes.debugMax}
            defaultValue={panelDefaults.debug}
            onChange={(value) => panels.update('debug', value)}
            onCommit={panels.commit}
          />
        )}
        <div
          className={cn('min-h-0 min-w-0 overflow-hidden', !sizes.narrow || pane === 'debug' ? 'block' : 'hidden')}
          data-testid="worker-debugger-pane"
        >
          {side}
        </div>
      </div>
    </>
  )
}

type ExplorerProps = React.ComponentProps<typeof WorkerFiles> & {
  action: React.ReactNode
  hint?: React.ReactNode
  onSearch: (search: string) => void
}
export function WorkbenchExplorer({ action, hint, onSearch, ...props }: ExplorerProps) {
  const w = useWorkerText()
  return (
    <>
      <div
        className="flex h-10 max-sm:h-12 shrink-0 items-center justify-between border-b border-border-light px-3 text-xs font-medium text-subtitle"
        data-testid="worker-explorer-heading"
      >
        {w.files}
        {action}
      </div>
      {hint}
      <div className="relative m-2 shrink-0">
        <Search className="pointer-events-none absolute left-2 top-1/2 size-3 -translate-y-1/2 text-description" />
        <Input
          inputSize="sm"
          aria-label={w.search}
          placeholder={w.search}
          value={props.search}
          onChange={(e) => onSearch(e.target.value)}
          className="rounded-[6px] pl-7 text-xs placeholder:text-description max-sm:h-10"
        />
      </div>
      <WorkerFiles {...props} />
    </>
  )
}

type EditorProps = {
  path: string
  dirty: boolean
  cursor: number[]
  actions?: React.ReactNode
  status?: React.ReactNode
  children: React.ReactNode
}

export function WorkbenchEditor({ path, dirty, cursor, actions, status, children }: EditorProps) {
  const w = useWorkerText()
  return (
    <>
      <div
        className="flex h-10 max-sm:h-12 shrink-0 items-center gap-2 border-b border-border-light px-3 text-xs"
        data-testid="worker-editor-heading"
      >
        <FileCode2 className="size-3.5 shrink-0 text-helper" />
        <span className="min-w-0 flex-1 truncate font-mono text-subtitle" title={path}>
          {path || w.noSelection}
        </span>
        {actions}
      </div>
      <div className="min-h-0 min-w-0 flex-1 overflow-hidden" data-testid="worker-editor-content">
        {children}
      </div>
      <div className="flex h-6 shrink-0 items-center gap-3 border-t border-border-light px-3 text-[10px] text-description">
        <span className="mr-auto truncate">{dirty ? w.unsaved : w.saved}</span>
        {status}
        <span className="shrink-0 font-mono">
          {w.line} {cursor[0]}, {w.column} {cursor[1]}
        </span>
        <span className="hidden sm:inline">{languageLabel(path)}</span>
      </div>
    </>
  )
}

function languageLabel(path: string) {
  const lang = fileLanguage(path)
  if (/\.(?:tsx|jsx|svg|csv|tsv)$/i.test(path)) return path.split('.').at(-1)!.toUpperCase()
  return (
    (
      {
        typescript: 'TypeScript',
        javascript: 'JavaScript',
        json: 'JSON',
        css: 'CSS',
        sql: 'SQL',
        html: 'HTML',
        yaml: 'YAML',
        toml: 'TOML',
        bash: 'Shell',
        markdown: 'Markdown',
        xml: 'XML',
      } as Record<string, string>
    )[lang] ?? 'Text'
  )
}

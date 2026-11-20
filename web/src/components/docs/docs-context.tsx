import * as React from 'react'
import { panelLocation, type CommandsFile, type GuidesFile } from '@/lib/docs'

/** The generated data every docs page reads, loaded once by the /docs layout. */
export interface DocsData {
  commands: CommandsFile
  guides: GuidesFile
}

const DataContext = React.createContext<DocsData | null>(null)
export const DocsDataProvider = DataContext.Provider

export function useDocsData(): DocsData {
  const d = React.useContext(DataContext)
  if (!d) throw new Error('useDocsData outside the docs layout')
  return d
}

/**
 * The address the page was served from. Docs content is fetched after mount, so none of it is
 * ever part of a server render and reading the window here cannot cause a hydration mismatch.
 */
export function useDocsLocation(): { host: string; protocol: string; origin: string } {
  return React.useMemo(() => panelLocation(), [])
}

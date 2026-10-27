export type PanelSizes = { explorer: number; debug: number; activity: number }
export const panelDefaults: PanelSizes = { explorer: 232, debug: 360, activity: 220 }
export const PANEL_STORAGE_KEY = 'berth.worker.panels.v1'
export const GUTTER = 7
export const MIN_DESKTOP_WIDTH = 168 + 380 + 280 + GUTTER * 2
export const MIN_EDITOR_HEIGHT = 160
// File heading, cursor status and separator are outside the editor.
export const CENTER_CHROME = 40 + 24 + GUTTER
export const MIN_EXPANDED_HEIGHT = CENTER_CHROME + MIN_EDITOR_HEIGHT + 120
export function clamp(value: number, min: number, max: number) { return Math.max(min, Math.min(max, value)) }
export function readPanelSizes(raw: string | null): PanelSizes {
  try {
    const parsed: unknown = JSON.parse(raw ?? 'null')
    if (!parsed || typeof parsed !== 'object' || !('version' in parsed) || parsed.version !== 1) return { ...panelDefaults }
    const result = { ...panelDefaults }
    for (const [key, min, max] of [['explorer', 168, 420], ['debug', 280, 600], ['activity', 120, 2000]] as const) {
      const value = (parsed as Record<string, unknown>)[key]
      if (typeof value === 'number' && Number.isFinite(value) && value >= min && value <= max) result[key] = value
    }
    return result
  } catch { return { ...panelDefaults } }
}
export function constrainPanels(preferred: PanelSizes, width: number, height: number) {
  const narrow = width < MIN_DESKTOP_WIDTH
  const budget = Math.max(448, width - 380 - GUTTER * 2)
  let explorer = clamp(preferred.explorer, 168, Math.min(420, budget - 280))
  const debug = clamp(preferred.debug, 280, Math.min(600, budget - explorer))
  explorer = Math.min(explorer, budget - debug)
  const activityMax = Math.max(0, Math.min(Math.floor(height * 0.6), height - CENTER_CHROME - MIN_EDITOR_HEIGHT))
  return { narrow, explorer, debug, activity: clamp(preferred.activity, Math.min(120, activityMax), activityMax), activityMax,
    explorerMax: Math.min(420, budget - debug), debugMax: Math.min(600, budget - explorer) }
}

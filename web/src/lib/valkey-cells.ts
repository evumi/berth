// The project Valkey in regional mode (docs/API.md "Project capabilities and KV"): one
// independent cell per region, the home cell first. Pure helpers for the console.
import type { ProjectValkey, ValkeyCell } from './types'

/** `valkey/mode` takes 2 to 4 regions. */
export const MIN_CELL_REGIONS = 2
export const MAX_CELL_REGIONS = 4

export const isRegional = (v: ProjectValkey | undefined): boolean => v?.mode === 'regional'

/** The cells, home first. A panel without cells (or `single`) still has the one Valkey: the home cell. */
export function cellsOf(v: ProjectValkey): ValkeyCell[] {
  const cells = v.cells?.length ? v.cells : undefined
  const home: ValkeyCell = cells?.find((c) => c.home) ?? {
    region: v.home_region ?? '',
    home: true,
    status: v.status,
    error: v.error,
    memory_limit_mb: v.memory_limit_mb,
    used_bytes: v.used_bytes,
    node_id: v.node_id,
    members: v.members,
    member_status: v.member_status,
    updated_at: v.updated_at,
  }
  return [home, ...(cells ?? []).filter((c) => c !== home && !c.home)]
}

export const homeRegion = (v: ProjectValkey): string => cellsOf(v)[0]?.region ?? v.home_region ?? ''

/** Regions of the cells, in the order the API keeps them (home first). */
export const cellRegions = (v: ProjectValkey): string[] => cellsOf(v).map((c) => c.region)

/**
 * The region value a switcher and the `?region=` parameter use: '' is the home cell (which the
 * API also accepts by name), anything else is the cell's region.
 */
export const cellKey = (c: ValkeyCell): string => (c.home ? '' : c.region)

/** The cell a `?region=` value names; an unknown or stale value falls back to the home cell. */
export function selectedCell(v: ProjectValkey, requested: string | undefined): ValkeyCell {
  const cells = cellsOf(v)
  return cells.find((c) => !c.home && c.region === requested) ?? cells[0]!
}

/** The region key to use for a regional project ('' for the home cell, and for a single one). */
export const resolveRegion = (v: ProjectValkey | undefined, requested: string | undefined): string =>
  v && isRegional(v) ? cellKey(selectedCell(v, requested)) : ''

/** `?region=` for a request: nothing for the home cell. */
export const regionQuery = (region: string | undefined): { region: string } | undefined => (region ? { region } : undefined)

/** A cell is still changing; the console keeps polling until none is. */
export function cellsBusy(v: ProjectValkey | undefined): boolean {
  if (!v) return false
  return v.status === 'provisioning' || v.status === 'deleting' || (v.cells ?? []).some((c) => c.status === 'provisioning' || c.status === 'deleting')
}

// ---------- picking regions ----------

/** The home region first (it must be listed), no duplicates, at most the limit. */
export function normalizePick(home: string, picked: readonly string[]): string[] {
  const out = [home]
  for (const r of picked) if (r && !out.includes(r) && out.length < MAX_CELL_REGIONS) out.push(r)
  return out
}

/** Click on a region: adds it at the end, or removes it. The home region cannot be removed. */
export function togglePick(picked: readonly string[], region: string, home: string): string[] {
  const list = normalizePick(home, picked)
  if (region === home) return list
  if (list.includes(region)) return list.filter((r) => r !== region)
  return list.length >= MAX_CELL_REGIONS ? list : [...list, region]
}

/** Moves a region one step up or down the fallback order; the home region stays first. */
export function movePick(picked: readonly string[], region: string, step: -1 | 1, home: string): string[] {
  const list = normalizePick(home, picked)
  const at = list.indexOf(region)
  const to = at + step
  if (at < 1 || to < 1 || to >= list.length) return list
  const next = [...list]
  next[at] = list[to]!
  next[to] = region
  return next
}

export type PickProblem = 'min' | 'max' | 'home_first'

/** Why a list cannot be sent to `valkey/mode`, if it cannot. */
export function pickProblem(picked: readonly string[], home: string): PickProblem | undefined {
  if (picked.length > MAX_CELL_REGIONS) return 'max'
  if (picked.length < MIN_CELL_REGIONS) return 'min'
  if (picked[0] !== home) return 'home_first'
  return undefined
}

/** Regions of `current` that `next` no longer lists. */
export const removedRegions = (current: readonly string[], next: readonly string[]): string[] => current.filter((r) => !next.includes(r))

/** The same list in the same order. */
export const sameList = (a: readonly string[], b: readonly string[]): boolean => a.length === b.length && a.every((r, i) => r === b[i])

/** Dropping a cell deletes its data: the API wants the project name typed. */
export const needsConfirm = (current: readonly string[], next: readonly string[]): boolean => removedRegions(current, next).length > 0

/** The typed name counts only when it is exactly the project's. */
export const confirmMatches = (typed: string, name: string): boolean => name !== '' && typed === name

// ---------- query keys ----------

/** Marks the cell in a query key; the region follows it. */
export const CELL = 'cell'

/**
 * Whether two query keys are the same query for different cells: equal except for the region after
 * the `cell` marker. A region switch keeps showing the previous cell's data only for such a pair, never
 * another queue's or another environment's.
 */
export function sameQueryOtherCell(a: readonly unknown[], b: readonly unknown[]): boolean {
  const i = a.indexOf(CELL)
  if (i < 0 || a.length !== b.length || b.indexOf(CELL) !== i) return false
  return a.every((x, n) => n === i + 1 || x === b[n])
}

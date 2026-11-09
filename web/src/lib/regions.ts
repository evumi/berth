// Deployment regions editor state (API.md "Deployment regions"). [] is Auto; order is preference.
import type { PlacementConflict, PlacementPlan, PlacementRequirement, RegionOption } from './types'

export const MAX_REGIONS = 16

export function sameRegions(a: readonly string[], b: readonly string[]): boolean {
  return a.length === b.length && a.every((r, i) => r === b[i])
}

/** Selecting appends (keeps insertion order, first = preferred); selecting again removes it. */
export function toggleRegion(selected: readonly string[], region: string): string[] {
  if (selected.includes(region)) return selected.filter((r) => r !== region)
  if (selected.length >= MAX_REGIONS) return [...selected]
  return [...selected, region]
}

/**
 * What the picker lists: every region from GET /regions, then saved regions no node carries any
 * more (still valid on the service; they simply have no worker).
 */
export function regionChoices(options: readonly RegionOption[] | undefined, saved: readonly string[], draft: readonly string[] = []): RegionOption[] {
  const out = [...(options ?? [])]
  for (const r of [...saved, ...draft]) if (!out.some((o) => o.region === r)) out.push({ region: r, workers: 0, available: false })
  return out
}

export interface RegionsState {
  /** The list on the server. */
  saved: string[]
  /** What the user is editing; equal to `saved` when nothing changed. */
  draft: string[]
  /** 409 `data_migration_required` of the last save: shown until the selection changes. */
  conflicts?: PlacementConflict[]
  /** The last save succeeded; `requirement` says whether a deployment applies it. */
  savedNow?: { requirement?: PlacementRequirement }
}

export type RegionsAction =
  | { type: 'toggle'; region: string }
  | { type: 'auto' }
  | { type: 'reset' }
  | { type: 'server'; saved: string[] }
  | { type: 'saved'; saved: string[]; requirement?: PlacementRequirement }
  | { type: 'conflicts'; conflicts: PlacementConflict[] }

export function initRegions(saved: readonly string[] | undefined): RegionsState {
  return { saved: [...(saved ?? [])], draft: [...(saved ?? [])] }
}

export function regionsReducer(s: RegionsState, a: RegionsAction): RegionsState {
  switch (a.type) {
    case 'toggle':
      return { saved: s.saved, draft: toggleRegion(s.draft, a.region) }
    case 'auto':
      return { saved: s.saved, draft: [] }
    case 'reset':
      return { saved: s.saved, draft: [...s.saved] }
    case 'server':
      // Someone else saved: follow it unless the user has unsaved changes.
      if (sameRegions(s.saved, a.saved)) return s
      return { ...s, saved: [...a.saved], draft: sameRegions(s.draft, s.saved) ? [...a.saved] : s.draft }
    case 'saved':
      return { saved: [...a.saved], draft: [...a.saved], savedNow: { requirement: a.requirement } }
    case 'conflicts':
      // Nothing was saved: the user's selection stays as it is.
      return { ...s, conflicts: a.conflicts, savedNow: undefined }
  }
}

export const isAuto = (regions: readonly string[]) => regions.length === 0
export const isDirty = (s: RegionsState) => !sameRegions(s.saved, s.draft)

/** Requirements a deployment applies (saving moves nothing). */
export const needsDeploy = (r: PlacementRequirement | undefined) => r === 'redeploy' || r === 'replication'

/** Per-region instance counts of a plan, split by database role when it has members. */
export function distribution(plan: PlacementPlan): { region: string; selected: boolean; instances: number; outside: boolean; roles: Record<string, number> }[] {
  return plan.regions
    .filter((r) => r.selected || r.instances > 0)
    .map((r) => {
      const roles: Record<string, number> = {}
      for (const i of plan.instances) if (i.region === r.region && i.role) roles[i.role] = (roles[i.role] ?? 0) + 1
      return { region: r.region, selected: r.selected, instances: r.instances, outside: plan.mode === 'selected' && !r.selected && r.instances > 0, roles }
    })
}

export const runsOutside = (plan: PlacementPlan) => plan.mode === 'selected' && plan.instances.some((i) => !i.in_selection)

import { describe, expect, it } from 'vitest'
import { distribution, initRegions, isAuto, isDirty, needsDeploy, regionChoices, regionsReducer, runsOutside, toggleRegion, type RegionsAction } from './regions'
import type { PlacementPlan } from './types'

const run = (saved: string[], ...actions: RegionsAction[]) => actions.reduce(regionsReducer, initRegions(saved))

describe('deployment regions editor', () => {
  it('starts on Auto when nothing is saved', () => {
    const s = initRegions([])
    expect(isAuto(s.draft)).toBe(true)
    expect(isDirty(s)).toBe(false)
  })
  it('selecting a region turns Auto off and keeps insertion order (first = preferred)', () => {
    const s = run([], { type: 'toggle', region: 'us-west' }, { type: 'toggle', region: 'hk' }, { type: 'toggle', region: 'sg' })
    expect(isAuto(s.draft)).toBe(false)
    expect(s.draft).toEqual(['us-west', 'hk', 'sg'])
    expect(isDirty(s)).toBe(true)
  })
  it('removing a region keeps the others in order; clearing them all returns to Auto', () => {
    let s = run([], { type: 'toggle', region: 'us-west' }, { type: 'toggle', region: 'hk' }, { type: 'toggle', region: 'us-west' })
    expect(s.draft).toEqual(['hk'])
    s = regionsReducer(s, { type: 'toggle', region: 'hk' })
    expect(isAuto(s.draft)).toBe(true)
    expect(run(['hk', 'sg'], { type: 'auto' }).draft).toEqual([])
  })
  it('a 409 keeps the unsaved selection and shows the conflicts until the selection changes', () => {
    const conflict = { environment_id: 'env_p', environment_name: 'production', kind: 'volume', node_name: 'hk-1', region: 'hk', message: 'volumes are on node hk-1 (region hk)' }
    let s = run(['hk'], { type: 'toggle', region: 'hk' }, { type: 'toggle', region: 'us-west' }, { type: 'conflicts', conflicts: [conflict] })
    expect(s.draft).toEqual(['us-west'])
    expect(s.saved).toEqual(['hk'])
    expect(s.conflicts).toEqual([conflict])
    s = regionsReducer(s, { type: 'toggle', region: 'sg' })
    expect(s.conflicts).toBeUndefined()
    expect(s.draft).toEqual(['us-west', 'sg'])
  })
  it('a successful save adopts the list and remembers whether a deployment applies it', () => {
    const s = run([], { type: 'toggle', region: 'hk' }, { type: 'saved', saved: ['hk'], requirement: 'redeploy' })
    expect(isDirty(s)).toBe(false)
    expect(s.savedNow).toEqual({ requirement: 'redeploy' })
    expect(needsDeploy('redeploy') && needsDeploy('replication')).toBe(true)
    expect(needsDeploy('none') || needsDeploy('data_migration_required')).toBe(false)
  })
  it('follows a list saved elsewhere unless the user has unsaved changes', () => {
    expect(run([], { type: 'server', saved: ['sg'] }).draft).toEqual(['sg'])
    expect(run([], { type: 'toggle', region: 'hk' }, { type: 'server', saved: ['sg'] }).draft).toEqual(['hk'])
  })
  it('caps the list at 16 and lists saved regions no node carries any more', () => {
    const many = Array.from({ length: 16 }, (_, i) => `r${i}`)
    expect(toggleRegion(many, 'extra')).toEqual(many)
    expect(regionChoices([{ region: 'hk', workers: 2, available: true }], ['old'])).toEqual([
      { region: 'hk', workers: 2, available: true },
      { region: 'old', workers: 0, available: false },
    ])
  })
  it('summarises a plan per region, with database roles and instances outside the selection', () => {
    const plan: PlacementPlan = {
      environment_id: 'env', mode: 'selected', deployment_regions: ['hk'], replicas: 2, requirement: 'replication',
      regions: [{ region: 'hk', selected: true, available: true, instances: 1 }, { region: 'sg', selected: false, available: true, instances: 1 }],
      instances: [{ id: 'a', state: 'healthy', node_name: 'hk-1', region: 'hk', in_selection: true, member: 1, role: 'replica' }, { id: 'b', state: 'healthy', node_name: 'sg-1', region: 'sg', in_selection: false, member: 0, role: 'primary' }],
      volume: null, conflicts: [], warnings: [],
    }
    expect(distribution(plan)).toEqual([
      { region: 'hk', selected: true, instances: 1, outside: false, roles: { replica: 1 } },
      { region: 'sg', selected: false, instances: 1, outside: true, roles: { primary: 1 } },
    ])
    expect(runsOutside(plan)).toBe(true)
  })
})

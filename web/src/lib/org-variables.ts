import type { OrgVariable, OrgVariableInput, OrgVariableTarget } from './types'

/** The form state of one org variable. The value is typed here and never cached. */
export interface OrgVariableForm {
  key: string
  value: string
  build_time: boolean
  production: boolean
  previews: boolean
  allProjects: boolean
  project_ids: string[]
  service_ids: string[]
}

export function formOf(v?: OrgVariable): OrgVariableForm {
  const scoped = !!v && (v.project_ids.length > 0 || v.service_ids.length > 0)
  return {
    key: v?.key ?? '',
    value: '',
    build_time: v?.build_time ?? false,
    production: v?.production ?? true,
    previews: v?.previews ?? false,
    allProjects: !scoped,
    project_ids: v?.project_ids ?? [],
    service_ids: v?.service_ids ?? [],
  }
}

/** The request body: a new variable sends its key and value; an edit sends the value only when retyped. */
export function inputOf(f: OrgVariableForm, existing?: OrgVariable): OrgVariableInput {
  const body: OrgVariableInput = {
    build_time: f.build_time,
    production: f.production,
    previews: f.previews,
    project_ids: f.allProjects ? [] : f.project_ids,
    service_ids: f.allProjects ? [] : f.service_ids,
  }
  if (!existing) body.key = f.key
  if (!existing || f.value !== '') body.value = f.value
  return body
}

export function formError(f: OrgVariableForm, existing?: OrgVariable): 'key' | 'value' | 'class' | 'scope' | null {
  if (!existing && !/^[A-Za-z_][A-Za-z0-9_.-]{0,127}$/.test(f.key)) return 'key'
  if (!existing && /^berth_/i.test(f.key)) return 'key'
  if (!existing && f.value === '') return 'value'
  if (!f.production && !f.previews) return 'class'
  if (!f.allProjects && f.project_ids.length === 0 && f.service_ids.length === 0) return 'scope'
  return null
}

/** Targets to redeploy: every live one. Overridden targets are kept too: the closer value, or
 * another variable there, may reference ${{ org.KEY }}, and values are not readable here. */
export function redeployTargets(affected: OrgVariableTarget[]): OrgVariableTarget[] {
  const seen = new Set<string>()
  return affected.filter((a) => {
    const k = `${a.service_id}/${a.environment_id}`
    if (!a.live || seen.has(k)) return false
    seen.add(k)
    return true
  })
}

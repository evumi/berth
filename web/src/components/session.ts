// The signed-in user and their roles. Separate from the console shell so pages outside it can
// ask without loading it.
import { useSuspenseQuery } from '@tanstack/react-query'
import { q } from '@/lib/queries'
import { effectiveProjectRoleFor } from '@/lib/rbac'
import { normalizeRole, type Me, type OrgMembership, type ProjectRole, type Role } from '@/lib/types'

export function useMe(): Me {
  const { data } = useSuspenseQuery(q.me())
  if (!data) throw new Error('not signed in')
  return data
}

export function useOrgMembership(org: string): OrgMembership | undefined {
  const me = useMe()
  return me.orgs.find((m) => m.org.id === org)
}

export function useOrgFeatureFlags(org: string): readonly string[] {
  return useOrgMembership(org)?.feature_flags ?? []
}

export function useHasOrgFeatureFlag(org: string, key: string): boolean {
  return useOrgFeatureFlags(org).includes(key)
}

export function useOrgRole(org: string): Role {
  return normalizeRole(useOrgMembership(org)?.role)
}

export function useEffectiveProjectRole(org: string, project: string): Role | ProjectRole {
  return effectiveProjectRoleFor(useOrgMembership(org), project)
}

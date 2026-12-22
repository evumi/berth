// Read by the git settings route's search validation, which is part of the first load.
export const GIT_SECTIONS = ['github', 'app', 'runners', 'gitlab', 'gitea'] as const
export type GitSection = (typeof GIT_SECTIONS)[number]

export function isGitSection(value: unknown): value is GitSection {
  return typeof value === 'string' && GIT_SECTIONS.some((section) => section === value)
}

export function currentGitSection(search: { section?: unknown }, allowApp: boolean): GitSection {
  if (!isGitSection(search.section)) return 'github'
  if (search.section === 'app' && !allowApp) return 'github'
  return search.section
}

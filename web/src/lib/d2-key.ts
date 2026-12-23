/** The query key of a project's D2 views, for one environment or all of them. */
export const d2Key = (org: string, project: string, env?: string) => (env ? ['d2', org, project, env] : ['d2', org, project])

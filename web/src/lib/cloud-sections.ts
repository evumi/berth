// Read by the settings route's search validation, which is part of the first load.
export const CLOUD_SECTIONS = ['providers', 'pools', 'machines', 'killSwitch'] as const
export type CloudSection = (typeof CLOUD_SECTIONS)[number]

export function isCloudSection(value: unknown): value is CloudSection {
  return typeof value === 'string' && CLOUD_SECTIONS.some((section) => section === value)
}

export function currentCloudSection(search: { section?: unknown }): CloudSection {
  return isCloudSection(search.section) ? search.section : 'providers'
}

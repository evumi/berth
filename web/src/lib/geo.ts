import { request } from './api'
export type GeoRule = { country: string; regions: string[] }
export type GeoSettings = {
  enabled: boolean
  default_node: string
  // Server-owned: the platform picked default_node (the control node) because it was saved
  // empty. The form shows it as "Automatic", so choosing that node is a real, explicit change.
  default_node_auto?: boolean
  rules: GeoRule[]
  // City-level location headers (X-Berth-Client-City, ...): ingress nodes load db-ip City Lite
  // (about 130 MB) in addition to the country database, which keeps deciding the country. Off by
  // default; a PUT without it turns it off.
  city: boolean
}
export type GeoView = {
  settings: GeoSettings
  state: string
  database_version: string
  error?: string
  nodes: {
    node: string
    name: string
    region: string
    state: string
    version: string
    bytes: number
    // The country database release the node serves ("dbip-country-lite-2026-12"); city says City
    // Lite is loaded as well, city_database and city_bytes describe it. Older agents omit them.
    database?: string
    city?: boolean
    city_database?: string
    city_bytes?: number
    error?: string
  }[]
}
export type ServiceGeo = { production: boolean; previews: boolean }
export type ServiceGeoView = { settings: ServiceGeo; platform_state: string }
const path = (org: string, service: string) =>
  `/orgs/${encodeURIComponent(org)}/services/${encodeURIComponent(service)}/geo`
export const normalizePlatform = (view: GeoView): GeoView => ({
  ...view,
  settings: {
    ...view.settings,
    default_node: view.settings.default_node_auto ? '' : view.settings.default_node,
    rules: view.settings.rules ?? [],
    city: view.settings.city ?? false,
  },
})
export const geoAPI = {
  platform: () => request<GeoView>('/platform/geo').then(normalizePlatform),
  putPlatform: (body: GeoSettings) =>
    request<GeoView>('/platform/geo', { method: 'PUT', body }).then(normalizePlatform),
  service: (org: string, service: string) =>
    request<ServiceGeoView>(path(org, service)),
  putService: (org: string, service: string, body: ServiceGeo) =>
    request<ServiceGeoView>(path(org, service), { method: 'PUT', body }),
}

import { request } from './api'
export type GeoRule = { country: string; regions: string[] }
export type GeoSettings = {
  enabled: boolean
  default_node: string
  // Server-owned: the platform picked default_node (the control node) because it was saved
  // empty. The form shows it as "Automatic", so choosing that node is a real, explicit change.
  default_node_auto?: boolean
  rules: GeoRule[]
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

import { request } from './api'
export type GeoRule = { country: string; regions: string[] }
export type GeoSettings = {
  enabled: boolean
  default_node: string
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
const normalizePlatform = (view: GeoView): GeoView => ({
  ...view,
  settings: { ...view.settings, rules: view.settings.rules ?? [] },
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

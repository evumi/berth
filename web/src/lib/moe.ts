import { request } from './api'
export type ScriptKind = 'request' | 'webhook' | 'deploy' | 'notification'
export type ScriptVersion = { id: string; project_id: string; kind: ScriptKind; name: string; source: string; sha256: string; created_at: string }
export type ScriptBinding = { project_id: string; kind: ScriptKind; version_id: string; fail_closed: boolean; revision: number }
export type ScriptSettings = { versions: ScriptVersion[]; bindings: ScriptBinding[] }
export type ScriptWebhook = { id: string; project_id: string; service_id: string; environment_id: string; created_at: string; path: string }
export type MoeSettings = { enabled: boolean; cpu: number; memory_mb: number }
export type MoeView = { settings: MoeSettings; nodes: { node: string; state: string; error?: string; version: string; inspections: number; failures: number; timeouts: number; rss_bytes: number; isolated: boolean }[] }
const root = (org: string, project: string) => project ? `/orgs/${encodeURIComponent(org)}/projects/${encodeURIComponent(project)}/scripts` : `/orgs/${encodeURIComponent(org)}/notifications/scripts`
export const moeAPI = {
 platform: () => request<MoeView>('/platform/moe'),
 putPlatform: (body: MoeSettings) => request<MoeView>('/platform/moe', { method: 'PUT', body }),
 project: (org: string, project: string) => request<ScriptSettings>(root(org, project)),
 create: (org: string, project: string, body: { kind: ScriptKind; name: string; source: string }) => request<ScriptVersion>(root(org, project), { method: 'POST', body }),
 bind: (org: string, project: string, body: ScriptBinding) => request<ScriptSettings>(project ? `${root(org, project)}/bindings/${body.kind}` : `${root(org, project)}/binding`, { method: 'PUT', body }),
 test: (org: string, project: string, body: { kind: ScriptKind; source: string; input: unknown }) => request<{ ok: boolean; output?: unknown; error?: string }>(`${root(org, project)}/test`, { method: 'POST', body }),
 webhooks: (org: string, project: string) => request<{ webhooks: ScriptWebhook[] }>(`${root(org, project)}/webhooks`),
 webhook: (org: string, project: string, body: { service_id: string; environment_id: string; secret: string }) => request<{ path: string }>(`${root(org, project)}/webhooks`, { method: 'POST', body }),
 revokeWebhook: (org: string, project: string, id: string) => request<void>(`${root(org, project)}/webhooks/${encodeURIComponent(id)}`, { method: 'DELETE' }),
}

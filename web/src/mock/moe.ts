import type { MoeSettings, ScriptSettings } from '@/lib/moe'
type Handler = (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>
export function installMoeMock(on: (method: string, path: string, h: Handler) => void) {
 const json = (body: unknown) => new Response(JSON.stringify(body), { headers: { 'Content-Type': 'application/json' } })
 let settings: MoeSettings = { enabled: false, cpu: 1, memory_mb: 128 }
 const projects = new Map<string, ScriptSettings>()
 const project = (m: RegExpMatchArray) => { const key = `${m[1]}/${m[2]}`; let p = projects.get(key); if (!p) { p = { versions: [], bindings: [] }; projects.set(key, p) } return p }
 on('GET', '/platform/moe', () => json({ settings, nodes: [] }))
 on('PUT', '/platform/moe', (_m, b) => { settings = b; return json({ settings, nodes: [] }) })
 on('GET', '/orgs/:org/projects/:project/scripts', m => json(project(m)))
 on('POST', '/orgs/:org/projects/:project/scripts', async (m, b) => {
  const digest = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(b.source))
  const sha256 = Array.from(new Uint8Array(digest)).map(v => v.toString(16).padStart(2, '0')).join('')
  const version = { ...b, id: `jsv_preview_${Date.now()}`, project_id: m[2], sha256, created_at: new Date().toISOString() }
  project(m).versions.unshift(version); return json(version)
 })
 on('PUT', '/orgs/:org/projects/:project/scripts/bindings/:kind', (m, b) => { const p = project(m); p.bindings = p.bindings.filter(v => v.kind !== m[3]); p.bindings.push({ ...b, revision: b.revision + 1 }); return json(p) })
 on('POST', '/orgs/:org/projects/:project/scripts/test', () => json({ ok: false, error: '开发预览不执行 JavaScript；请在连接真实运行时后测试。' }))
 const hooks = new Map<string, { id: string; project_id: string; service_id: string; environment_id: string; created_at: string; path: string }[]>()
 const hookList = (m: RegExpMatchArray) => { const key = `${m[1]}/${m[2]}`; let l = hooks.get(key); if (!l) { l = []; hooks.set(key, l) } return l }
 on('GET', '/orgs/:org/projects/:project/scripts/webhooks', m => json({ webhooks: hookList(m) }))
 on('POST', '/orgs/:org/projects/:project/scripts/webhooks', (m, b) => {
  const id = `jsw_preview_${Date.now()}`, path = `/api/v1/script-webhooks/${m[1]}/${id}`
  hookList(m).unshift({ id, project_id: m[2]!, service_id: b.service_id, environment_id: b.environment_id, created_at: new Date().toISOString(), path })
  return json({ id, path })
 })
 on('DELETE', '/orgs/:org/projects/:project/scripts/webhooks/:webhook', m => { const l = hookList(m); l.splice(l.findIndex(h => h.id === m[3]), 1); return new Response(null, { status: 204 }) })

 const templates = new Map<string, ScriptSettings>()
 const template = (id: string) => { let p = templates.get(id); if (!p) { p = {versions: [], bindings: []}; templates.set(id,p) }; return p }
 on('GET','/orgs/:org/notifications/scripts',m=>json(template(m[1]!)))
 on('POST','/orgs/:org/notifications/scripts',async(m,b)=>{const hash=await crypto.subtle.digest('SHA-256',new TextEncoder().encode(b.source));const v={...b,project_id:'',id:`jsv_template_${Date.now()}`,sha256:Array.from(new Uint8Array(hash)).map(x=>x.toString(16).padStart(2,'0')).join(''),created_at:new Date().toISOString()};template(m[1]!).versions.unshift(v);return json(v)})
 on('PUT','/orgs/:org/notifications/scripts/binding',(m,b)=>{template(m[1]!).bindings=[{...b,revision:b.revision+1}];return json(template(m[1]!))})
 on('POST','/orgs/:org/notifications/scripts/test',()=>json({ok:false,error:'开发预览不执行 JavaScript；请在真实运行时中测试。'}))
}

import type { WAFPlatform, WAFSettings } from '@/lib/waf'
type Handler = (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>
export function installWAFMock(on: (method: string, path: string, h: Handler) => void) {
 const json = (body: unknown) => new Response(JSON.stringify(body), {headers:{'Content-Type':'application/json'}})
 let platform: WAFPlatform = {enabled:false,max_paranoia:2,allow_block_mode:true,fail_mode:'open',inspect_timeout_ms:50,body_limit_kb:128,cpu_limit:1,memory_limit_mb:256,event_retention_days:7,client_ip:{mode:'cloudflare',header:'',trusted_cidrs:[]}}
 const projects = new Map<string,WAFSettings>()
 const settings = (id: string) => {let s=projects.get(id);if(!s){const env={enabled:false,response_headers:false,mode:'log' as const,paranoia:1,fail_mode:'inherit' as const};s={production:{...env},previews:{...env},anomaly_threshold:5,body_limit_kb:128,allow_repo_config:false,exclusions:[]};projects.set(id,s)}return s}
 const platformView = () => ({settings:platform,nodes:[],cloudflare_ranges:{source:'builtin',updated_at:'',cidrs:[]}})
 const projectView = (id:string) => ({settings:settings(id),platform_enabled:platform.enabled,max_paranoia:platform.max_paranoia,allow_block_mode:platform.allow_block_mode,effective:{production:null,previews:null}})
 on('GET','/platform/waf',()=>json(platformView()))
 on('PUT','/platform/waf',(_m,b)=>{platform=b;return json(platformView())})
 on('POST','/platform/waf/reinstall',()=>json({accepted:true}))
 on('GET','/orgs/:org/projects/:project/waf',m=>json(projectView(m[2]!)))
 on('PUT','/orgs/:org/projects/:project/waf',(m,b)=>{const old=settings(m[2]!);for(const key of ['production','previews'] as const){if(!old[key].enabled&&b[key].enabled)b[key].mode='log'}projects.set(m[2]!,b);return json(projectView(m[2]!))})
 on('GET','/orgs/:org/projects/:project/waf/events',()=>json({items:[],next:''}))
 on('GET','/orgs/:org/projects/:project/waf/stats',()=>json({total:0,blocked:0,logged:0}))
}

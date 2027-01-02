import type { PlatformWAFEvent } from '@/lib/waf-logs'
import type { WAFEvent, WAFNode, WAFPlatform, WAFRule, WAFRuleInput, WAFSettings } from '@/lib/waf'
import { ago, nodes } from './fixtures'
import { WAF_LIMITS, WAF_RULE_CODE_MAX, WAF_RULE_CODE_MIN, conditionError, normalizeValue, paramField } from '@/lib/waf-rules'
import { CATALOGUE, presetViews } from './waf-presets'
import { applyDetection, installWAFDetectionMock, mergeDetection } from './waf-detection'
import { browserCheckRecords, mergeAttackMode } from './browser-check'
import { engineStats, installWAFTrafficMock, nodeTimings, reconcileRoutes, seededRoutes } from './waf-traffic'
type Handler = (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>
type Err = (status: number, code: string, message: string, field?: string) => Response
export type WAFMockOptions = { err?: Err; role?: () => string; geoAvailable?: () => boolean; admin?: () => boolean }
export function installWAFMock(on: (method: string, path: string, h: Handler) => void, flag: (name: string, fallback: string) => string = () => 'off', opts: WAFMockOptions = {}) {
 const fail: Err = opts.err ?? ((status, code, message, field) => new Response(JSON.stringify({error:{code,message,field}}), {status, headers:{'Content-Type':'application/json'}}))
 const viewer = () => (opts.role?.() ?? 'owner') === 'viewer'
 const denied = () => fail(403, 'forbidden', 'member role required')
 const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), {status, headers:{'Content-Type':'application/json'}})
 let platform: WAFPlatform = {enabled:false,max_paranoia:2,allow_block_mode:true,fail_mode:'open',inspect_timeout_ms:50,body_limit_kb:128,cpu_limit:1,memory_limit_mb:256,event_retention_days:7,client_ip:{mode:'cloudflare',header:'',trusted_cidrs:[]}}
 const projects = new Map<string,WAFSettings>()
 // ?wafrules=empty → a project with no rules; ?wafrules=warn → an ingress node cannot evaluate them.
 const rulesFlag = flag('wafrules', 'seeded')
 const seededRules = (): WAFRule[] => rulesFlag === 'empty' ? [] : [
  {id:'wfr_a1',code:970001,name:'WordPress probes',enabled:true,action:'block',scope:'all',conditions:[{field:'path',op:'under',values:['/wp-admin','/wp-login.php','/wp-content','/wp-includes','/xmlrpc.php']}],preset:{id:'wordpress-probes',version:1}},
  {id:'wfr_a2',code:970002,name:'Admin allowlist',enabled:true,action:'block',scope:'production',conditions:[{field:'path',op:'under',values:['/admin']},{field:'client_ip',op:'in',values:['203.0.113.0/24','2001:db8:a::/48'],not:true}],preset:{id:'admin-allowlist',version:1}},
  {id:'wfr_a3',code:970003,name:'Block scrapers on the catalogue',enabled:true,action:'log',scope:'all',conditions:[{field:'user_agent',op:'contains',values:['python-requests','scrapy','go-http-client']},{field:'path',op:'prefix',values:['/products']}]},
  {id:'wfr_a4',code:970004,name:'Writes to the public bucket',enabled:false,action:'block',scope:'previews',conditions:[{field:'path',op:'under',values:['/public']},{field:'method',op:'in',values:['POST','PUT','DELETE']}]},
 ]
 const settings = (id: string) => {let s=projects.get(id);if(!s){const env={enabled:false,response_headers:false,mode:'log' as const,paranoia:1,fail_mode:'inherit' as const};const rules=id==='prj_shop'?seededRules():[];s={production:{...env,...(id==='prj_shop'?{detection:mergeDetection(undefined,{mode:'enforce'}),attack_mode:{enabled:false,adaptive:'observe' as const,difficulty:18,ttl_minutes:30}}:{})},previews:{...env},anomaly_threshold:5,body_limit_kb:128,allow_repo_config:false,api_compat:false,exclusions:[],rules,next_rule_code:WAF_RULE_CODE_MIN+rules.length+1,...(id==='prj_shop'?{api_routes:seededRoutes()}:{})};projects.set(id,s)}return s}
 const rules = (id: string) => settings(id).rules ??= []
 const geoAvailable = () => opts.geoAvailable ? opts.geoAvailable() : flag('geo', 'ok') === 'ok'
 // ?waf=live → the plugin is on and the ingress nodes report counters that grow with every poll,
 // so the overview's flow has a rate to show.
 const live = flag('waf', 'off') === 'live'
 if (live) platform = {...platform, enabled: true}
 const counters = new Map(nodes.filter(n => n.ingress).map((n, i) => [n.id, {inspections: 48_210 + i * 9_000, blocked: 1_312 + i * 100, logged: 2_044}]))
 const liveNodes = (): WAFNode[] => nodes.filter(n => n.ingress).map((n, i) => {
  const c = counters.get(n.id)!
  c.inspections += 90 + i * 25 + Math.floor(Math.random() * 30); c.blocked += 3 + Math.floor(Math.random() * 3); c.logged += 1
  return {node: n.id, state: 'running', version: n.version, rss_bytes: 96_468_992, ...c, timeouts: 0, failures: 0, dropped: 0, isolated: true, canceled: 68 + i * 5, timings: nodeTimings(), engine: engineStats()}
 })
 const powStats = () => ({ issued: 142, passed: 128, failed: 6, blocked_non_browser: 384, auto_triggered: 1 })
 const effectiveAttack = (am?: WAFSettings['production']['attack_mode']) => {
  const adaptive = am?.adaptive === 'observe' || am?.adaptive === 'on' ? am.adaptive : undefined
  if (!am || (!am.enabled && !adaptive && !(am.auto_trigger_rps && am.auto_trigger_rps > 0))) return null
  return {
   enabled: !!am.enabled,
   ...(adaptive ? { adaptive } : {}),
   difficulty: am.difficulty || 18,
   ttl_seconds: (am.ttl_minutes || 30) * 60,
   ...(am.auto_trigger_rps ? { auto_trigger_rps: am.auto_trigger_rps } : {}),
   ...(am.bypass_paths?.length ? { bypass_paths: am.bypass_paths } : {}),
  }
 }
 const adaptiveWarning = (s:WAFSettings) => { const where=(['production','previews'] as const).filter(k=>{const am=s[k].attack_mode;return !am?.enabled&&am?.adaptive==='on'&&s[k].detection?.mode==='off'}); return where.length?{adaptive_warning:`Attack detection is off for ${where.join(' and ')}, so the browser check there asks no visitor by what they do.`}:{} }
 const platformView = () => ({settings:platform,nodes:live ? liveNodes() : [],cloudflare_ranges:{source:'builtin',updated_at:'',cidrs:[]},pow_stats:powStats()})
 const projectView = (id:string) => {
  const s = settings(id)
  for (const key of ['production','previews'] as const) s[key] = {...s[key], detection: mergeDetection(s[key].detection, undefined)}
  const prodAM = effectiveAttack(s.production.attack_mode)
  const prevAM = effectiveAttack(s.previews.attack_mode)
  return {
   settings: s,
   ...adaptiveWarning(s),
   platform_enabled: platform.enabled,
   max_paranoia: platform.max_paranoia,
   allow_block_mode: platform.allow_block_mode,
   effective: {production:null,previews:null},
   effective_attack_mode: {production:prodAM,previews:prevAM},
   geo_available: geoAvailable(),
   ...(flag('routes','ok')==='warn'?{api_routes_warning:'API routes and exact exclusion paths are not applied on ingress nodes whose agent is too old: edge-fra-1. Upgrade the agent.'}:{}),
   ...(flag('detect','ok')==='warn'?{detection_warning:'Ingress node edge-fra-1 has not received the detection settings yet.'}:{}),
   rule_updates: ruleUpdates(id),
   ...(rulesFlag==='warn'&&rules(id).some(r=>r.enabled)?{rules_warning:'Ingress node edge-fra-1 runs an agent that cannot evaluate custom rules yet; they do not apply there until it is updated.'}:{}),
   ...(flag('pow','ok')==='warn'&&(prodAM||prevAM)?{pow_warning:'Ingress node edge-fra-1 runs an older agent that does not support Edge PoW Attack Mode yet.'}:{}),
  }
 }
 // Rule id → the catalogue version when it is newer than the one the rule was copied from.
 const ruleUpdates = (id:string) => Object.fromEntries(rules(id).flatMap(r=>{const p=CATALOGUE.find(x=>x.id===r.preset?.id);return p&&r.preset&&p.version>r.preset.version?[[r.id,p.version]]:[]}))
 const invalid = (message:string,field?:string) => fail(422,'invalid_argument',message,field)
 let seq = 0
 const newRule = (id:string, input:WAFRuleInput, preset?:WAFRule['preset']):WAFRule|Response => {
  const s=settings(id), list=rules(id)
  if(list.length>=WAF_LIMITS.rules) return fail(409,'conflict','a project can have at most 50 rules')
  const code=s.next_rule_code ?? WAF_RULE_CODE_MIN
  if(code>WAF_RULE_CODE_MAX) return fail(409,'conflict','no rule codes left')
  s.next_rule_code=code+1
  const r:WAFRule={id:`wfr_${(++seq).toString(36)}${Math.random().toString(36).slice(2,8)}`,code,name:input.name.trim(),enabled:input.enabled??true,action:input.action,scope:input.scope??'all',conditions:input.conditions,...(input.rate?{rate:input.rate}:{}),...(preset?{preset}:{})}
  list.push(r)
  return r
 }
 const checkInput = (input:Partial<WAFRuleInput>, partial:boolean):Response|null => {
  if(!partial||input.name!==undefined){const n=(input.name??'').trim();if(!n||new TextEncoder().encode(input.name!).length>WAF_LIMITS.nameBytes)return invalid('rule name is required (at most 100 bytes)','name')}
  if(!partial||input.action!==undefined){if(input.action!=='log'&&input.action!=='block')return invalid('action must be log or block','action')}
  if(input.scope!==undefined&&!['all','production','previews'].includes(input.scope))return invalid('scope must be all, production or previews','scope')
  if(!partial||input.conditions!==undefined){
   const cs=input.conditions??[]
   if(cs.length<1||cs.length>WAF_LIMITS.conditions)return invalid('a rule needs 1 to 10 conditions','conditions')
   for(const c of cs){const e=conditionError({...c,values:(c.values??[]).map(v=>normalizeValue(c.field,v))});if(e)return invalid(`condition is not valid (${e})`,'conditions')}
  }
  if(input.rate)return fail(501,'not_implemented','rate limiting is not available yet','rate')
  return null
 }

 // Events of a project that has rules show their codes next to CRS matches.
 const events = (id:string):WAFEvent[] => id!=='prj_shop'||rulesFlag==='empty' ? [] : [
  {environment_id:'env_shop_prod',service_id:'svc_web',id:'wev_1',at:ago(3),request_id:'req_8f2c1a90',host:'shop.harbor.example',method:'GET',client_ip:'198.51.100.23',action:'block',matches:[{rule_id:970001}],kind:'rule',source:'cloudflare',peer_ip:'192.0.2.10',route:'/wp-login.php'},
  {environment_id:'env_shop_prod',service_id:'svc_api',id:'wev_2',at:ago(41),request_id:'req_3b7d0e44',host:'api.harbor.example',method:'POST',client_ip:'192.0.2.77',action:'block',matches:[{rule_id:942100},{rule_id:949110}],kind:'attack',source:'gateway',peer_ip:'192.0.2.14',route:'/api/search',content_type:'application/json',client_request_id:'cli-7f3a9c',trace_id:'4bf92f3577b34da6a3ce929d0e0e4736'},
  {environment_id:'env_shop_prod',service_id:'svc_web',id:'wev_3',at:ago(95),request_id:'req_91ac5d02',host:'shop.harbor.example',method:'GET',client_ip:'203.0.113.9',action:'log',matches:[{rule_id:970003}],kind:'rule',source:'direct',peer_ip:'203.0.113.9',route:'/products'},
  {environment_id:'env_shop_prod',service_id:'svc_api',id:'wev_0',at:ago(120),request_id:'req_5e19aa73',host:'api.harbor.example',method:'POST',client_ip:'198.51.100.61',action:'log',matches:[{rule_id:999911}],kind:'attack',source:'forwarded',peer_ip:'192.0.2.14',route:'/api/users/:id'},
  {environment_id:'env_shop_prod',service_id:'svc_web',id:'wev_p1',at:ago(150),request_id:'req_a07c2b19',host:'shop.harbor.example',method:'POST',client_ip:'2a06:98c0:3600::103',action:'log',matches:[{rule_id:920420}],count:30,kind:'protocol',source:'shared',peer_ip:'192.0.2.21',route:'/api/track',content_type:'text/plain'},
  {environment_id:'env_shop_prod',service_id:'svc_api',id:'wev_p2',at:ago(180),request_id:'req_c4d81f60',host:'api.harbor.example',method:'PUT',client_ip:'198.51.100.90',action:'block',matches:[{rule_id:911100}],count:4,kind:'protocol',source:'proxy',peer_ip:'198.51.100.90',route:'/api/carts/:id/items',content_type:'application/json'},
  {environment_id:'env_shop_prod',service_id:'svc_web',id:'wev_p3',at:ago(200),request_id:'req_d0a5e772',host:'shop.harbor.example',method:'PROPFIND',client_ip:'203.0.113.66',action:'block',matches:[{rule_id:911100}],kind:'protocol',source:'direct',peer_ip:'203.0.113.66',route:'/dav'},
 ]
 // Platform logs: events of two organizations, newest first, one every few minutes, so the
 // default page (50) has an older page. IDs sort like the server's: time first.
 const platformEvents = ():PlatformWAFEvent[] => {
  const places = [
   {org_id:'org_harbor',org_name:'港湾科技',project_id:'prj_shop',project_name:'在线商城',service_id:'svc_web',service_name:'web',environment_id:'env_shop_prod',environment_name:'production',host:'shop.harbor.example'},
   {org_id:'org_harbor',org_name:'港湾科技',project_id:'prj_shop',project_name:'在线商城',service_id:'svc_api',service_name:'api',environment_id:'env_shop_prod',environment_name:'production',host:'api.harbor.example'},
   {org_id:'org_side',org_name:'Side Projects',project_id:'prj_notes',project_name:'Notes',service_id:'svc_notes',service_name:'notes-app',environment_id:'env_notes_prod',environment_name:'production',host:'notes.side.example'},
  ]
  const ips = ['198.51.100.23','192.0.2.77','203.0.113.9','2001:db8::7a']
  const rules = [[970001],[942100,949110],[970003],[913100],[920350,949110],[999915]]
  return Array.from({length:70},(_,i)=>{
   const at=ago(3+i*7+(i%3)), place=places[[0,1,0,2,1,0,2][i%7]!]!
   return {...place,id:`${String(Date.parse(at)*1_000_000).padStart(20,'0')}-wev_${i}`,at,request_id:`req_${(0x8f2c1a90+i*7919).toString(16)}`,method:['GET','POST','GET','PUT'][i%4]!,client_ip:ips[i%4]!,action:i%3===1?'log':'block',matches:(rules[i%6]!).map(rule_id=>({rule_id})),kind:i%6===0||i%6===2?'rule' as const:i%6===4?'protocol' as const:'attack' as const,source:i%5===0?'shared':'direct',...(i%6===0?{count:2+i%9}:{})}
  })
 }
 on('GET','/platform/waf/events',(_m,_b,url)=>{
  if(opts.admin&&!opts.admin())return fail(403,'forbidden','Platform admin required')
  const q=url.searchParams, limit=Number(q.get('limit')||50), before=q.get('before')||''
  if(!Number.isInteger(limit)||limit<1||limit>200)return invalid('limit must be 1–200','limit')
  const action=q.get('action')||'', org=q.get('org')||'', req=q.get('request_id')||''
  const all=platformEvents().filter(e=>(!action||e.action===action)&&(!org||e.org_id===org)&&(!req||e.request_id===req)&&(!before||e.id<before)).sort((a,b)=>a.id<b.id?1:-1)
  const items=all.slice(0,limit)
  return json({items,next:all.length>limit?items[limit-1]!.id:''})
 })
 on('GET','/platform/waf',()=>json(platformView()))
 on('PUT','/platform/waf',(_m,b)=>{platform=b;return json(platformView())})
 on('POST','/platform/waf/reinstall',()=>json({accepted:true}))
 on('GET','/orgs/:org/projects/:project/waf',m=>json(projectView(m[2]!)))
 on('PUT','/orgs/:org/projects/:project/waf',(m,b)=>{
  if(viewer())return denied()
  const id=m[2]!, old=settings(id), next:WAFSettings={...old,...b,production:{...old.production,...b.production},previews:{...old.previews,...b.previews}}
  for(const key of ['production','previews'] as const){if(!old[key].enabled&&next[key].enabled)next[key].mode='log'}
  if('rules' in b){
   const keep=new Map(rules(id).map(r=>[r.id,r]));const out:WAFRule[]=[];let code=old.next_rule_code??WAF_RULE_CODE_MIN
   for(const r of b.rules as WAFRule[]){const k=keep.get(r.id);if(k)out.push({...r,id:k.id,code:k.code,preset:k.preset});else out.push({...r,id:`wfr_${(++seq).toString(36)}`,code:code++,preset:undefined})}
   next.rules=out;next.next_rule_code=code
  }else{next.rules=old.rules;next.next_rule_code=old.next_rule_code}
  if('api_routes' in b){const out=reconcileRoutes(old.api_routes??[],b.api_routes??[]);if(typeof out==='string')return invalid(out,'settings');next.api_routes=out}
  const refused=applyDetection(old,b,next,opts.role?.()??'owner',fail);if(refused)return refused
  const badCheck=mergeAttackMode(old,b,next,fail);if(badCheck)return badCheck
  projects.set(id,next);return json(projectView(id))})
 // ?checks=empty | new (3 days of records) | high (over 1% would be checked)
 on('GET','/orgs/:org/projects/:project/waf/browser-check',(m,_b,url)=>browserCheckRecords(settings(m[2]!),url,flag('checks','seeded'),fail))
 on('GET','/orgs/:org/projects/:project/waf/presets',()=>json({items:presetViews()}))
 on('POST','/orgs/:org/projects/:project/waf/presets/:preset/apply',(m,b)=>{
  if(viewer())return denied()
  const id=m[2]!, entry=CATALOGUE.find(p=>p.id===m[3])
  if(!entry)return fail(404,'not_found','preset not found')
  const view=presetViews().find(p=>p.id===entry.id)!
  if(!view.available)return fail(501,'not_implemented',view.unavailable_reason??'not available yet')
  if(b?.action!==undefined&&b.action!=='log'&&b.action!=='block')return invalid('preset action','action')
  const params:Record<string,string[]>=b?.params??{}
  for(const k of Object.keys(params))if(!entry.params.some(d=>d.name===k))return invalid(`preset parameter ${k}`,'params')
  const values:Record<string,string[]>={}
  for(const d of entry.params){
   const given=(params[d.name]??[]).map((v:string)=>normalizeValue(paramField(d),v.trim())).filter(Boolean)
   const vs=given.length?given:d.default??[]
   if(d.required&&vs.length===0)return invalid(`preset parameter ${d.name} is required`,'params')
   for(const v of vs){if(conditionError({field:paramField(d),op:paramField(d)==='path'?'under':'in',values:[v]}))return invalid(`preset parameter ${d.name}`,'params')}
   values[d.name]=[...new Set(vs)]
  }
  if(entry.kind==='setting'){const s=settings(id);s.api_compat=true;return json({rules:[]},201)}
  const built=entry.build!(values), list=rules(id)
  if(list.length+built.length>WAF_LIMITS.rules)return fail(409,'conflict','a project can have at most 50 rules')
  const created:WAFRule[]=[]
  for(const r of built){const out=newRule(id,{name:r.name,action:b?.action??entry.action??'block',conditions:r.conditions,rate:r.rate},{id:entry.id,version:entry.version});if(out instanceof Response)return out;created.push(out)}
  return json({rules:created},201)})
 on('POST','/orgs/:org/projects/:project/waf/rules',(m,b)=>{
  if(viewer())return denied()
  const bad=checkInput(b??{},false);if(bad)return bad
  const out=newRule(m[2]!,{...b,conditions:b.conditions.map((c:any)=>({...c,values:c.values?.map((v:string)=>normalizeValue(c.field,v.trim()))}))});return out instanceof Response?out:json(out,201)})
 on('PATCH','/orgs/:org/projects/:project/waf/rules/:rule',(m,b)=>{
  if(viewer())return denied()
  const r=rules(m[2]!).find(x=>x.id===m[3]);if(!r)return fail(404,'not_found','rule not found')
  const allowed=['name','enabled','action','scope','conditions','rate'];const stray=Object.keys(b??{}).find(k=>!allowed.includes(k));if(stray)return invalid(`unknown field ${stray}`,stray)
  const bad=checkInput(b??{},true);if(bad)return bad
  for(const k of Object.keys(b)){if(k==='rate'){if(b.rate===null)delete r.rate}else (r as any)[k]=k==='name'?String(b[k]).trim():b[k]}
  return json(r)})
 on('DELETE','/orgs/:org/projects/:project/waf/rules/:rule',(m)=>{
  if(viewer())return denied()
  const list=rules(m[2]!),i=list.findIndex(x=>x.id===m[3]);if(i<0)return fail(404,'not_found','rule not found')
  list.splice(i,1);return new Response(null,{status:204})})
 on('GET','/orgs/:org/projects/:project/waf/events',m=>json({items:events(m[2]!),next:''}))
 on('GET','/orgs/:org/projects/:project/waf/stats',m=>{const e=events(m[2]!);return json({total:e.length,blocked:e.filter(x=>x.action==='block').length,logged:e.filter(x=>x.action==='log').length,blocked_requests:e.filter(x=>x.action==='block').reduce((n,x)=>n+(x.count??1),0),logged_requests:e.filter(x=>x.action==='log').reduce((n,x)=>n+(x.count??1),0)})})
 installWAFTrafficMock(on, { fail, json, role: () => opts.role?.() ?? 'owner', flag, settings, events })
 installWAFDetectionMock(on, { fail, json, role: () => opts.role?.() ?? 'owner', flag, admin: () => opts.admin?.() ?? true })
}

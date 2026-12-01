import type { AccountPolicy, Invitation, MailSettings } from '@/lib/types'
import * as F from './fixtures'
import type { TwoFactorMock } from './two-factor'

type Handler = (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>
export function installAccountsMock(on: (method:string, path:string, handler:Handler)=>void, admin:boolean, tf?: TwoFactorMock) {
  const json = (status:number,body:unknown) => new Response(body === undefined ? null : JSON.stringify(body),{status,headers:{'Content-Type':'application/json'}})
  const forbidden = () => json(403,{error:{code:'forbidden',message:'platform admin only'}})
  let policy: AccountPolicy = {allow_registration:false}
  let mail: MailSettings = {enabled:false,provider:'resend',from:'',reply_to:'',key_set:false}
  const invites: Invitation[] = []
  const result = (i:Invitation,send:boolean) => ({invitation:i,url:`/invite#org=${i.org_id}&token=${crypto.randomUUID()}`,expires_at:i.expires_at,delivery:send ? 'sent' : 'not_requested'})
  on('GET','/auth/registration',() => json(200,policy))
  on('GET','/platform/accounts',() => admin ? json(200,policy) : forbidden())
  on('PATCH','/platform/accounts',(_m,b) => {if(!admin)return forbidden();policy={allow_registration:!!b.allow_registration};return json(200,policy)})
  on('GET','/platform/mail',() => admin ? json(200,mail) : forbidden())
  on('PUT','/platform/mail',(_m,b) => {
    if(!admin)return forbidden()
    const provider = b.provider === 'smtp' ? 'smtp' : 'resend'
    const smtp = provider === 'smtp' && b.smtp ? {
      host: b.smtp.host ?? '',
      port: Number(b.smtp.port) || 587,
      tls_mode: b.smtp.tls_mode ?? 'starttls',
      username: b.smtp.username ?? '',
      password_set: b.smtp.password === undefined ? !!mail.smtp?.password_set : !!b.smtp.password,
      helo_host: b.smtp.helo_host ?? '',
    } : mail.smtp
    mail = { enabled: !!b.enabled, provider, from: b.from ?? '', reply_to: b.reply_to ?? '', key_set: b.api_key === undefined ? mail.key_set : !!b.api_key, smtp }
    return json(200,mail)
  })
  on('POST','/platform/mail/test',() => admin ? json(204,undefined) : forbidden())
  on('GET','/platform/accounts/users',(_m,_b,url) => {if(!admin)return forbidden();const q=(url.searchParams.get('search')??'').toLowerCase();const rows=tf ? tf.listUsers(F.users) : F.users;return json(200,{items:rows.filter((u)=>`${u.name} ${u.email}`.toLowerCase().includes(q)),has_more:false})})
  on('POST','/platform/accounts/users/:user/reset-password',(_m,b) => admin ? json(201,{url:`/reset-password#token=${crypto.randomUUID()}`,expires_at:new Date(Date.now()+3600000).toISOString(),delivery:b.send_email?'sent':'not_requested'}) : forbidden())
  on('GET','/orgs/:org/invitations',(m) => json(200,{items:invites.filter(i=>i.org_id===m[1]),email_enabled:mail.enabled}))
  on('POST','/orgs/:org/invitations',(m,b) => {
    const i:Invitation={id:`inv_${crypto.randomUUID()}`,org_id:m[1]!,email:b.email,role:b.role,status:'pending',created_at:new Date().toISOString(),expires_at:new Date(Date.now()+7*86400000).toISOString()}
    invites.push(i);return json(201,result(i,b.send_email))
  })
  on('POST','/orgs/:org/invitations/:invite/renew',(m,b) => {const i=invites.find(i=>i.org_id===m[1]&&i.id===m[2]);return i ? json(201,result(i,b.send_email)) : json(404,{error:{code:'not_found',message:'invitation not found'}})})
  on('DELETE','/orgs/:org/invitations/:invite',(m) => {const i=invites.findIndex(i=>i.org_id===m[1]&&i.id===m[2]);if(i>=0)invites.splice(i,1);return json(204,undefined)})
}

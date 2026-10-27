import * as React from 'react'
import { useMutation, useQueryClient, useSuspenseQuery } from '@tanstack/react-query'
import { ShieldCheck } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { useT } from '@/i18n'
import { toastError } from '@/components/shell'
import { SEC_BODY, SEC_HEAD } from '@/components/project-settings'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardHeader } from '@/components/ui/card'
import { Field, Input, NativeSelect, Textarea } from '@/components/ui/input'
import { Callout, toast } from '@/components/ui/feedback'
import type { DNSProvider } from '@/lib/types'

export function HTTPSSettings({org,project,canWrite,section='all'}:{org:string;project:string;canWrite:boolean;section?:'all'|'preview'|'providers'|'certificates'}){
  const t=useT(), h=t.projectHTTPS, qc=useQueryClient()
  const platform = !org && !project
  const show = (part: 'preview'|'providers'|'certificates') => section === 'all' || section === part
  const {data}=useSuspenseQuery(q.projectHTTPS(org,project))
  const [editing,setEditing]=React.useState<DNSProvider|null|undefined>(undefined)
  const [provider,setProvider]=React.useState(''),[names,setNames]=React.useState('')
  const refresh=()=>qc.invalidateQueries({queryKey:qk.projectHTTPS(org,project)})
  const test=useMutation({mutationFn:(id:string)=>api.testDNSProvider(org,project,id),onSuccess:()=>toast(h.testOK),onError:(e)=>toastError(t,e)})
  const submit=useMutation({mutationFn:()=>api.requestCertificates(org,project,provider,names.split(/\r?\n/).map(s=>s.trim()).filter(Boolean)),onSuccess:()=>{setNames('');void refresh();toast(h.requested)},onError:(e)=>toastError(t,e)})
  const retry=useMutation({mutationFn:(id:string)=>api.retryProjectCertificate(org,project,id),onSuccess:()=>{void refresh()},onError:(e)=>toastError(t,e)})
  const setDefault=useMutation({mutationFn:(id:string)=>api.setPlatformDNSProvider(id),onSuccess:()=>{void refresh()},onError:(e)=>toastError(t,e)})
  const date=(s?:string)=>s&&!s.startsWith('0001')?new Date(s).toLocaleString():'—'
  return <>
    <p className="text-base text-description">{(platform?h.platformDescription:h.description)}</p>
    {platform&&show('preview')&&<Card><CardHeader className={SEC_HEAD} title={h.platformTitle}/><CardBody className={`${SEC_BODY} flex flex-col gap-4`}>
      <p className="text-sm text-description">{h.platformHint}</p>
      <p className="break-all text-sm">{h.baseDomain}: {data.base_domain||'—'}</p>
      <Field htmlFor="https-default-provider" label={h.defaultProvider}><NativeSelect id="https-default-provider" value={data.default_provider_id??''} disabled={setDefault.isPending||!data.base_domain} onChange={e=>setDefault.mutate(e.target.value)}><option value="">{h.noDefault}</option>{data.providers.map(p=><option key={p.id} value={p.id}>{p.name}</option>)}</NativeSelect></Field>
    </CardBody></Card>}
    {!canWrite&&<Callout>{h.owner}</Callout>}
    {show('providers')&&<Card><CardHeader className={SEC_HEAD} title={h.providers} icon={<ShieldCheck/>}/><CardBody className={`${SEC_BODY} flex flex-col gap-4`}>
      <p className="text-sm text-description">{h.providerHint}</p>
      {data.providers.map(p=><div key={p.id} className="flex flex-wrap items-center justify-between gap-3 border-b border-border-light pb-3">
        <div className="min-w-0"><p className="break-words font-medium">{p.name}</p><p className="text-sm text-description">{providerName(p.kind)} · {h.configured}</p></div>
        {canWrite&&<div className="flex gap-2"><Button size="sm" loading={test.isPending&&test.variables===p.id} disabled={test.isPending} onClick={()=>test.mutate(p.id)}>{h.test}</Button><Button size="sm" onClick={()=>setEditing(p)}>{h.edit}</Button></div>}
      </div>)}
      {canWrite&&editing===undefined&&<Button className="self-start" onClick={()=>setEditing(null)}>{h.addProvider}</Button>}
      {canWrite&&editing!==undefined&&<ProviderForm key={editing?.id??'new'} org={org} project={project} provider={editing} onClose={()=>setEditing(undefined)} onSaved={()=>{setEditing(undefined);void refresh()}}/>}
    </CardBody></Card>}
    {canWrite&&show('certificates')&&<Card><CardHeader className={SEC_HEAD} title={h.batch}/><CardBody className={SEC_BODY}>
      <form className="flex flex-col gap-4" onSubmit={e=>{e.preventDefault();submit.mutate()}}>
        <Field htmlFor="https-provider" label={h.provider}><NativeSelect id="https-provider" value={provider} onChange={e=>setProvider(e.target.value)} required><option value="">{h.choose}</option>{data.providers.map(p=><option key={p.id} value={p.id}>{p.name}</option>)}</NativeSelect></Field>
        <Field htmlFor="https-names" label={h.names} hint={h.namesHint}><Textarea id="https-names" value={names} onChange={e=>setNames(e.target.value)} placeholder={platform?`*.org.${data.base_domain||'preview.example.com'}`:'*.app.example.com\napp.example.com'} required maxLength={5100} rows={3}/></Field>
        <p className="text-sm text-description">{h.deadline}</p>
        <Button type="submit" variant="primary" className="self-start" disabled={!provider||!names.trim()} loading={submit.isPending}>{h.submit}</Button>
      </form>
    </CardBody></Card>}
    {show('certificates')&&<Card><CardHeader className={SEC_HEAD} title={h.list}/><CardBody className={`${SEC_BODY} flex flex-col gap-4`}>
      <p className="text-sm text-description">{h.auto}</p>
      {data.certificates.length===0&&<p className="text-description">{h.empty}</p>}
      {data.certificates.map(c=><div key={c.id} className="flex flex-col gap-2 border-b border-border-light pb-4 last:border-b-0">
        <div className="flex flex-wrap items-center justify-between gap-2"><span className="break-all font-medium">{c.name}</span><span role="status" className={c.status==='failed'?'text-danger-fg':'text-description'}>{t.certStatus[c.status]}</span></div>
        <p className="text-sm text-description">{data.providers.find(p=>p.id===c.provider_id)?.name} · {h.attempts}: {c.attempts}</p>
        {c.error&&<Callout>{c.error}</Callout>}
        {c.not_after&&<p className="text-sm text-description">{h.expires}: {date(c.not_after)} · {h.renew}: {date(c.renew_after)}</p>}
        {c.status==='failed'&&<><p className="text-sm text-description">{h.retryAt}: {date(c.retry_at)}</p>{c.not_after&&new Date(c.not_after)>new Date()&&<p className="text-sm">{h.valid}</p>}{canWrite&&<Button size="sm" className="self-start" loading={retry.isPending&&retry.variables===c.id} disabled={retry.isPending} onClick={()=>retry.mutate(c.id)}>{h.retry}</Button>}</>}
      </div>)}
    </CardBody></Card>}
  </>
}
function providerName(kind: DNSProvider['kind']) { return {cloudflare:'Cloudflare',alidns:'Aliyun DNS',tencentcloud:'Tencent Cloud DNSPod'}[kind] }
function ProviderForm({org,project,provider,onClose,onSaved}:{org:string;project:string;provider:DNSProvider|null;onClose:()=>void;onSaved:()=>void}){
 const t=useT(),h=t.projectHTTPS
 const [name,setName]=React.useState(provider?.name??''),[token,setToken]=React.useState('')
 const [kind,setKind]=React.useState<DNSProvider['kind']>(provider?.kind??'cloudflare'),[keyID,setKeyID]=React.useState(''),[keySecret,setKeySecret]=React.useState('')
 const clearSecrets=()=>{setToken('');setKeyID('');setKeySecret('')}
 const [saving,setSaving]=React.useState(false)
 const save=async()=>{if(saving)return;setSaving(true);try{await api.saveDNSProvider(org,project,{id:provider?.id,name,kind,...(kind==='cloudflare'?{token}:{key_id:keyID,key_secret:keySecret})});clearSecrets();toast(h.saved);onSaved()}catch(e){toastError(t,e)}finally{setSaving(false)}}
 React.useEffect(()=>{const clear=()=>{if(document.hidden)clearSecrets()};document.addEventListener('visibilitychange',clear);return()=>document.removeEventListener('visibilitychange',clear)},[])
 return <form className="flex flex-col gap-4 border-t border-border-light pt-4" onSubmit={e=>{e.preventDefault();void save()}}>
  <Field htmlFor="dns-kind" label={h.provider}><NativeSelect id="dns-kind" value={kind} disabled={!!provider} onChange={e=>{setKind(e.target.value as DNSProvider['kind']);clearSecrets()}}>{(['cloudflare','alidns','tencentcloud'] as const).map(k=><option key={k} value={k}>{providerName(k)}</option>)}</NativeSelect></Field>
  <Field htmlFor="dns-name" label={h.name}><Input id="dns-name" value={name} onChange={e=>setName(e.target.value)} maxLength={80} required/></Field>
  {kind==='cloudflare'?<><Field htmlFor="dns-token" label={h.token} hint={h.tokenHint}><Input id="dns-token" type="password" autoComplete="new-password" value={token} onChange={e=>setToken(e.target.value)} required={!provider} maxLength={4096}/></Field></>:<>
   <p className="text-sm text-description">{h.keyHint}</p>
   <Field htmlFor="dns-key-id" label={kind==='alidns'?'AccessKey ID':'SecretId'}><Input id="dns-key-id" type="password" autoComplete="off" value={keyID} onChange={e=>setKeyID(e.target.value)} required={!provider||!!keySecret} maxLength={4096}/></Field>
   <Field htmlFor="dns-key-secret" label={kind==='alidns'?'AccessKey Secret':'SecretKey'}><Input id="dns-key-secret" type="password" autoComplete="new-password" value={keySecret} onChange={e=>setKeySecret(e.target.value)} required={!provider||!!keyID} maxLength={4096}/></Field>
  </>}

  <div className="flex gap-2"><Button type="submit" variant="primary" loading={saving}>{t.common.save}</Button><Button type="button" disabled={saving} onClick={()=>{clearSecrets();onClose()}}>{t.common.cancel}</Button></div>
 </form>
}

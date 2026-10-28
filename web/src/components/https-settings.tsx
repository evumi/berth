import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { useMutation, useQueryClient, useSuspenseQuery } from '@tanstack/react-query'
import { Plus, ShieldCheck } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { errorText, useT } from '@/i18n'
import { toastError, useMe } from '@/components/shell'
import { CertificateRecords } from '@/components/certificate-records'
import { SEC_BODY, SEC_HEAD } from '@/components/project-settings'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardHeader } from '@/components/ui/card'
import { Field, Input, NativeSelect, Textarea } from '@/components/ui/input'
import { Callout, toast } from '@/components/ui/feedback'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Dot } from '@/components/common'
import type { DNSProvider, ProjectHTTPS } from '@/lib/types'

export function HTTPSSettings({org,project,canWrite,section='all'}:{org:string;project:string;canWrite:boolean;section?:'all'|'preview'|'providers'|'certificates'}){
  const t=useT(), h=t.projectHTTPS, qc=useQueryClient()
  const platformAdmin = useMe().platform_admin
  const platform = !org && !project
  const show = (part: 'preview'|'providers'|'certificates') => section === 'all' || section === part
  const {data}=useSuspenseQuery(q.projectHTTPS(org,project))
  const [editing,setEditing]=React.useState<DNSProvider|null|undefined>(undefined)
  const [provider,setProvider]=React.useState(''),[names,setNames]=React.useState('')
  // One provider needs no choice; with several, the owner picks.
  const chosen=provider||(data.providers.length===1?data.providers[0]?.id??'':'')
  const refresh=()=>qc.invalidateQueries({queryKey:qk.projectHTTPS(org,project)})
  const test=useMutation({mutationFn:(id:string)=>api.testDNSProvider(org,project,id),onSuccess:()=>toast(h.testOK),onError:(e)=>toastError(t,e)})
  const submit=useMutation({mutationFn:()=>api.requestCertificates(org,project,chosen,names.split(/\r?\n/).map(s=>s.trim()).filter(Boolean)),onSuccess:()=>{setNames('');void refresh();void qc.invalidateQueries({queryKey:qk.certificateRecords});toast(h.requested)},onError:(e)=>toastError(t,e)})
  const setDefault=useMutation({mutationFn:(id:string)=>api.setPlatformDNSProvider(id),onSuccess:()=>{void refresh()},onError:(e)=>toastError(t,e)})
  return <>
    {!(platform&&section==='certificates')&&<p className="text-base text-description">{(platform?h.platformDescription:h.description)}</p>}
    {platform&&show('certificates')&&<CertificateRecords/>}
    {platform&&show('preview')&&<Card><CardHeader className={SEC_HEAD} title={h.platformTitle}/><CardBody className={`${SEC_BODY} flex flex-col gap-4`}>
      <p className="text-sm text-description">{h.platformHint}</p>
      <p className="break-all text-sm">{h.baseDomain}: {data.base_domain||'—'}</p>
      <Field htmlFor="https-default-provider" label={h.defaultProvider}><NativeSelect id="https-default-provider" value={data.default_provider_id??''} disabled={setDefault.isPending||!data.base_domain} onChange={e=>setDefault.mutate(e.target.value)}><option value="">{h.noDefault}</option>{data.providers.map(p=><option key={p.id} value={p.id}>{p.name}</option>)}</NativeSelect></Field>
    </CardBody></Card>}
    {!canWrite&&<Callout>{h.owner}</Callout>}
    {show('providers')&&<Card><CardHeader className={SEC_HEAD} title={h.providers} icon={<ShieldCheck/>} description={h.providerHint}
      actions={canWrite&&data.providers.length>0&&<Button size="sm" onClick={()=>setEditing(null)}><Plus/>{h.addProvider}</Button>}/><CardBody className={SEC_BODY}>
      {data.providers.length===0
        ? <div className="flex flex-col items-start gap-3 rounded-lg border border-dashed border-border bg-fill-weak px-4 py-4">
            <p className="text-base font-medium text-title">{h.noProviders}</p>
            {canWrite&&<Button size="sm" variant="primary" onClick={()=>setEditing(null)}><Plus/>{h.addProvider}</Button>}
          </div>
        : <ul className="divide-y divide-border-light rounded-lg border border-border-light">{data.providers.map(p=><li key={p.id} className="flex flex-wrap items-center gap-3 px-3 py-2.5 sm:px-4">
          <div className="min-w-0 flex-1"><p className="break-words text-base font-medium text-title">{p.name}</p><p className="flex items-center gap-1.5 text-sm text-description">{providerName(p.kind)}<span aria-hidden>·</span><Dot tone="ok"/>{h.configured}</p></div>
          {canWrite&&<div className="flex shrink-0 gap-1"><Button size="sm" variant="ghost" loading={test.isPending&&test.variables===p.id} disabled={test.isPending} onClick={()=>test.mutate(p.id)}>{h.test}</Button><Button size="sm" variant="ghost" onClick={()=>setEditing(p)}>{h.edit}</Button></div>}
        </li>)}</ul>}
    </CardBody></Card>}
    {canWrite&&<Dialog open={editing!==undefined} onOpenChange={(open)=>{if(!open)setEditing(undefined)}}>
      {editing!==undefined&&<DialogContent title={editing?`${h.edit} · ${editing.name}`:h.addProvider}>
        <ProviderForm key={editing?.id??'new'} org={org} project={project} provider={editing} onClose={()=>setEditing(undefined)} onSaved={()=>{setEditing(undefined);void refresh()}}/>
      </DialogContent>}
    </Dialog>}
    {canWrite&&show('certificates')&&<Card><CardHeader className={SEC_HEAD} title={h.batch}/><CardBody className={SEC_BODY}>
      {data.providers.length===0 ? <p className="font-desc text-sm text-description">{h.needProvider}</p>
      : <form className="flex flex-col gap-4" onSubmit={e=>{e.preventDefault();submit.mutate()}}>
        <Field htmlFor="https-provider" label={h.provider}><NativeSelect id="https-provider" value={chosen} onChange={e=>setProvider(e.target.value)} required><option value="">{h.choose}</option>{data.providers.map(p=><option key={p.id} value={p.id}>{p.name}</option>)}</NativeSelect></Field>
        <Field htmlFor="https-names" label={h.names} hint={h.namesHint}><Textarea id="https-names" value={names} onChange={e=>setNames(e.target.value)} placeholder={platform?`*.org.${data.base_domain||'preview.example.com'}`:'*.app.example.com\napp.example.com'} required maxLength={5100} rows={3}/></Field>
        <p className="text-sm text-description">{h.deadline}</p>
        <Button type="submit" variant="primary" className="self-start" disabled={!chosen||!names.trim()} loading={submit.isPending}>{h.submit}</Button>
      </form>}
      <FailedCertificateRetry key={`${org}/${project}`} org={org} project={project} data={data}/>
    </CardBody></Card>}
    {!platform&&show('certificates')&&<Callout><p>{h.recordsNotice}</p>{platformAdmin?<Link to="/o/$org/settings/platform" params={{org}} search={{section:'certificates'}} className="mt-2 inline-block rounded-xs text-link underline underline-offset-4">{h.recordsLink}</Link>:<p className="mt-1 text-xs text-description">{h.recordsAdmin}</p>}</Callout>}
  </>
}
function FailedCertificateRetry({org,project,data}:{org:string;project:string;data:ProjectHTTPS}){
  const t=useT(),h=t.projectHTTPS,qc=useQueryClient()
  const [selectedID,setSelectedID]=React.useState(''),[retriedID,setRetriedID]=React.useState('')
  const failed=data.certificates.filter(c=>c.status==='failed')
  const selected=failed.find(c=>c.id===selectedID)??failed[0]
  const retried=data.certificates.find(c=>c.id===retriedID)
  const retry=useMutation({
    mutationFn:(id:string)=>api.retryProjectCertificate(org,project,id),
    onSuccess:(updated,id)=>{qc.setQueryData(qk.projectHTTPS(org,project),updated);setRetriedID(id);setSelectedID('');void qc.invalidateQueries({queryKey:qk.projectHTTPS(org,project),exact:true});void qc.invalidateQueries({queryKey:qk.certificateRecords});toast(h.retryQueued)},
  })
  if(!failed.length&&!retried)return null
  return <div className="mt-5 flex min-w-0 flex-col gap-3 border-t border-border-light pt-4" data-testid="certificate-retry">
    {selected&&<form className="flex min-w-0 flex-col gap-3 sm:flex-row sm:items-end" onSubmit={e=>{e.preventDefault();if(!retry.isPending)retry.mutate(selected.id)}}>
      <Field htmlFor="https-retry-request" label={h.retryFailed} className="min-w-0 flex-1">
        <NativeSelect id="https-retry-request" aria-describedby="https-retry-hint" value={selected.id} disabled={retry.isPending} onChange={e=>{setSelectedID(e.target.value);retry.reset()}}>{failed.map(c=><option key={c.id} value={c.id}>{c.name}</option>)}</NativeSelect>
      </Field>
      <Button type="submit" className="self-start sm:self-end" loading={retry.isPending}>{h.retry}</Button>
    </form>}
    {selected&&<p id="https-retry-hint" className="text-xs text-description">{h.retryHint}</p>}
    {selected?.error&&<p className="break-words text-xs text-danger-fg">{selected.error}</p>}
    {retry.error&&<Callout tone="danger">{errorText(t,retry.error)}</Callout>}
    {retried&&<p role="status" className="break-words text-sm text-description"><span className="font-mono">{retried.name}</span> · {t.certStatus[retried.status]}</p>}
  </div>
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
 return <form className="flex flex-col gap-4" onSubmit={e=>{e.preventDefault();void save()}}>
  <Field htmlFor="dns-kind" label={h.provider}><NativeSelect id="dns-kind" value={kind} disabled={!!provider} onChange={e=>{setKind(e.target.value as DNSProvider['kind']);clearSecrets()}}>{(['cloudflare','alidns','tencentcloud'] as const).map(k=><option key={k} value={k}>{providerName(k)}</option>)}</NativeSelect></Field>
  <Field htmlFor="dns-name" label={h.name}><Input id="dns-name" value={name} onChange={e=>setName(e.target.value)} maxLength={80} required/></Field>
  {kind==='cloudflare'?<><Field htmlFor="dns-token" label={h.token} hint={h.tokenHint}><Input id="dns-token" type="password" autoComplete="new-password" value={token} onChange={e=>setToken(e.target.value)} required={!provider} maxLength={4096}/></Field></>:<>
   <p className="text-sm text-description">{h.keyHint}</p>
   <Field htmlFor="dns-key-id" label={kind==='alidns'?'AccessKey ID':'SecretId'}><Input id="dns-key-id" type="password" autoComplete="off" value={keyID} onChange={e=>setKeyID(e.target.value)} required={!provider||!!keySecret} maxLength={4096}/></Field>
   <Field htmlFor="dns-key-secret" label={kind==='alidns'?'AccessKey Secret':'SecretKey'}><Input id="dns-key-secret" type="password" autoComplete="new-password" value={keySecret} onChange={e=>setKeySecret(e.target.value)} required={!provider||!!keyID} maxLength={4096}/></Field>
  </>}

  <div className="flex justify-end gap-2 max-sm:[&>*]:flex-1"><Button type="button" disabled={saving} onClick={()=>{clearSecrets();onClose()}}>{t.common.cancel}</Button><Button type="submit" variant="primary" loading={saving}>{t.common.save}</Button></div>
 </form>
}

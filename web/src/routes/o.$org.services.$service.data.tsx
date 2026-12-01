import * as React from 'react'
import {createFileRoute} from '@tanstack/react-router'
import {api} from '@/lib/api'
import type {DatabaseRows} from '@/lib/types'
import {useServiceEnv} from '@/components/service-ctx'
import {can,canEditArchitecture,canQueryDatabase,useEffectiveProjectRole,useOrgRole,toastError} from '@/components/shell'
import {useT} from '@/i18n'
import {Button} from '@/components/ui/button'
import {Card,CardBody} from '@/components/ui/card'
import {Callout} from '@/components/ui/feedback'
import {DataTable} from '@/components/ui/data-table'
import {DatabaseWorkbench} from '@/components/database-workbench'
import {DatabaseImportCard} from '@/components/database-import'
export const Route=createFileRoute('/o/$org/services/$service/data')({component:DataPage})
function DataPage(){
 const {org,svc,env}=useServiceEnv(), t=useT()
 const orgRole=useOrgRole(org)
 const effRole=useEffectiveProjectRole(org,svc.project_id)
 const allowed=canQueryDatabase(effRole,env.kind,false)
 const canWriteSQL=canQueryDatabase(effRole,env.kind,true)
 if(!allowed)return <Callout>{t.databaseData.denied}</Callout>
 if(svc.source.type!=='database')return <Callout>{t.databaseData.notDatabase}</Callout>
 const view=['postgres','mysql','libsql'].includes(svc.source.database_kind??'')?<DatabaseWorkbench key={`${org}/${svc.id}/${env.id}/${effRole}/${env.kind}`} org={org} service={svc} environment={env} owner={canWriteSQL}/>:<Browser key={`${org}/${svc.id}/${env.id}`} org={org} service={svc.id} env={env.id}/>
 // Dump imports (postgres, mysql, mongodb): listing requires architecture role; staging/starting requires org owner.
 if(!['postgres','mysql','mongodb'].includes(svc.source.database_kind??'')||!canEditArchitecture(effRole))return view
 return <div className="flex min-w-0 flex-col gap-6">{view}<DatabaseImportCard key={`${org}/${svc.id}/${env.id}`} org={org} service={svc} environment={env} owner={can(orgRole,'owner')}/></div>
}
type Position={collection?:string;schema?:string;offset?:number;cursor?:string}
function Browser({org,service,env}:{org:string;service:string;env:string}){
 const t=useT(),h=t.databaseData
 const [result,setResult]=React.useState<DatabaseRows|null>(null),[position,setPosition]=React.useState<Position>({}),[busy,setBusy]=React.useState(false),[history,setHistory]=React.useState<Position[]>([])
 const pending=React.useRef<AbortController|null>(null)
 const load=async(p:Position)=>{
  pending.current?.abort();const control=new AbortController();pending.current=control;setResult(null);setBusy(true);setPosition(p)
  try{const value=await api.browseDatabase(org,service,env,p,control.signal);if(!control.signal.aborted)setResult(value)}catch(e){if(!control.signal.aborted)toastError(t,e)}finally{if(pending.current===control)setBusy(false)}
 }
 React.useEffect(()=>{const clear=()=>{if(document.hidden){pending.current?.abort();setResult(null);setBusy(false)}};document.addEventListener('visibilitychange',clear);return()=>{pending.current?.abort();document.removeEventListener('visibilitychange',clear)}},[])
 const columns=React.useMemo(()=>result?.columns.map((name,i)=>({id:String(i),accessorFn:(row:string[])=>row[i]??'',header:name,cell:({row}:{row:{original:string[]}})=>result.objects&&name==='name'?<Button variant="ghost" size="sm" onClick={()=>choose(row.original)}>{row.original[i]}</Button>:<span className="block max-w-[32rem] whitespace-pre-wrap break-all">{row.original[i]}</span>}))??[],[result])
 const choose=(row:string[])=>{if(!result?.objects)return;const n=result.columns.indexOf('name'),s=result.columns.indexOf('schema');if(n<0)return;setHistory([]);void load({collection:row[n],schema:s<0?undefined:row[s]})}
 return <div className="flex min-w-0 flex-col gap-4">
  <p className="text-sm text-description">{h.hint}</p>
  <div className="flex flex-wrap items-center gap-2">
   {position.collection&&<Button onClick={()=>{setHistory([]);void load({})}} disabled={busy}>{h.back}</Button>}
   <span className="min-w-0 break-all font-medium">{position.collection??h.objects}</span>
   <Button variant="primary" loading={busy} onClick={()=>void load(position)}>{h.open}</Button>
  </div>
  {!result&&!busy&&<Callout>{h.cleared}</Callout>}
  {result&&<Card><CardBody className="min-w-0 py-2">
   {result.rows.length?<DataTable columns={columns} data={result.rows}/>:<p className="p-4 text-description">{h.empty}</p>}
  </CardBody></Card>}
  {result&&<div className="flex items-center justify-between gap-3"><p className="text-sm text-description">{result.rows.length} {h.rows}</p><div className="flex gap-2">
   <Button disabled={busy||history.length===0} onClick={()=>{const p=history.at(-1)!;setHistory(history.slice(0,-1));void load(p)}}>{h.previous}</Button>
   <Button disabled={busy||!result.more} onClick={()=>{setHistory([...history,position]);void load({...position,offset:(position.offset??0)+50,cursor:result.cursor})}}>{h.next}</Button>
  </div></div>}
 </div>
}

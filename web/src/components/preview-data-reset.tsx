import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useLang } from '@/i18n'
import { api } from '@/lib/api'
import { q } from '@/lib/queries'
import { useOrgRole } from './shell'
import { Button } from './ui/button'
import { Dialog, DialogContent } from './ui/dialog'
import { Input } from './ui/input'

export type PreviewResetScope = { org: string; project: string; capability: 'kv' | 'queues' | 'alarms' | 'storage' | 'd2' }

export function PreviewDataReset({ org, project, capability }: PreviewResetScope) {
  const zh = useLang() === 'zh'
  const owner = useOrgRole(org) === 'owner'
  const { data } = useQuery(q.project(org, project))
  const qc = useQueryClient()
  const [open, setOpen] = React.useState(false)
  const [confirm, setConfirm] = React.useState('')
  const reset = useMutation({
    mutationFn: () => api.resetPreviewData(org, project, capability, confirm),
    retry: false,
    onSuccess: async () => {
      await qc.invalidateQueries({ queryKey: ['org', org, 'project', project] })
      setOpen(false)
      setConfirm('')
    },
  })
  if (!owner || !data) return null
  const labels = zh ? { kv: 'KV', queues: '队列', alarms: '闹钟', storage: '存储', d2: 'D2' } : { kv: 'KV', queues: 'queues', alarms: 'alarms', storage: 'storage', d2: 'D2' }
  const detail = zh ? {
    kv: '删除预览 KV 的所有用户键，不清理队列和闹钟。',
    queues: '清空所有预览队列的消息、死信和投递记录，保留队列定义与应用绑定。',
    alarms: '清空预览闹钟任务和投递记录。',
    storage: '清空所有预览源桶中的对象，保留桶、应用绑定与策略。副本目的地中已有的对象不会删除。',
    d2: '删除预览 D2 的所有用户表、视图和触发器及其数据，保留数据库、凭据和应用绑定。之后需要重新运行应用迁移。',
  } : {
    kv: 'Delete all preview user KV keys. Queues and alarms are preserved.',
    queues: 'Clear messages, dead letters and delivery records in all preview queues. Definitions and application bindings remain.',
    alarms: 'Clear preview alarm tasks and delivery records.',
    storage: 'Empty all preview source buckets. Buckets, bindings and policies remain. Existing copies at replica destinations are preserved.',
    d2: 'Drop all preview D2 user tables, views, triggers and their data. The database, credentials and bindings remain. Run application migrations again afterward.',
  }
  return <>
    <Button size="sm" onClick={() => { setConfirm(''); reset.reset(); setOpen(true) }}>{zh ? '重置预览数据' : 'Reset preview data'}</Button>
    <Dialog open={open} onOpenChange={value => { if (!reset.isPending) setOpen(value) }}>
      <DialogContent title={zh ? `重置预览${labels[capability]}数据` : `Reset preview ${labels[capability]} data`} dismissible={!reset.isPending}
        footer={<><Button disabled={reset.isPending} onClick={() => setOpen(false)}>{zh ? '取消' : 'Cancel'}</Button><Button variant="danger" disabled={confirm !== data.name} loading={reset.isPending} onClick={() => reset.mutate()}>{zh ? '确认重置' : 'Confirm reset'}</Button></>}>
        <div className="space-y-3">
          <p>{detail[capability]}</p>
          <p>{zh ? '影响本项目的所有预览应用，不影响生产环境。操作不可撤销，且不会自动执行。请先停止写入，避免清理后立即产生新数据。' : 'Affects every preview application in this project, never production. This cannot be undone and never runs automatically. Stop writers first to prevent data being recreated.'}</p>
          <label className="block space-y-2"><span>{zh ? `输入项目名 ${data.name} 确认` : `Type project name ${data.name} to confirm`}</span><Input value={confirm} onChange={event => setConfirm(event.target.value)} autoComplete="off" disabled={reset.isPending} /></label>
          {reset.isError && <p role="alert" className="text-danger">{zh ? '重置未确认完成，部分数据可能已清理。请检查数据后再决定是否重试。' : 'Reset was not confirmed. Some data may have been cleared. Inspect the data before retrying.'}</p>}
        </div>
      </DialogContent>
    </Dialog>
  </>
}

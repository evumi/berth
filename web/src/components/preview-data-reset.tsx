import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { pickLang, useLang } from '@/i18n'
import { api } from '@/lib/api'
import { q } from '@/lib/queries'
import { useOrgRole } from './shell'
import { Button } from './ui/button'
import { Dialog, DialogContent } from './ui/dialog'
import { Input } from './ui/input'

export type PreviewResetScope = { org: string; project: string; capability: 'kv' | 'queues' | 'alarms' | 'storage' | 'd2' }

const previewResetCopy = {
  zh: {
    button: '重置预览数据',
    title: (label: string) => `重置预览${label}数据`,
    cancel: '取消',
    confirm: '确认重置',
    warning: '影响本项目的所有预览应用，不影响生产环境。操作不可撤销，且不会自动执行。请先停止写入，避免清理后立即产生新数据。',
    typeName: (name: string) => `输入项目名 ${name} 确认`,
    error: '重置未确认完成，部分数据可能已清理。请检查数据后再决定是否重试。',
    labels: { kv: 'KV', queues: '队列', alarms: '闹钟', storage: '存储', d2: 'D2' },
    detail: {
      kv: '删除预览 KV 的所有用户键，不清理队列和闹钟。',
      queues: '清空所有预览队列的消息、死信和投递记录，保留队列定义与应用绑定。',
      alarms: '清空预览闹钟任务和投递记录。',
      storage: '清空所有预览源桶中的对象，保留桶、应用绑定与策略。副本目的地中已有的对象不会删除。',
      d2: '删除预览 D2 的所有用户表、视图和触发器及其数据，保留数据库、凭据和应用绑定。之后需要重新运行应用迁移。',
    },
  },
  en: {
    button: 'Reset preview data',
    title: (label: string) => `Reset preview ${label} data`,
    cancel: 'Cancel',
    confirm: 'Confirm reset',
    warning: 'Affects every preview application in this project, never production. This cannot be undone and never runs automatically. Stop writers first to prevent data being recreated.',
    typeName: (name: string) => `Type project name ${name} to confirm`,
    error: 'Reset was not confirmed. Some data may have been cleared. Inspect the data before retrying.',
    labels: { kv: 'KV', queues: 'queues', alarms: 'alarms', storage: 'storage', d2: 'D2' },
    detail: {
      kv: 'Delete all preview user KV keys. Queues and alarms are preserved.',
      queues: 'Clear messages, dead letters and delivery records in all preview queues. Definitions and application bindings remain.',
      alarms: 'Clear preview alarm tasks and delivery records.',
      storage: 'Empty all preview source buckets. Buckets, bindings and policies remain. Existing copies at replica destinations are preserved.',
      d2: 'Drop all preview D2 user tables, views, triggers and their data. The database, credentials and bindings remain. Run application migrations again afterward.',
    },
  },
  ja: {
    button: 'プレビューデータをリセット',
    title: (label: string) => `プレビューの ${label} データをリセット`,
    cancel: 'キャンセル',
    confirm: 'リセットを確定',
    warning: 'このプロジェクトのすべてのプレビューアプリに影響しますが、本番環境には影響しません。この操作は取り消せず、自動実行もされません。削除直後に再作成されないよう、先に書き込みを停止してください。',
    typeName: (name: string) => `確認のためプロジェクト名 ${name} を入力`,
    error: 'リセットの完了を確認できませんでした。一部のデータが削除されている可能性があります。状態を確認してから再試行してください。',
    labels: { kv: 'KV', queues: 'キュー', alarms: 'アラーム', storage: 'ストレージ', d2: 'D2' },
    detail: {
      kv: 'プレビュー KV のすべてのユーザーキーを削除します。キューとアラームは保持されます。',
      queues: 'すべてのプレビューキューのメッセージ、デッドレター、配信記録を消去します。キュー定義とアプリバインドは保持されます。',
      alarms: 'プレビューのアラームタスクと配信記録を消去します。',
      storage: 'すべてのプレビューソースバケット内のオブジェクトを空にします。バケット、バインド、ポリシーは保持され、レプリカ先の既存コピーも削除されません。',
      d2: 'プレビュー D2 のすべてのユーザーテーブル、ビュー、トリガーとそのデータを削除します。データベース、認証情報、バインドは保持されます。その後、アプリのマイグレーションを再実行してください。',
    },
  },
  es: {
    button: 'Restablecer datos de vista previa',
    title: (label: string) => `Restablecer datos de ${label} en vista previa`,
    cancel: 'Cancelar',
    confirm: 'Confirmar restablecimiento',
    warning: 'Afecta a todas las aplicaciones de vista previa de este proyecto, nunca a producción. Esta acción no se puede deshacer ni se ejecuta automáticamente. Detén primero las escrituras para evitar que se vuelvan a crear datos.',
    typeName: (name: string) => `Escribe el nombre del proyecto ${name} para confirmar`,
    error: 'No se pudo confirmar el restablecimiento. Es posible que se hayan borrado algunos datos. Revísalos antes de volver a intentarlo.',
    labels: { kv: 'KV', queues: 'colas', alarms: 'alarmas', storage: 'almacenamiento', d2: 'D2' },
    detail: {
      kv: 'Elimina todas las claves de usuario del KV de vista previa. Las colas y alarmas se conservan.',
      queues: 'Vacía mensajes, mensajes fallidos y registros de entrega en todas las colas de vista previa. Las definiciones y vínculos de aplicación se conservan.',
      alarms: 'Vacía las tareas de alarma y los registros de entrega de vista previa.',
      storage: 'Vacía los objetos de todos los buckets de origen de vista previa. Los buckets, vínculos y políticas se conservan, y las copias existentes en réplicas no se eliminan.',
      d2: 'Elimina todas las tablas, vistas, disparadores y datos de usuario del D2 de vista previa. La base de datos, credenciales y vínculos se conservan. Vuelve a ejecutar las migraciones después.',
    },
  },
}

export function PreviewDataReset({ org, project, capability }: PreviewResetScope) {
  const c = pickLang(useLang(), previewResetCopy)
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
  return <>
    <Button size="sm" onClick={() => { setConfirm(''); reset.reset(); setOpen(true) }}>{c.button}</Button>
    <Dialog open={open} onOpenChange={value => { if (!reset.isPending) setOpen(value) }}>
      <DialogContent title={c.title(c.labels[capability])} dismissible={!reset.isPending}
        footer={<><Button disabled={reset.isPending} onClick={() => setOpen(false)}>{c.cancel}</Button><Button variant="danger" disabled={confirm !== data.name} loading={reset.isPending} onClick={() => reset.mutate()}>{c.confirm}</Button></>}>
        <div className="space-y-3">
          <p>{c.detail[capability]}</p>
          <p>{c.warning}</p>
          <label className="block space-y-2"><span>{c.typeName(data.name)}</span><Input value={confirm} onChange={event => setConfirm(event.target.value)} autoComplete="off" disabled={reset.isPending} /></label>
          {reset.isError && <p role="alert" className="text-danger">{c.error}</p>}
        </div>
      </DialogContent>
    </Dialog>
  </>
}

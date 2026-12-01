import * as React from 'react'
import { request } from '@/lib/api'
import type { BerthNode } from '@/lib/types'
import { useEdgeLogText } from '@/i18n/edge-logs'
import { Button } from './ui/button'
import { Dialog, DialogContent } from './ui/dialog'
import { NativeSelect } from './ui/input'
import { Callout, toast } from './ui/feedback'

type Entry = { id: number; at: string; level: string; message: string }
type Snapshot = {
  state: 'ready' | 'offline' | 'unsupported'
  entries: Entry[]
  next: string
  retention_days: number
  max_mb: number
}

export function EdgeLogsDialog({
  node,
  onClose,
}: {
  node: BerthNode
  onClose: () => void
}) {
  const t = useEdgeLogText()
  const [paused, setPaused] = React.useState(false)
  const [level, setLevel] = React.useState('all')
  const [before, setBefore] = React.useState('')
  const lastQuery = React.useRef('')
  const [snapshot, setSnapshot] = React.useState<Snapshot>()
  const [failed, setFailed] = React.useState(false)
  React.useEffect(() => {
    const queryKey = `${node.id}:${before}:${level}`
    if (paused && lastQuery.current === queryKey) return
    const controller = new AbortController()
    let timer: ReturnType<typeof setTimeout>
    const read = async () => {
      try {
        if (document.visibilityState !== 'hidden') {
          lastQuery.current = queryKey
          const data = await request<Snapshot>(
            `/nodes/${encodeURIComponent(node.id)}/edge-logs`,
            {
              signal: controller.signal,
              query: { before, level: level === 'all' ? undefined : level },
            },
          )
          if (controller.signal.aborted) return
          setSnapshot({ ...data, entries: data.entries.slice(-200) })
          setFailed(false)
          if (data.state === 'unsupported') {
            setPaused(true)
            return
          }
        }
      } catch {
        if (!controller.signal.aborted) setFailed(true)
      } finally {
        if (!controller.signal.aborted && !paused && !before)
          timer = setTimeout(read, 2000)
      }
    }
    void read()
    return () => {
      controller.abort()
      clearTimeout(timer)
    }
  }, [node.id, paused, before, level])
  const entries = (snapshot?.entries ?? []).filter(
    (e) => level === 'all' || e.level === level,
  )
  const lines = entries.map((e) => `${e.at} ${e.level} ${e.message}`).join('\n')
  const copy = async () => {
    try {
      await navigator.clipboard.writeText(lines)
      toast(t.copied)
    } catch {
      toast(t.copyFailed)
    }
  }
  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent
        title={`${node.name} · ${t.title}`}
        description={t.hint}
        className="sm:max-w-4xl"
      >
        <div className="flex flex-col gap-4">
          <div className="flex flex-wrap items-center gap-2">
            <NativeSelect
              aria-label={t.level}
              value={level}
              onChange={(e) => {
                setBefore('')
                setLevel(e.target.value)
              }}
              className="w-40"
            >
              <option value="all">{t.all}</option>
              {['DEBUG', 'INFO', 'WARN', 'ERROR'].map((value) => (
                <option key={value} value={value}>
                  {value}
                </option>
              ))}
            </NativeSelect>
            <Button disabled={!!before} onClick={() => setPaused((p) => !p)}>
              {paused ? t.resume : t.pause}
            </Button>
            <Button disabled={!entries.length} onClick={() => void copy()}>
              {t.copy}
            </Button>
            <span className="text-xs text-description" role="status">
              {before ? t.history : paused ? t.paused : t.live}
            </span>
          </div>
          {snapshot && (
            <p className="text-xs text-description">
              {t.retention(snapshot.retention_days, snapshot.max_mb)}
            </p>
          )}
          {failed && <Callout tone="warn">{t.failed}</Callout>}
          {snapshot?.state === 'offline' && <Callout>{t.offline}</Callout>}
          {snapshot?.state === 'unsupported' && (
            <Callout>{t.unsupported}</Callout>
          )}
          <pre
            tabIndex={0}
            aria-label={t.title}
            className="h-80 overflow-auto whitespace-pre-wrap break-all rounded-lg border border-term-border bg-term-bg p-3 font-mono text-xs leading-6 text-term-fg scrollbar-thin"
          >
            {lines || (!snapshot && !failed ? t.loading : t.empty)}
          </pre>
          <div className="flex justify-end gap-2">
            <Button
              disabled={!snapshot?.next}
              onClick={() => {
                setPaused(true)
                setBefore(snapshot!.next)
              }}
            >
              {t.older}
            </Button>
            <Button
              disabled={!before}
              onClick={() => {
                setBefore('')
                setPaused(false)
              }}
            >
              {t.latest}
            </Button>
          </div>
        </div>
      </DialogContent>
    </Dialog>
  )
}

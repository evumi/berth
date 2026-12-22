import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Play, Square, Terminal, X } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { Sandbox, SandboxProcess } from '@/lib/types'
import { useT } from '@/i18n'
import { useSandboxText } from '@/i18n/sandboxes'
import { toastError } from '@/components/toast-error'
import { Mono } from '@/components/common'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { Input } from '@/components/ui/input'

export function SandboxProcessesPanel({
  org,
  sandbox,
  canOperate,
}: {
  org: string
  sandbox: Sandbox
  canOperate: boolean
}) {
  const t = useT()
  const st = useSandboxText()
  const qc = useQueryClient()
  const isRunning = sandbox.status === 'running'

  const [cmd, setCmd] = React.useState('')
  const [tag, setTag] = React.useState('')
  const [logProcId, setLogProcId] = React.useState<string | null>(null)
  const [logsText, setLogsText] = React.useState('')
  const logsAbortRef = React.useRef<AbortController | null>(null)
  const logsSeqRef = React.useRef(0)

  React.useEffect(() => () => {
    logsAbortRef.current?.abort()
    logsAbortRef.current = null
  }, [])

  const procsQ = useQuery({
    ...q.sandboxProcesses(org, sandbox.id, isRunning),
    enabled: isRunning,
  })

  const startMut = useMutation({
    mutationFn: () => api.startSandboxProcess(org, sandbox.id, { cmd: cmd.trim(), tag: tag.trim() || undefined }),
    onSuccess: () => {
      setCmd('')
      setTag('')
      void qc.invalidateQueries({ queryKey: qk.sandboxProcesses(org, sandbox.id) })
    },
    onError: (e) => toastError(t, e),
  })

  const killMut = useMutation({
    mutationFn: (procId: string) => api.killSandboxProcess(org, sandbox.id, procId),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: qk.sandboxProcesses(org, sandbox.id) })
    },
    onError: (e) => toastError(t, e),
  })

  const loadLogs = async (proc: SandboxProcess) => {
    logsAbortRef.current?.abort()
    const ctl = new AbortController()
    logsAbortRef.current = ctl
    const seq = ++logsSeqRef.current
    try {
      const r = await api.sandboxProcessLogs(org, sandbox.id, proc.id, 65536, ctl.signal)
      if (logsSeqRef.current !== seq || ctl.signal.aborted) return
      setLogProcId(proc.id)
      setLogsText(r.logs || '(empty)')
    } catch (e) {
      if (logsSeqRef.current !== seq || ctl.signal.aborted) return
      toastError(t, e)
    }
  }

  if (!isRunning) return null
  const procs = procsQ.data?.items ?? []

  return (
    <Card className="flex flex-col gap-3 p-4">
      <div className="flex items-center justify-between gap-2">
        <span className="inline-flex items-center gap-2 text-sm font-medium text-title">
          <Terminal className="size-4 text-description" />
          {st.platformOps.processesTitle}
        </span>
      </div>

      {canOperate && (
        <form
          className="flex flex-wrap items-center gap-2"
          onSubmit={(e) => {
            e.preventDefault()
            if (cmd.trim()) startMut.mutate()
          }}
        >
          <Input
            value={cmd}
            onChange={(e) => setCmd(e.target.value)}
            placeholder={st.platformOps.processCmdPlaceholder}
            aria-label={st.platformOps.processCmdPlaceholder}
            className="min-w-[200px] flex-1 font-mono text-xs"
          />
          <Input
            value={tag}
            onChange={(e) => setTag(e.target.value)}
            placeholder={st.platformOps.processTagPlaceholder}
            aria-label={st.platformOps.processTagPlaceholder}
            className="w-32 font-mono text-xs"
          />
          <Button type="submit" size="sm" variant="secondary" loading={startMut.isPending} disabled={!cmd.trim()}>
            <Play className="size-3.5" />
            {st.platformOps.processStart}
          </Button>
        </form>
      )}

      {procs.length === 0 ? (
        <p className="font-desc text-xs text-description">{st.platformOps.processEmpty}</p>
      ) : (
        <ul className="divide-y divide-border-light rounded-lg border border-border-light">
          {procs.map((p) => (
            <li key={p.id} className="flex flex-wrap items-center justify-between gap-2 px-3 py-2 text-xs">
              <div className="flex min-w-0 items-center gap-2">
                <Badge tone={p.status === 'running' ? 'ok' : 'neutral'}>{p.status}</Badge>
                {p.tag && <Badge tone="progress">{p.tag}</Badge>}
                <Mono className="truncate text-title">{p.cmd_summary}</Mono>
                <span className="font-mono text-description">({p.id})</span>
              </div>
              <div className="flex items-center gap-1.5">
                <Button type="button" size="xs" variant="ghost" onClick={() => void loadLogs(p)}>
                  {st.platformOps.processLogs}
                </Button>
                {canOperate && p.status === 'running' && (
                  <Button
                    type="button"
                    size="xs"
                    variant="danger-ghost"
                    loading={killMut.isPending && killMut.variables === p.id}
                    onClick={() => killMut.mutate(p.id)}
                  >
                    <Square className="size-3 fill-current" />
                    {st.platformOps.processKill}
                  </Button>
                )}
              </div>
            </li>
          ))}
        </ul>
      )}

      {logProcId && (
        <div className="rounded-lg border border-border-light bg-fill-weak/60 p-3">
          <div className="mb-1.5 flex items-center justify-between text-xs text-description">
            <Mono>{logProcId}</Mono>
            <Button
              type="button"
              size="icon-sm"
              variant="ghost"
              aria-label={t.common.close}
              onClick={() => {
                logsAbortRef.current?.abort()
                setLogProcId(null)
              }}
            >
              <X className="size-3.5" />
            </Button>
          </div>
          <pre className="max-h-48 overflow-auto whitespace-pre-wrap font-mono text-[11px] text-title">{logsText}</pre>
        </div>
      )}
    </Card>
  )
}

import * as React from 'react'
import { Copy, Eye, EyeOff, Lock } from 'lucide-react'
import { api } from '@/lib/api'
import type { Variable } from '@/lib/types'
import { useT } from '@/i18n'
import { toastError } from '@/components/toast-error'
import { Button } from '@/components/ui/button'

/** Mount with a key containing org/env/id/updated_at/permission. No query or mutation cache. */
export function SavedVariable({ org, env, variable, allowed, reveal: revealValue }: {
  org: string
  env: string
  variable: Pick<Variable, 'id' | 'key' | 'last4'>
  allowed: boolean
  /** Another reveal endpoint (org variables); the default reveals an environment variable. */
  reveal?: (signal: AbortSignal) => Promise<{ value: string }>
}) {
  const t = useT()
  const [value, setValue] = React.useState<string | null>(null)
  const [loading, setLoading] = React.useState(false)
  const pending = React.useRef<AbortController | null>(null)
  const hide = React.useCallback(() => {
    pending.current?.abort()
    pending.current = null
    setLoading(false)
    setValue(null)
  }, [])
  React.useEffect(() => {
    const hidden = () => { if (document.hidden) hide() }
    document.addEventListener('visibilitychange', hidden)
    return () => { pending.current?.abort(); document.removeEventListener('visibilitychange', hidden) }
  }, [hide])
  React.useEffect(() => {
    if (value === null) return
    const timer = setTimeout(hide, 60_000)
    return () => clearTimeout(timer)
  }, [value, hide])
  async function reveal() {
    if (!allowed || pending.current) return
    const ctl = new AbortController()
    pending.current = ctl
    setLoading(true)
    try {
      const v = revealValue ? await revealValue(ctl.signal) : await api.revealVariable(org, env, variable.id, ctl.signal)
      if (!ctl.signal.aborted) setValue(v.value)
    } catch (e) { if (!ctl.signal.aborted) toastError(t, e) }
    finally { if (pending.current === ctl) { pending.current = null; setLoading(false) } }
  }
  return <div className="grid w-60 max-w-full min-w-0 grid-cols-[minmax(0,1fr)_2rem_2rem] items-start gap-1" data-testid={`saved-variable-${variable.id}`}>
    <span className="max-h-40 min-w-0 overflow-y-auto whitespace-pre-wrap break-all py-2 font-mono text-xs leading-4 text-subtitle">{value === null ? `••••${variable.last4}` : value || '""'}</span>
    {allowed ? <>
      <Button size="icon-sm" variant="ghost" loading={loading} aria-label={value === null ? t.variables.revealSaved(variable.key) : t.variables.hideSaved(variable.key)} aria-pressed={value !== null} onClick={value === null ? reveal : hide}>
        {value === null ? <Eye /> : <EyeOff />}
      </Button>
      {value !== null && <Button size="icon-sm" variant="ghost" aria-label={t.variables.copySaved(variable.key)} onClick={() => { void navigator.clipboard.writeText(value).catch((e) => toastError(t, e)) }}><Copy /></Button>}
    </> : <Lock className="m-auto mt-2 size-4 text-description" />}
  </div>
}

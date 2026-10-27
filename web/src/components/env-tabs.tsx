import { useId } from 'react'
import { GitPullRequest, Moon } from 'lucide-react'
import type { Environment } from '@/lib/types'
import { useT } from '@/i18n'
import { Dot } from '@/components/common'
import { envLabel, envTone } from '@/components/preview'
import { NativeSelect } from '@/components/ui/select'

/** Shared environment context picker; feature navigation remains a single row of tabs. */
export function EnvTabs({ envs, current, onSelect }: { envs: Environment[]; current?: string; onSelect: (id: string) => void }) {
  const t = useT()
  const id = useId()
  const selected = envs.find((env) => env.id === current) ?? envs[0]
  return (
    <div className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-2">
      <label htmlFor={id} className="text-sm text-description">{t.service.environment}</label>
      <div className="flex min-w-0 max-w-full items-center gap-2">
        {selected && <span className="flex shrink-0 items-center gap-1.5" aria-hidden>
          <Dot tone={selected.kind === 'production' ? 'ok' : envTone(selected)} pulse={selected.status === 'pending_approval'} />
          {selected.kind !== 'production' && (selected.status === 'sleeping' ? <Moon className="size-3.5 text-description" /> : <GitPullRequest className="size-3.5 text-description" />)}
        </span>}
        <NativeSelect id={id} inputSize="sm" className="w-56 max-w-full" value={selected?.id ?? ''} onChange={(event) => onSelect(event.target.value)}>
          {envs.map((env) => <option key={env.id} value={env.id}>{envLabel(t, env)}{env.kind !== 'production' && env.status !== 'active' ? ` · ${t.envStatus[env.status]}` : ''}</option>)}
        </NativeSelect>
      </div>
    </div>
  )
}

import { GitPullRequest, Moon } from 'lucide-react'
import type { Environment } from '@/lib/types'
import { useT } from '@/i18n'
import { BesideTitle, Dot } from '@/components/common'
import { envLabel, envTone } from '@/components/preview'
import { NativeSelect } from '@/components/ui/select'

/** Environment context for the page: a chip next to the title, so it reads as "this page, in this env". */
export function EnvTabs({ envs, current, onSelect }: { envs: Environment[]; current?: string; onSelect: (id: string) => void }) {
  const t = useT()
  const selected = envs.find((env) => env.id === current) ?? envs[0]
  return (
    <BesideTitle>
      <NativeSelect aria-label={t.service.environment} appearance="chip" className="max-w-64"
        leading={selected && <>
          <Dot tone={selected.kind === 'production' ? 'ok' : envTone(selected)} pulse={selected.status === 'pending_approval'} />
          {selected.kind !== 'production' && (selected.status === 'sleeping' ? <Moon className="size-3.5 text-description" /> : <GitPullRequest className="size-3.5 text-description" />)}
        </>}
        value={selected?.id ?? ''} onChange={(event) => onSelect(event.target.value)}>
        {envs.map((env) => <option key={env.id} value={env.id}>{envLabel(t, env)}{env.kind !== 'production' && env.status !== 'active' ? ` · ${t.envStatus[env.status]}` : ''}</option>)}
      </NativeSelect>
    </BesideTitle>
  )
}

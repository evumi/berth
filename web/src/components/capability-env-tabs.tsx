import type { ReactNode } from 'react'
import type { Environment } from '@/lib/types'
import { useLang } from '@/i18n'
import { Segmented } from '@/components/common'
import { PreviewDataReset, type PreviewResetScope } from './preview-data-reset'

/** Resource scopes exist independently of deployment previews and pull requests. */
export function capabilityEnvironments(envs: Environment[]): Environment[] {
  const prod = envs.find((e) => e.kind === 'production')
  if (!prod) return []
  return [prod, { ...prod, id: 'preview', kind: 'preview', name: 'preview', status: 'active' }]
}

export function CapabilityEnvTabs({ reset, actions, ...props }: { envs: Environment[]; current?: string; onSelect: (id: string) => void; reset?: PreviewResetScope; actions?: ReactNode }) {
  return <div className="flex min-w-0 flex-wrap items-center justify-between gap-2" data-testid="capability-toolbar">
    <EnvironmentScopeTabs {...props} />
    <div className="flex items-center gap-2 empty:hidden">{reset && props.current === 'preview' && <PreviewDataReset key={reset.capability} {...reset} />}{actions}</div>
  </div>
}

export function EnvironmentScopeTabs({ current, onSelect, envs }: { envs: Environment[]; current?: string; onSelect: (id: string) => void }) {
  const lang = useLang()
  const labels = lang === 'zh' ? ['生产环境', '预览环境'] : ['Production', 'Preview']
  return <Segmented size="sm" aria-label={lang === 'zh' ? '能力资源环境' : 'Capability resource scope'} value={current ?? envs[0]?.id ?? ''} onChange={onSelect}
    options={envs.map(env => ({ value: env.id, label: labels[env.kind === 'production' ? 0 : 1] }))} />
}

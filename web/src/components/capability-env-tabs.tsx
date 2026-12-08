import type { ReactNode } from 'react'
import type { Environment } from '@/lib/types'
import { pickLang, useLang } from '@/i18n'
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
  const copy = pickLang(lang, {
    zh: { labels: ['生产环境', '预览环境'] as const, aria: '能力资源环境' },
    en: { labels: ['Production', 'Preview'] as const, aria: 'Capability resource scope' },
    ja: { labels: ['本番環境', 'プレビュー環境'] as const, aria: '機能リソースの環境' },
    es: { labels: ['Producción', 'Vista previa'] as const, aria: 'Entorno de recursos de capacidad' },
  })
  return <Segmented size="sm" aria-label={copy.aria} value={current ?? envs[0]?.id ?? ''} onChange={onSelect}
    options={envs.map(env => ({ value: env.id, label: copy.labels[env.kind === 'production' ? 0 : 1] }))} />
}

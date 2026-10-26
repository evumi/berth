import { GitPullRequest, Moon } from 'lucide-react'
import type { Environment } from '@/lib/types'
import { useT } from '@/i18n'
import { Dot } from '@/components/common'
import { envLabel, envTone } from '@/components/preview'
import { tabCls, tabListCls } from '@/components/ui/tabs'

/** Production and the previews of a project as underline tabs (project page, config page). */
export function EnvTabs({ envs, current, onSelect }: { envs: Environment[]; current?: string; onSelect: (id: string) => void }) {
  const t = useT()
  return (
    <div role="tablist" className={tabListCls}>
      {envs.map((e) => {
        const active = e.id === current
        const tone = envTone(e)
        return (
          <button key={e.id} role="tab" aria-selected={active} onClick={() => onSelect(e.id)} className={tabCls(active)}>
            {e.kind === 'production' ? (
              <>
                <Dot tone="ok" />
                {t.project.production}
              </>
            ) : (
              <>
                <GitPullRequest className="text-description" />
                {envLabel(t, e)}
                {e.status === 'sleeping' ? (
                  <>
                    <Moon className="!size-3 text-description" aria-hidden />
                    <span className="sr-only">{t.envStatus.sleeping}</span>
                  </>
                ) : e.status === 'pending_approval' ? (
                  <>
                    <Dot tone={tone} pulse />
                    <span className="sr-only">{t.envStatus.pending_approval}</span>
                  </>
                ) : null}
              </>
            )}
          </button>
        )
      })}
    </div>
  )
}

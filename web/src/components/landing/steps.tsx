import * as React from 'react'
import { Dot } from '@/components/common'
import { cn } from '@/lib/utils'
import { useLandingText } from '@/i18n/landing'
import { DEPLOY_CMD, INSTALL_CMD, stepPipeline, stepTick, stepsFinal, stepsReducer, stepsTimeline, visibleTools, type StepIndex } from './logic'
import { prefersReducedMotion, usePageOrigin, useScript } from './hooks'
import { CopyBtn, Pipeline, Section, SectionTitle, TypedLine } from './parts'

const ruleCls = 'border-t border-border'

export function Steps() {
  const t = useLandingText()
  const { origin } = usePageOrigin()
  const cmds = React.useMemo(
    () => [INSTALL_CMD, `berth login --panel ${origin || 'https://berth.example.com'}`, DEPLOY_CMD, 'claude mcp add berth -- berth mcp'],
    [origin],
  )
  const lengths = cmds.map((c) => c.length)
  const [s, dispatch] = React.useReducer(stepsReducer, undefined, () => stepsFinal(3))
  const { play } = useScript(dispatch)
  const playAll = () => play(stepsTimeline(lengths), { gap: 2500 })
  const playStep = (k: StepIndex) => {
    if (prefersReducedMotion()) {
      play([])
      dispatch({ k: 'begin', step: k })
      dispatch({ k: 'done' })
      dispatch({ k: 'type', n: 999 })
      return
    }
    // The chosen step plays, then all four loop again.
    play(stepsTimeline(lengths, k), { gap: 2500, next: playAll })
  }

  const cmd = cmds[s.step - 1]!
  const tick = stepTick(s)
  const done = s.phase === 2
  const pipe = stepPipeline(tick, done)

  return (
    <Section id="start" onEnter={playAll}>
      <SectionTitle className="mb-6">{t.stepsTitle}</SectionTitle>
      <div className={cn('flex flex-wrap items-stretch gap-x-12 gap-y-6 pt-6', ruleCls)}>
        <div className="flex min-w-0 flex-[4_1_280px] flex-col gap-1">
          {t.steps.map((step, i) => {
            const k = (i + 1) as StepIndex
            const cur = s.step === k
            const finished = k < s.step || (cur && done)
            return (
              <button
                key={k}
                type="button"
                onClick={() => playStep(k)}
                aria-pressed={cur}
                className={cn('grid min-h-[68px] grid-cols-[20px_minmax(0,1fr)_auto] items-center gap-x-3 rounded-md px-3.5 py-2 text-left text-title transition-colors duration-100 hover:bg-fill-weak', cur && 'bg-fill')}
              >
                <span className="font-mono text-sm text-description">{k}</span>
                <span className="min-w-0">
                  <span className="block text-lg font-medium leading-6">{step.title}</span>
                  <span className="block font-desc text-description">{step.sub}</span>
                </span>
                <Dot tone={finished ? 'ok' : cur ? 'progress' : 'neutral'} pulse={cur && !done} />
              </button>
            )
          })}
        </div>

        <div className="flex min-h-[352px] min-w-0 flex-[8_1_520px] flex-col gap-5 rounded-lg border border-border-light bg-surface px-6 py-5 shadow-xs">
          <div className="flex items-start justify-between gap-4">
            <TypedLine text={cmd} typed={s.typed} caret={s.phase === 0} className="pt-[5px] text-md leading-[26px] text-title" />
            <CopyBtn text={cmd} className="shrink-0" />
          </div>
          <div className="flex-1 border-t border-border-light pt-5">
            {s.step === 1 && (
              <div className="animate-reveal">
                <div className="mb-2.5 font-desc text-description">{t.installing}</div>
                <span role="img" aria-label={t.installProgress} className="block h-1.5 max-w-[420px] overflow-hidden rounded-full bg-fill">
                  <span className="ld-bar block h-full rounded-full bg-primary" style={{ transform: `scaleX(${tick / 3})` }} />
                </span>
                {done && (
                  <div className="mt-5 flex animate-reveal items-center gap-2 text-subtitle">
                    <Dot tone="ok" />
                    <span>{t.installedLead}<span className="font-mono text-sm text-title">berth help</span>{t.installedTail}</span>
                  </div>
                )}
              </div>
            )}

            {s.step === 2 && (
              <div className="flex animate-reveal flex-wrap items-start gap-x-8 gap-y-5">
                {tick >= 1 && (
                  <div role="img" aria-label={t.consentAria} className="box-border w-[300px] max-w-full animate-reveal rounded-md border border-border bg-bg p-4">
                    <div className="font-medium text-title">{t.consentTitle}</div>
                    <div className="mb-3 mt-0.5 font-desc text-description">{t.consentSub}</div>
                    <div className="flex justify-between gap-3 border-t border-border-light py-2"><span className="font-mono text-sm text-title">acme</span><span className="font-desc text-subtitle">{t.roleOwner}</span></div>
                    <div className="flex justify-between gap-3 border-y border-border-light py-2"><span className="font-mono text-sm text-title">side-project</span><span className="font-desc text-subtitle">{t.roleMember}</span></div>
                    <div className="mt-3 flex min-h-9 items-center">
                      {tick === 1 ? (
                        <span className="inline-flex min-h-9 items-center rounded-full bg-primary px-[18px] font-medium text-on-primary">{t.allow}</span>
                      ) : (
                        <span className="inline-flex animate-reveal items-center gap-2 text-subtitle"><Dot tone="ok" />{t.allowed}</span>
                      )}
                    </div>
                  </div>
                )}
                {tick >= 3 && (
                  <div className="flex animate-reveal items-center gap-2 pt-1 text-subtitle"><Dot tone="ok" />{t.loggedIn}</div>
                )}
              </div>
            )}

            {s.step === 3 && (
              <div className="animate-reveal">
                <div className="min-h-[72px]">
                  {t.buildLogs.slice(0, tick).map((line) => (
                    <div key={line} className="animate-reveal font-mono text-sm leading-6 text-subtitle">{line}</div>
                  ))}
                </div>
                <Pipeline done={pipe.done} running={pipe.running} names={t.segNames} className="mt-3 max-w-[520px]" />
                {done && (
                  <div className="mt-5 flex animate-reveal items-center gap-2 text-subtitle"><Dot tone="ok" />{t.liveExit}</div>
                )}
              </div>
            )}

            {s.step === 4 && (
              <div className="animate-reveal">
                <div className="flex min-h-[88px] flex-wrap content-start gap-2">
                  {visibleTools(tick).map((tool) => (
                    <span key={tool.name} className="inline-flex animate-reveal items-center gap-2 rounded-sm bg-fill px-3 py-2.5 font-mono text-sm text-title">
                      <span className={cn('size-2.5 rounded-[2px]', tool.writes ? 'ld-swatch-write' : 'ld-swatch-read')} />
                      {tool.name}
                    </span>
                  ))}
                </div>
                {done && (
                  <div className="mt-3 flex animate-reveal items-center gap-2 text-subtitle"><Dot tone="ok" />{t.sixTools}</div>
                )}
              </div>
            )}
          </div>
        </div>
      </div>
    </Section>
  )
}

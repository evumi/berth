import * as React from 'react'
import { Button } from '@/components/ui/button'
import { Dot } from '@/components/common'
import { cn } from '@/lib/utils'
import { useLandingText } from '@/i18n/landing'
import { DEPLOY_CMD, ENTRIES, ENTRY_META, INSTALL_CMD, heroFinal, heroFresh, heroReducer, heroTimeline, type EntryKey } from './logic'
import { prefersReducedMotion, useScript } from './hooks'
import { CopyBtn, Pipeline, TypedLine, linkCls } from './parts'

const cmdLen = DEPLOY_CMD.length

export function Hero() {
  const t = useLandingText()
  const [s, dispatch] = React.useReducer(heroReducer, undefined, () => (prefersReducedMotion() ? heroFinal() : heroFresh()))
  const { play } = useScript(dispatch)

  const playAll = React.useCallback((delay = 0) => play(heroTimeline(ENTRIES, cmdLen, { delay, all: true }), { gap: 3000 }), [play])
  // A clicked clause plays that entry, then the full loop takes over again.
  const playOne = (key: EntryKey) => {
    if (!prefersReducedMotion()) play(heroTimeline([key], cmdLen, { all: false }), { gap: 2500, next: () => playAll(0) })
  }

  // The hero loops from mount; without motion it shows its final state.
  React.useEffect(() => {
    if (!prefersReducedMotion()) playAll(900)
  }, [playAll])

  const a = s.active
  const ph = s.phase
  const waiting = ph === 'input' || ph === 'send' || ph === 'check'
  const building = ph === 'build'
  const lit = !a || ph === 'check' || ph === 'build' || ph === 'live'
  const col = (key: EntryKey) => ({ on: a === key, muted: !!a && a !== key, drop: a === key && ph === 'send' })
  const webBusy = a === 'web' && ph !== 'live'
  const dep = waiting ? t.waitingRequest : s.depId || ENTRY_META.mcp.dep

  return (
    <section id="top" aria-label={t.heroAria} className="mx-auto max-w-[1200px] px-4 pt-10 sm:px-8">
      <h1 className="ld-sr">{t.h1}</h1>
      <div className="border-y border-border">
        <div className="ld-cols border-b border-border-light">
          <div className="ld-col px-6 py-5">
            <p className="m-0 mb-1.5 font-mono text-sm text-description">{t.heroLabel}</p>
            <p className="m-0 font-desc text-lg leading-[26px] text-subtitle">{t.heroLead}</p>
          </div>
          <div className="ld-span2 flex flex-wrap items-center justify-between gap-x-5 gap-y-3 py-5 pl-6">
            <div className="flex flex-wrap items-center gap-x-5 gap-y-3">
              <div className="flex items-center justify-between gap-3 rounded-sm border border-input bg-surface py-1.5 pl-4 pr-1.5">
                <code className="min-w-0 font-mono text-base text-title [overflow-wrap:anywhere]">{INSTALL_CMD}</code>
                <CopyBtn text={INSTALL_CMD} className="shrink-0" />
              </div>
              <div className="flex flex-wrap items-center gap-x-5 gap-y-2">
                <Button asChild variant="primary" size="lg" className="min-h-11 px-5">
                  <a href="/docs/cli/install">{t.readDocs}</a>
                </Button>
                <a href="/llms.txt" className={cn(linkCls, 'inline-flex min-h-11 items-center font-mono text-sm')}>llms.txt</a>
              </div>
            </div>
          </div>
        </div>

        <div className="ld-cols">
          <Column
            on={col('web').on}
            muted={col('web').muted}
            drop={col('web').drop}
            clause={t.clauseWeb}
            aria={t.playWeb}
            label={t.labelWeb}
            onPlay={() => playOne('web')}
          >
            <div className="flex items-center justify-between gap-3">
              <div className="min-w-0">
                <div className="text-lg font-medium leading-6 text-title">web</div>
                <div className="font-mono text-xs text-description">main · 0123abc</div>
              </div>
              <span className="inline-flex items-center gap-2 text-subtitle"><Dot tone="ok" />{t.running}</span>
            </div>
            <div>
              <Button
                type="button"
                variant="primary"
                size="lg"
                loading={webBusy}
                onClick={() => playOne('web')}
                className="min-h-11 px-[22px] disabled:bg-primary disabled:text-on-primary"
              >
                {webBusy ? t.deploying : t.deploy}
              </Button>
            </div>
          </Column>

          <Column
            on={col('cli').on}
            muted={col('cli').muted}
            drop={col('cli').drop}
            clause={t.clauseCli}
            aria={t.playCli}
            label={t.labelCli}
            onPlay={() => playOne('cli')}
          >
            <TypedLine text={DEPLOY_CMD} typed={s.typed} caret={a === 'cli' && ph === 'input'} className="text-base leading-6 text-title" />
          </Column>

          <Column
            on={col('mcp').on}
            muted={col('mcp').muted}
            drop={col('mcp').drop}
            clause={t.clauseMcp}
            aria={t.playMcp}
            label={t.labelMcp}
            onPlay={() => playOne('mcp')}
          >
            <p className="m-0 font-desc text-md leading-6 text-title">{t.mcpPrompt}</p>
            {s.mcpCall && (
              <div className="animate-reveal">
                <div className="mb-1 font-mono text-xs text-description">{t.toolCall} berth_deploy</div>
                <pre className="m-0 whitespace-pre-wrap font-mono text-sm leading-[22px] text-title [overflow-wrap:anywhere]">{'{ "service": "svc_web",\n  "env": "env_prod",\n  "ref": "0123abc" }'}</pre>
              </div>
            )}
          </Column>
        </div>

        <div className="ld-srow ld-srow-strong items-center">
          <span className="font-desc text-description">{t.rowRequest}</span>
          <span className={cn('ld-lit font-mono text-base leading-[22px] [overflow-wrap:anywhere]', lit ? 'text-title' : 'text-description')}>
            POST /api/v1/orgs/org_acme/services/svc_web/deployments
          </span>
          <span className="flex flex-wrap gap-x-5 gap-y-1.5 text-subtitle">
            <span className="inline-flex items-center gap-2"><Dot tone={s.scopeOk ? 'ok' : 'neutral'} className="ld-lit" />{t.permission} <span className="font-mono">deploy</span></span>
            <span className="inline-flex items-center gap-2"><Dot tone={s.roleOk ? 'ok' : 'neutral'} className="ld-lit" />{t.role} <span className="font-mono">member</span></span>
          </span>
        </div>

        <div className="ld-srow items-start">
          <span className="font-desc text-description">{t.rowDeployment}</span>
          <span className="flex min-w-0 items-start gap-4">
            <span className="w-[76px] flex-none whitespace-nowrap font-mono text-base text-title">{dep}</span>
            <Pipeline done={s.seg} running={building} names={t.segNames} className="min-w-0 max-w-[560px] flex-1" barClassName="mt-[7px]" />
          </span>
          <span className="inline-flex items-center gap-2 text-subtitle">
            <Dot tone={waiting ? 'neutral' : building ? 'progress' : 'ok'} pulse={building} />
            {waiting ? t.notStarted : building ? t.deploying : t.live}
          </span>
        </div>

        <div className="ld-srow ld-srow-2 items-center">
          <span className="font-desc text-description">{t.rowInstances}</span>
          <span className="flex flex-wrap items-center gap-1.5">
            {[0, 1, 2].map((i) => (
              <span key={i} className={cn('size-3.5 rounded-[3px] transition-colors duration-200', i < s.inst ? 'bg-primary' : 'ld-swatch-read')} />
            ))}
            <span className="ml-2.5 font-mono text-xs text-description">{t.instancesSwitched(s.inst)}</span>
          </span>
        </div>

        <div className="ld-srow ld-srow-2 items-start">
          <span className="font-desc leading-8 text-description">{t.rowAudit}</span>
          <div className="min-h-24">
            {s.audit.map((key) => (
              <div key={key} className="ld-arow animate-reveal">
                <span className="font-mono text-sm text-description">{ENTRY_META[key].time}</span>
                <span className="text-title">mira</span>
                <span className="ld-wide text-subtitle">{t.auditVia[key]}</span>
                <span className="ld-wide font-mono text-sm text-title">{t.auditWhat(ENTRY_META[key].dep)}</span>
                <span className="ld-wide inline-flex items-center gap-2 text-subtitle"><Dot tone="ok" />{t.live}</span>
              </div>
            ))}
          </div>
        </div>
      </div>
    </section>
  )
}

/** One entry's column: the headline clause (a button that plays that entry), its label, its body and its line. */
function Column({ on, muted, drop, clause, aria, label, onPlay, children }: { on: boolean; muted: boolean; drop: boolean; clause: string; aria: string; label: string; onPlay: () => void; children: React.ReactNode }) {
  return (
    <div className={cn('ld-col flex min-h-[344px] flex-col px-6 pt-6', on && 'bg-fill-weak')}>
      <button type="button" onClick={onPlay} aria-label={aria} className={cn('ld-clause', muted ? 'text-[var(--ld-head-muted)]' : 'text-title')}>
        {clause}
      </button>
      <span className={cn('ld-lit mt-2 font-mono text-xs', on ? 'text-title' : 'text-description')}>{label}</span>
      <div className="flex flex-1 flex-col gap-4 pt-7">{children}</div>
      <div className="relative h-11" aria-hidden>
        <span className="absolute inset-y-0 left-[3px] w-px bg-border" />
        {drop && <span className="ld-drop absolute -top-1 left-0 size-[7px] rounded-full bg-accent" />}
      </div>
    </div>
  )
}

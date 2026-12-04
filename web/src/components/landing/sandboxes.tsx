import * as React from 'react'
import { Dot } from '@/components/common'
import { cn } from '@/lib/utils'
import { useLandingText } from '@/i18n/landing'
import {
  SANDBOX_COMMANDS,
  SANDBOX_MODES,
  SANDBOX_PROBES,
  sandboxFinal,
  sandboxReducer,
  sandboxTimeline,
  type SandboxMode,
} from './logic'
import { prefersReducedMotion, useScript } from './hooks'
import { CopyBtn, Pipeline, Section, SectionTitle, Seg, TypedLine, linkCls } from './parts'

const gateMark = 'absolute top-[13px] h-[18px] w-px bg-description'
const TRACK_PCT = [0, 18, 48, 76, 100] as const

export function Sandboxes() {
  const t = useLandingText()
  const [s, dispatch] = React.useReducer(sandboxReducer, undefined, () => sandboxFinal('allowlist'))
  const { play } = useScript(dispatch)

  const playAll = React.useCallback(() => {
    if (!prefersReducedMotion()) play(sandboxTimeline(SANDBOX_MODES), { gap: 3600 })
  }, [play])

  const playMode = React.useCallback(
    (mode: SandboxMode) => {
      if (prefersReducedMotion()) {
        play([])
        const fin = sandboxFinal(mode)
        dispatch({ k: 'start', mode })
        dispatch({ k: 'type', n: fin.typed })
        dispatch({ k: 'stage', n: 4 })
        dispatch({ k: 'redact' })
        dispatch({ k: 'probe-show', n: fin.shown })
        fin.pos.forEach((p, i) => {
          dispatch({ k: 'probe-pos', i, n: p })
          dispatch({ k: 'probe-done', i })
        })
        return
      }
      play(sandboxTimeline([mode]), { gap: 3600, next: playAll })
    },
    [play, playAll],
  )

  const cmd = SANDBOX_COMMANDS[s.mode]
  const probes = SANDBOX_PROBES[s.mode]
  const locked = s.stage >= 1
  const execDone = s.stage >= 2
  const settled = s.stage >= 4

  return (
    <Section id="sandboxes" onEnter={playAll}>
      <SectionTitle className="mb-2">{t.sbxTitle}</SectionTitle>

      <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-3 pb-5">
        <p className="m-0 max-w-[700px] font-desc text-lg leading-[26px] text-description">{t.sbxLead}</p>
        <Seg<SandboxMode>
          aria-label={t.sbxModesAria}
          value={s.mode}
          onChange={playMode}
          options={SANDBOX_MODES.map((m) => ({ value: m, label: t.sbxModes[m] }))}
        />
      </div>

      <div className="ld-sbx-grid border-t border-border pt-6">
        {/* Left stage: live CLI command, lifecycle bar, and gVisor containment chamber */}
        <div className="flex min-w-0 flex-col justify-between gap-5 rounded-lg border border-border-light bg-surface px-6 py-5 shadow-xs">
          <div className="flex items-start justify-between gap-4">
            <TypedLine text={cmd} typed={s.typed} caret={s.stage === 0} className="pt-[4px] text-sm leading-6 text-title" />
            <CopyBtn text={cmd} className="shrink-0" />
          </div>

          <Pipeline
            done={s.stage}
            running={s.stage > 0 && s.stage < 4}
            names={t.sbxSteps}
            className="max-w-[520px]"
          />

          {/* Nested worker node -> gVisor runsc containment frame */}
          <div className="rounded-md border border-dashed border-border bg-bg p-4">
            <div className="mb-3 flex flex-wrap items-center justify-between gap-2 font-mono text-xs text-description">
              <span>{t.sbxNodeLabel}</span>
              <span className="rounded-xs bg-fill px-2 py-0.5 text-subtitle">{t.sbxIdleRam}</span>
            </div>

            <div
              data-locked={locked ? 'true' : 'false'}
              className="ld-sbx-chamber rounded-md border border-border bg-surface p-3.5"
            >
              <div className="flex flex-wrap items-center justify-between gap-2 border-b border-border-light pb-2.5">
                <span className="inline-flex items-center gap-2 font-mono text-sm font-medium text-title">
                  <Dot tone={locked ? 'ok' : 'neutral'} pulse={s.stage === 1 || s.stage === 2} />
                  {t.sbxChamberTitle}
                </span>
                <span className="font-mono text-xs text-description">{t.sbxChamberMeta}</span>
              </div>

              <div className="mt-3 min-h-[76px] space-y-1.5 font-mono text-xs leading-5">
                {locked && (
                  <div className="animate-reveal text-subtitle">
                    <span className="text-description">$ </span>
                    {s.mode === 'preview'
                      ? 'python3 -m http.server 8080'
                      : 'python3 /home/user/solve.py'}
                  </div>
                )}
                {execDone && (
                  <div className="animate-reveal text-title">
                    {s.mode === 'preview'
                      ? 'https://8f2a9c10-8080.acme.preview.berth.dev'
                      : 'Linux 4.19.0-gvisor · uid=1000(user)'}
                  </div>
                )}
                {execDone && (
                  <div className="animate-reveal flex flex-wrap items-center gap-2 text-subtitle">
                    <span>
                      {t.sbxEnvLine}=
                      <span
                        data-masked={s.redacted ? 'true' : 'false'}
                        className={cn(
                          'ld-sbx-redact rounded-xs px-1',
                          s.redacted ? 'bg-fill font-medium text-title' : 'text-description',
                        )}
                      >
                        {s.redacted ? '***' : 'sk_live_9f2a…'}
                      </span>
                    </span>
                    {s.redacted && (
                      <span className="animate-reveal font-desc text-xs text-description">
                        · {t.sbxRedactedBadge}
                      </span>
                    )}
                  </div>
                )}
              </div>

              {/* Idle TTL countdown hairline bar */}
              <div className="mt-3 border-t border-border-light pt-2.5">
                <div className="mb-1.5 flex items-center justify-between gap-2 font-desc text-xs text-description">
                  <span>{t.sbxTtlLabel}</span>
                  <span className="font-mono tabular-nums text-subtitle">
                    {settled ? '00:00' : s.stage >= 3 ? '04:12' : '05:00'}
                  </span>
                </div>
                <span className="block h-1 overflow-hidden rounded-full bg-fill" aria-hidden>
                  <span
                    className="ld-bar block h-full rounded-full bg-primary"
                    style={{ transform: `scaleX(${s.stage === 0 ? 0 : s.stage === 1 ? 1 : s.stage === 2 ? 0.85 : s.stage === 3 ? 0.45 : 0.12})` }}
                  />
                </span>
              </div>
            </div>
          </div>
        </div>

        {/* Right stage: animated network & preview boundary tracks (same motion grammar as McpGates) */}
        <div className="flex min-w-0 flex-col justify-between rounded-lg border border-border-light bg-surface px-5 py-5 shadow-xs">
          <div>
            <div className="ld-sbx-probe-row min-h-[54px] border-b border-border pb-2 font-desc text-xs text-description">
              <span>{t.colCall}</span>
              <span className="block px-1">
                <span className="relative block h-8">
                  <BoundaryMark at="18%" label={t.sbxBoundaryWall} />
                  <BoundaryMark at="48%" label={t.sbxBoundaryProxy} />
                  <BoundaryMark at="76%" label={t.sbxBoundaryEdge} />
                  <span className="absolute right-0 top-1.5 font-desc text-[11px] text-description">{t.sbxBoundaryDst}</span>
                </span>
              </span>
              <span>{t.colResult}</span>
            </div>

            <div className="min-h-[168px]">
              {probes.map((row, i) => {
                const active = i < s.shown
                const pos = active ? (s.pos[i] ?? 0) : 0
                const done = active && !!s.done[i]
                const kind = done ? row.kind : 'moving'
                const pct = TRACK_PCT[pos] ?? 0
                return (
                  <div
                    key={`${s.mode}-${row.target}`}
                    className={cn(
                      'ld-sbx-probe-row min-h-[54px] border-b border-border-light transition-opacity duration-200',
                      active ? 'opacity-100' : 'opacity-35',
                    )}
                  >
                    <span className="ld-lit truncate font-mono text-xs text-title" title={row.target}>
                      {row.target}
                    </span>
                    <span aria-hidden className="block overflow-hidden px-1">
                      <span className="ld-track">
                        <span className="absolute inset-x-0 top-[22px] h-px bg-border" />
                        <span className={cn(gateMark, 'left-[18%]')} />
                        <span className={cn(gateMark, 'left-[48%]')} />
                        <span className={cn(gateMark, 'left-[76%]')} />
                        <span className="absolute -right-[3px] top-[19px] size-1.5 rounded-[1px] bg-description" />
                        {active && (
                          <span className="ld-glide" style={{ transform: `translateX(${pct}%)` }}>
                            <span className="ld-gdot" data-kind={kind} />
                          </span>
                        )}
                      </span>
                    </span>
                    <span className={cn('ld-lit text-xs', row.kind === 'pass' ? 'font-medium text-title' : 'text-subtitle')}>
                      {done ? t.sbxVerdict[row.verdict] : ''}
                    </span>
                  </div>
                )
              })}
            </div>
          </div>

          <div className="mt-4 flex flex-wrap gap-x-5 gap-y-1.5 pt-2 font-desc text-xs text-description">
            <span className="inline-flex items-center gap-2">
              <span className="size-2 rounded-full bg-success" aria-hidden />
              {t.legendReach}
            </span>
            <span className="inline-flex items-center gap-2">
              <span className="box-border size-2.5 rounded-[2px] border-2 border-danger" aria-hidden />
              {t.legendStop}
            </span>
          </div>
        </div>
      </div>

      {/* Bottom hairline spec bar + docs link */}
      <div className="mt-6 flex flex-wrap items-center justify-between gap-x-6 gap-y-3 border-y border-y-border-light border-t-border py-3.5">
        <div className="flex flex-wrap items-center gap-x-5 gap-y-2 font-mono text-xs text-subtitle">
          {t.sbxSpecs.map((spec) => (
            <span key={spec} className="inline-flex items-center gap-2">
              <Dot tone="ok" />
              {spec}
            </span>
          ))}
        </div>
        <a href="/docs/apps/sandboxes" className={cn(linkCls, 'inline-flex min-h-11 items-center')}>
          {t.sbxGuide}
        </a>
      </div>
    </Section>
  )
}

function BoundaryMark({ at, label }: { at: string; label: string }) {
  return (
    <span className="absolute top-1.5 -translate-x-1/2 whitespace-nowrap font-desc text-[11px] text-description" style={{ left: at }}>
      {label}
    </span>
  )
}

import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { ArrowRight } from 'lucide-react'
import { Dot } from '@/components/common'
import { useLandingText } from '@/i18n/landing'
import { cn } from '@/lib/utils'
import {
  CLOUD_COMPUTE_COMMANDS,
  CLOUD_COMPUTE_MODES,
  CLOUD_TRACKS,
  cloudComputeFinal,
  cloudComputeReducer,
  cloudComputeTimeline,
  type CloudComputeMode,
} from './logic'
import { prefersReducedMotion, useScript } from './hooks'
import { CopyBtn, Pipeline, Section, SectionTitle, Seg, TypedLine, linkCls } from './parts'

const stopMark = 'absolute top-[13px] h-[18px] w-px bg-description'
const TRACK_PCT = [0, 14, 42, 70, 100] as const

const RUNNER_BLOCKS = [
  `jobs:
  unit-tests:
    # Tier 0a: $0 free static gVisor sandbox
    runs-on: [self-hosted, berth]
    steps:
      - uses: actions/checkout@v4
      - run: go test ./...`,
  `  docker-e2e:
    # Tier 0b -> Tier 1 warm VM -> Tier 2 burst VM
    runs-on: [self-hosted, berth, docker]
    steps:
      - uses: actions/checkout@v4
      - run: docker compose up --abort-on-container-exit`,
] as const

const CLOUD_BLOCKS = [
  `# 1. Register sealed credentials & elastic pool
berth cloud provider-create --name vultr-nrt \\
  --kind vultr --credentials-file ./vultr.json
berth cloud provider-validate --provider cpr_example`,
  `# 2. Provision on demand or engage kill switch
berth cloud machine-provision --pool-id mpl_example
berth cloud kill-switch-set --paused true`,
] as const

export function CloudCompute() {
  const t = useLandingText()
  const [s, dispatch] = React.useReducer(cloudComputeReducer, undefined, () => cloudComputeFinal('runner'))
  const { play } = useScript(dispatch)

  const playAll = React.useCallback(() => {
    if (!prefersReducedMotion()) play(cloudComputeTimeline(CLOUD_COMPUTE_MODES), { gap: 3600 })
  }, [play])

  const playMode = React.useCallback(
    (mode: CloudComputeMode) => {
      if (prefersReducedMotion()) {
        play([])
        const fin = cloudComputeFinal(mode)
        const rows = CLOUD_TRACKS[mode]
        dispatch({ k: 'start', mode })
        dispatch({ k: 'type', n: fin.typed })
        dispatch({ k: 'stage', n: 4 })
        rows.forEach((r, i) => {
          dispatch({ k: 'row-show', n: i + 1, block: r.snippetBlock })
          dispatch({ k: 'row-pos', i, n: r.stop, probeCard: r.cardIndex })
          dispatch({ k: 'row-done', i, card: r.cardIndex })
        })
        return
      }
      play(cloudComputeTimeline([mode]), { gap: 3600, next: playAll })
    },
    [play, playAll],
  )

  const isRunner = s.mode === 'runner'
  const cmd = CLOUD_COMPUTE_COMMANDS[s.mode]
  const rows = CLOUD_TRACKS[s.mode]
  const blocks = isRunner ? RUNNER_BLOCKS : CLOUD_BLOCKS
  const fullSnippet = blocks.join('\n\n')
  const marks = isRunner ? t.cloudRunnerMarks : t.cloudPoolMarks
  const steps = isRunner ? t.cloudRunnerSteps : t.cloudPoolSteps
  const meterScale =
    s.stage === 0 ? 0.08 : s.stage === 1 ? 0.34 : s.stage === 2 ? 0.68 : s.stage === 3 ? 0.88 : 1
  const meterReadout = isRunner
    ? s.stage >= 4
      ? '2/3 $0'
      : s.stage >= 3
        ? '1/2 $0'
        : s.stage >= 2
          ? '1/1 $0'
          : 'Tier 0'
    : s.stage >= 4
      ? '00:00 · 0 leak'
      : s.stage >= 3
        ? '54:12'
        : s.stage >= 2
          ? '58:40'
          : '00:00'

  const cardState = (idx: number): 'idle' | 'probing' | 'active' | 'blocked' => {
    if (s.activeCard === idx) {
      if (!isRunner && idx === 2) return 'blocked'
      return 'active'
    }
    if (s.probingCard === idx) return 'probing'
    return 'idle'
  }

  return (
    <Section id="cloud-compute" onEnter={playAll}>
      <div className="mb-2 font-mono text-xs tracking-[0.04em] text-description">
        {t.cloudEyebrow}
      </div>
      <SectionTitle className="mb-2">{t.cloudTitle}</SectionTitle>

      <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-3 pb-5">
        <p className="m-0 max-w-[700px] font-desc text-lg leading-[26px] text-description">
          {t.cloudLead}
        </p>
        <Seg<CloudComputeMode>
          aria-label={t.cloudModesAria}
          value={s.mode}
          onChange={playMode}
          options={CLOUD_COMPUTE_MODES.map((m) => ({ value: m, label: t.cloudModes[m] }))}
        />
      </div>

      <div className="ld-cc-grid border-t border-border pt-6">
        {/* Left stage: live typed trigger, animated pipeline, and reactive tier / pool cards */}
        <div className="flex min-w-0 flex-col justify-between gap-4 rounded-lg border border-border-light bg-surface px-6 py-5 shadow-xs">
          <div className="flex items-start justify-between gap-4">
            <TypedLine
              text={cmd}
              typed={s.typed}
              caret={s.stage === 0}
              className="pt-[4px] text-sm leading-6 text-title"
            />
            <CopyBtn text={cmd} className="shrink-0" />
          </div>

          <Pipeline
            done={s.stage}
            running={s.stage > 0 && s.stage < 4}
            names={steps}
            className="max-w-[540px]"
          />

          {isRunner ? (
            <div className="grid gap-2.5 sm:grid-cols-2">
              {t.cloudRunnerTiers.map((item, idx) => {
                const state = cardState(idx)
                const isActive = state === 'active'
                const isProbing = state === 'probing'
                return (
                  <div
                    key={item.tier}
                    data-state={state}
                    className="ld-cc-card flex flex-col gap-1.5 rounded-md border border-border-light bg-bg p-3.5"
                  >
                    <div className="flex items-center justify-between gap-2">
                      <span className="inline-flex items-center gap-1.5 font-mono text-xs font-medium text-title">
                        <Dot
                          tone={isActive ? 'ok' : isProbing ? 'warn' : 'neutral'}
                          pulse={isActive || isProbing}
                        />
                        {idx + 1}. {item.tier}
                      </span>
                      <span
                        className={cn(
                          'rounded-full px-2 py-0.5 font-mono text-[11px] font-medium',
                          idx < 2
                            ? 'bg-success-bg text-success-fg'
                            : idx === 2
                              ? 'bg-fill text-title'
                              : 'bg-fill-weak text-subtitle',
                        )}
                      >
                        {item.cost}
                      </span>
                    </div>
                    <div className="text-sm font-medium text-title">{item.label}</div>
                    <div className="font-desc text-xs leading-5 text-description">{item.detail}</div>
                  </div>
                )
              })}
            </div>
          ) : (
            <div className="flex flex-col gap-2.5">
              {t.cloudPoolItems.map((item, idx) => {
                const state = cardState(idx)
                const isActive = state === 'active'
                const isBlocked = state === 'blocked'
                const isProbing = state === 'probing'
                return (
                  <div
                    key={item.badge}
                    data-state={state}
                    className="ld-cc-card rounded-md border border-border-light bg-bg px-4 py-3"
                  >
                    <div className="flex flex-wrap items-center gap-2">
                      <Dot
                        tone={isBlocked ? 'danger' : isActive ? 'ok' : isProbing ? 'warn' : 'neutral'}
                        pulse={isActive || isProbing || isBlocked}
                      />
                      <span className="rounded bg-fill px-2 py-0.5 font-mono text-[11px] font-medium text-title">
                        {item.badge}
                      </span>
                      <span className="text-sm font-medium text-title">{item.title}</span>
                    </div>
                    <p className="m-0 mt-1.5 font-desc text-xs leading-5 text-description">
                      {item.meta}
                    </p>
                  </div>
                )
              })}
            </div>
          )}

          {/* Live hairline cost / reclaim meter */}
          <div className="border-t border-border-light pt-3">
            <div className="mb-1.5 flex items-center justify-between gap-2 font-desc text-xs text-description">
              <span>{isRunner ? t.cloudMeterRunnerLabel : t.cloudMeterCloudLabel}</span>
              <span className="font-mono tabular-nums text-subtitle">{meterReadout}</span>
            </div>
            <span className="block h-1 overflow-hidden rounded-full bg-fill" aria-hidden>
              <span
                className="ld-bar block h-full rounded-full bg-primary"
                style={{ transform: `scaleX(${meterScale})` }}
              />
            </span>
          </div>
        </div>

        {/* Right stage: gliding cost-waterfall / VM-lifecycle tracks + synced snippet + links */}
        <div className="flex min-w-0 flex-col justify-between gap-4 rounded-lg border border-border-light bg-surface px-5 py-5 shadow-xs">
          {/* Gliding tracks (same motion grammar as Sandboxes and McpGates) */}
          <div>
            <div className="ld-cc-track-row min-h-[40px] border-b border-border pb-1.5 font-desc text-xs text-description">
              <span>{t.cloudTrackColJob}</span>
              <span className="block px-1">
                <span className="relative block h-6">
                  <TrackMark at="14%" label={marks[0] ?? ''} />
                  <TrackMark at="42%" label={marks[1] ?? ''} />
                  <TrackMark at="70%" label={marks[2] ?? ''} />
                  <span className="absolute right-0 top-0.5 font-desc text-[11px] text-description">
                    {marks[3] ?? ''}
                  </span>
                </span>
              </span>
              <span className="text-right">{t.cloudTrackColResult}</span>
            </div>

            <div className="min-h-[138px]">
              {rows.map((row, i) => {
                const active = i < s.shown
                const pos = active ? (s.pos[i] ?? 0) : 0
                const done = active && !!s.done[i]
                const kind = done ? row.kind : 'moving'
                const pct = TRACK_PCT[pos] ?? 0
                return (
                  <div
                    key={`${s.mode}-${row.target}`}
                    className={cn(
                      'ld-cc-track-row min-h-[46px] border-b border-border-light transition-opacity duration-200',
                      active ? 'opacity-100' : 'opacity-35',
                    )}
                  >
                    <span className="ld-lit truncate font-mono text-xs text-title" title={row.target}>
                      {row.target}
                    </span>
                    <span aria-hidden className="block overflow-hidden px-1">
                      <span className="ld-track">
                        <span className="absolute inset-x-0 top-[22px] h-px bg-border" />
                        <span className={cn(stopMark, 'left-[14%]')} />
                        <span className={cn(stopMark, 'left-[42%]')} />
                        <span className={cn(stopMark, 'left-[70%]')} />
                        <span className="absolute -right-[3px] top-[19px] size-1.5 rounded-[1px] bg-description" />
                        {active && (
                          <span className="ld-glide" style={{ transform: `translateX(${pct}%)` }}>
                            <span className="ld-gdot" data-kind={kind} />
                          </span>
                        )}
                      </span>
                    </span>
                    <span
                      className={cn(
                        'ld-lit truncate text-right font-mono text-[11px]',
                        done && row.kind === 'pass' ? 'font-medium text-title' : 'text-subtitle',
                      )}
                    >
                      {done ? t.cloudTrackVerdict[row.verdict] : ''}
                    </span>
                  </div>
                )
              })}
            </div>
          </div>

          {/* Synced copyable workflow / CLI snippet */}
          <div className="min-w-0">
            <div className="flex items-center justify-between gap-3 border-b border-border-light pb-2.5">
              <span className="font-mono text-xs font-medium text-title">
                {isRunner ? t.cloudSnippetRunnerTitle : t.cloudSnippetCloudTitle}
              </span>
              <CopyBtn text={fullSnippet} className="shrink-0" />
            </div>
            <div className="mt-2.5 overflow-x-auto rounded-md bg-bg py-2.5 font-mono text-[11.5px] leading-[1.55] text-title">
              {blocks.map((block, idx) => (
                <pre
                  key={`${s.mode}-${idx}`}
                  data-active={s.activeBlock === idx ? 'true' : 'false'}
                  className={cn(
                    'ld-cc-block m-0 px-3 py-1.5',
                    idx > 0 && 'mt-1',
                    s.activeBlock >= 0 && s.activeBlock !== idx && 'opacity-70',
                  )}
                >
                  <code>{block}</code>
                </pre>
              ))}
            </div>
          </div>

          <div className="flex flex-wrap items-center gap-x-5 gap-y-2 border-t border-border-light pt-3">
            <a
              href="/docs/platform/cloud-compute"
              className={cn(linkCls, 'inline-flex min-h-10 items-center gap-1.5 text-sm')}
            >
              <span>{t.cloudDocsLink}</span>
              <ArrowRight className="size-3.5" strokeWidth={1.8} aria-hidden />
            </a>
            <a
              href="/docs/platform/github-runners"
              className={cn(linkCls, 'inline-flex min-h-10 items-center gap-1.5 text-sm')}
            >
              <span>{t.runnerDocsLink}</span>
              <ArrowRight className="size-3.5" strokeWidth={1.8} aria-hidden />
            </a>
            <Link
              to="/console"
              className={cn(linkCls, 'inline-flex min-h-10 items-center gap-1.5 text-sm text-subtitle hover:text-title')}
            >
              <span>{t.cloudConsoleLink}</span>
              <ArrowRight className="size-3.5" strokeWidth={1.8} aria-hidden />
            </Link>
          </div>
        </div>
      </div>

      {/* Bottom hairline spec bar */}
      <div className="mt-6 flex flex-wrap items-center justify-between gap-x-6 gap-y-3 border-y border-y-border-light border-t-border py-3.5">
        <div className="flex flex-wrap items-center gap-x-5 gap-y-2 font-mono text-xs text-subtitle">
          {t.cloudSpecs.map((spec) => (
            <span key={spec} className="inline-flex items-center gap-2">
              <Dot tone="ok" />
              {spec}
            </span>
          ))}
        </div>
        <Link to="/console" className={cn(linkCls, 'inline-flex min-h-11 items-center gap-1.5')}>
          <span>{t.cloudConsoleLink}</span>
          <ArrowRight className="size-3.5" strokeWidth={1.8} aria-hidden />
        </Link>
      </div>
    </Section>
  )
}

function TrackMark({ at, label }: { at: string; label: string }) {
  return (
    <span
      className="absolute top-0.5 -translate-x-1/2 whitespace-nowrap font-desc text-[11px] text-description"
      style={{ left: at }}
    >
      {label}
    </span>
  )
}

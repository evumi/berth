import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { ArrowRight } from 'lucide-react'
import { cn } from '@/lib/utils'
import { useLandingText } from '@/i18n/landing'
import { END_COMMANDS, HAS_RELEASE_VERSION, RELEASE_VERSION, endChips, endFinal, endTimeline, type EndState, type OsKey, type PatchEvent } from './logic'
import { prefersReducedMotion, useScript } from './hooks'
import { CopyBtn, Section, Seg, TypedLine } from './parts'

const reduce = (s: EndState, e: PatchEvent<EndState>): EndState => ({ ...s, ...e.patch })

export function Closing({ total }: { total: number | null }) {
  const t = useLandingText()
  const [s, dispatch] = React.useReducer(reduce, undefined, () => endFinal('mac'))
  const { play } = useScript(dispatch)
  const cmd = END_COMMANDS[s.os]
  const setOs = (os: OsKey) => {
    if (prefersReducedMotion()) {
      play([])
      dispatch({ patch: endFinal(os) })
    } else play(endTimeline(os), { gap: 5000 })
  }
  const word = (k: number) => cn('transition-colors duration-200', s.stage >= k ? 'text-title' : 'text-[var(--ld-head-muted)]')

  const tiles = [
    { href: '/docs/commands', title: t.tileCli, sub: total ? t.tileCliSub(total) : t.tileCliSubBare },
    { href: '/docs/mcp/connect', title: t.tileMcp, sub: t.tileMcpSub },
    { href: '/benchmark', title: t.tileBench, sub: t.tileBenchSub, isRoute: true },
    { href: '/llms.txt', title: t.tileLlms, sub: t.tileLlmsSub, mono: true },
    { href: 'https://github.com/evumi/berth', title: t.tileGithub, sub: t.tileGithubSub, external: true },
  ]

  return (
    <Section id="install" wrapClassName="pt-32" className="border-t border-border pt-10" onEnter={() => play(endTimeline('mac'), { gap: 5000 })}>
      <div className="flex flex-wrap items-end justify-between gap-x-8 gap-y-4">
        <h2 className="m-0 text-[clamp(32px,4vw,52px)] font-medium leading-[1.15] tracking-[-0.02em]">
          {t.endWords.map((w, i) => (
            <span key={i} className={word(i + 1)}>{w}</span>
          ))}
        </h2>
        <Seg<OsKey>
          aria-label={t.osAria}
          value={s.os}
          onChange={setOs}
          options={[
            { value: 'mac', label: 'macOS' },
            { value: 'linux', label: 'Linux' },
            { value: 'win', label: 'Windows' },
          ]}
        />
      </div>
      <div className="mt-8 flex min-h-[72px] flex-wrap items-center justify-between gap-x-6 gap-y-4 border-y border-border-light py-5">
        <TypedLine text={cmd} typed={s.typed} caret={s.stage === 0} large className="min-w-0 flex-[1_1_420px] text-[clamp(15px,1.7vw,22px)] leading-normal text-title" />
        <CopyBtn text={cmd} primary className="shrink-0" />
      </div>
      <div className="mt-4 flex min-h-11 flex-wrap items-center gap-x-3 gap-y-2">
        <span className="font-desc text-description">{t.nextLabel}</span>
        {endChips(s.stage).map((chip) => (
          <a key={chip} href="#start" className="inline-flex min-h-11 animate-reveal items-center rounded-sm bg-fill px-3 font-mono text-sm text-title no-underline transition-colors duration-100 hover:bg-fill-medium">{chip}</a>
        ))}
        <span className="ml-auto font-desc text-description">
          {s.os === 'mac' ? '' : HAS_RELEASE_VERSION ? t.versionNotePinned(RELEASE_VERSION) : t.versionNote}
        </span>
      </div>
      <nav aria-label={t.moreAria} className="mt-14 grid grid-cols-[repeat(auto-fit,minmax(190px,1fr))] gap-x-6">
        {tiles.map((tile) => {
          const inner = (
            <>
              <span className={cn('flex items-center justify-between gap-3 text-xl font-medium leading-[26px]', tile.mono && 'font-mono text-[17px]')}>
                {tile.title}
                <ArrowRight className="size-[18px]" strokeWidth={1.8} aria-hidden />
              </span>
              <span className="mt-1 block font-desc text-description">{tile.sub}</span>
            </>
          )
          const cls = 'block rounded-xs border-t border-border px-2 pb-6 pt-5 text-title no-underline transition-colors duration-100 hover:bg-fill-weak'
          if (tile.isRoute) {
            return (
              <Link key={tile.title} to="/benchmark" className={cls}>
                {inner}
              </Link>
            )
          }
          return (
            <a
              key={tile.title}
              href={tile.href}
              {...(tile.external ? { rel: 'noreferrer' } : {})}
              className={cls}
            >
              {inner}
            </a>
          )
        })}
      </nav>
    </Section>
  )
}

import * as React from 'react'
import { Logo } from '@/components/common'
import { LANG_META, SUPPORTED_LANGS, setLang, useLang } from '@/i18n'
import { useLandingText } from '@/i18n/landing'
import { cn } from '@/lib/utils'
import './landing.css'
import { AnnounceContext, useReducedMotion } from './hooks'
import { SiteHeader } from './site-header'
import { Hero } from './hero'
import { Steps } from './steps'
import { Llms } from './llms'
import { McpGates } from './mcp'
import { Sandboxes } from './sandboxes'
import { CloudCompute } from './cloud-compute'
import { CommandMap, useCommandsData } from './command-map'
import { TemplatesTeaser } from './templates-teaser'
import { Closing } from './closing'

export default function Landing() {
  const t = useLandingText()
  const lang = useLang()
  const reduced = useReducedMotion()
  const commands = useCommandsData()
  const [live, setLive] = React.useState('')
  const flip = React.useRef(false)
  // The zero-width character makes a repeated message count as a change, so it is announced again.
  const announce = React.useCallback((message: string) => {
    flip.current = !flip.current
    setLive(flip.current ? message : `${message}​`)
  }, [])
  const armed = !reduced && typeof IntersectionObserver !== 'undefined'
  const total = commands.status === 'ready' ? commands.data.total : null

  return (
    <AnnounceContext.Provider value={announce}>
      <div className={cn('ld min-h-dvh bg-bg text-base text-body', armed && 'ld-armed')} data-lang={lang}>
        <SiteHeader active="home" />

        <main>
          <Hero />
          <Steps />
          <Llms />
          <McpGates />
          <Sandboxes />
          <CloudCompute />
          <CommandMap state={commands} />
          <TemplatesTeaser />
          <Closing total={total} />
        </main>

        <footer className="mx-auto flex max-w-[1200px] flex-wrap items-center justify-between gap-x-6 gap-y-3 px-4 pb-10 pt-8 sm:px-8">
          <span className="inline-flex items-center gap-2.5 text-subtitle">
            <Logo className="size-5" />
            <span className="font-desc">{t.footTag}</span>
          </span>
          <span className="inline-flex flex-wrap items-center gap-x-6 gap-y-1">
            <a href="https://github.com/evumi/berth" target="_blank" rel="noreferrer" className="inline-flex min-h-11 items-center rounded-xs text-subtitle hover:text-title">
              {t.footGithub}
            </a>
            <a href="https://github.com/evumi/berth/issues" target="_blank" rel="noreferrer" className="inline-flex min-h-11 items-center rounded-xs text-subtitle hover:text-title">
              {t.footIssues}
            </a>
            <span role="group" aria-label={t.langLabel} className="inline-flex flex-wrap items-center gap-4">
              {SUPPORTED_LANGS.map((l) => (
                <button
                  key={l}
                  type="button"
                  aria-pressed={lang === l}
                  onClick={() => setLang(l)}
                  className={cn('min-h-11 rounded-xs px-1', lang === l ? 'font-medium text-title' : 'text-subtitle hover:text-title')}
                >
                  {LANG_META[l].label}
                </button>
              ))}
            </span>
          </span>
        </footer>
        <div role="status" aria-live="polite" className="ld-sr">{live}</div>
      </div>
    </AnnounceContext.Provider>
  )
}

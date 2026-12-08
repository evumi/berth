import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { Lockup, Logo } from '@/components/common'
import { LangToggle, ThemeToggle } from '@/components/shell'
import { buttonVariants } from '@/components/ui/button'
import { LANG_META, SUPPORTED_LANGS, setLang, useLang } from '@/i18n'
import { useLandingText } from '@/i18n/landing'
import { cn } from '@/lib/utils'
import './landing.css'
import { AnnounceContext, useReducedMotion } from './hooks'
import { Hero } from './hero'
import { Steps } from './steps'
import { Llms } from './llms'
import { McpGates } from './mcp'
import { Sandboxes } from './sandboxes'
import { CommandMap, useCommandsData } from './command-map'
import { Closing } from './closing'

const navLink = 'inline-flex min-h-11 items-center rounded-full px-3 text-subtitle no-underline transition-colors duration-100 hover:bg-fill-weak hover:text-title'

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
        <header className="border-b border-border-light">
          <div className="mx-auto flex min-h-16 max-w-[1200px] flex-wrap items-center justify-between gap-x-4 gap-y-1 px-4 sm:px-8">
            <a href="#top" aria-label="Berth" className="inline-flex min-h-11 items-center rounded-xs no-underline">
              <Lockup className="[&_svg]:size-6" />
            </a>
            <nav aria-label={t.navLabel} className="flex flex-wrap items-center gap-x-1 gap-y-0">
              <a className={navLink} href="#start">{t.navCli}</a>
              <a className={navLink} href="#mcp">{t.navMcp}</a>
              <a className={navLink} href="#sandboxes">{t.navSandboxes}</a>
              <a className={navLink} href="#commands">{t.navCommands}</a>
              <Link to="/benchmark" className={navLink}>{t.navBenchmark}</Link>
              <a className={cn(navLink, 'font-mono text-sm')} href="#llms">llms.txt</a>
              <a className={navLink} href="/docs/cli/install">{t.navDocs}</a>
              <Link to="/console" className={cn(buttonVariants({ variant: 'secondary', size: 'lg' }), 'ml-2 min-h-11 px-4')}>{t.navConsole}</Link>
              <a href="#start" className={cn(buttonVariants({ variant: 'primary', size: 'lg' }), 'ml-1 min-h-11 px-[18px] no-underline')}>{t.navInstall}</a>
              <span className="ml-2 flex items-center gap-2">
                <ThemeToggle className="max-sm:size-11" />
                <LangToggle className="max-sm:size-11" />
              </span>
            </nav>
          </div>
        </header>

        <main>
          <Hero />
          <Steps />
          <Llms />
          <McpGates />
          <Sandboxes />
          <CommandMap state={commands} />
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

import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { Lockup } from './common'
import { LangToggle, ThemeToggle } from './prefs-toggles'

/** A centered card: 404, errors, the no-team screen. */
export function HeroLayout({ children, below }: { children: React.ReactNode; below?: React.ReactNode }) {
  return (
    <div className="relative isolate flex min-h-dvh flex-col overflow-hidden bg-bg">
      <div
        aria-hidden
        className="pointer-events-none absolute inset-x-0 top-0 -z-10 h-[520px] bg-[radial-gradient(60%_70%_at_50%_0%,var(--bg-medium),transparent_75%)]"
      />
      <header className="flex h-16 shrink-0 items-center justify-between gap-3 px-4 sm:px-6">
        <Link to="/" className="rounded-xs" aria-label="Berth">
          <Lockup />
        </Link>
        <div className="flex items-center gap-2">
          <LangToggle />
          <ThemeToggle />
        </div>
      </header>
      <main className="flex flex-1 flex-col items-center px-4 pb-8 pt-6 sm:justify-center sm:pb-16 sm:pt-0">
        <section className="flex w-full max-w-[440px] animate-reveal flex-col items-center rounded-2xl border border-border-light bg-surface px-5 py-7 text-center shadow-hero sm:p-9">
          {children}
        </section>
        {below && <div className="mt-5 max-w-[520px] text-center font-desc text-xs text-description">{below}</div>}
      </main>
    </div>
  )
}

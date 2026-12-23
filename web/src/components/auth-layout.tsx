// The split shell of the signed-out pages.
import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { ArrowUpRight, Check, GitBranch, GitPullRequest, Globe } from 'lucide-react'
import { cn } from '@/lib/utils'
import { useT } from '@/i18n'
import { Lockup } from './common'
import { LangToggle, ThemeToggle } from './prefs-toggles'
import { StatusPill } from './ui/badge'
import { Skeleton } from './ui/feedback'

/** Sign-in and first-run setup while the route loads: the same split shell, the form sketched. */
export function AuthSkeleton() {
  return <AuthShell busy>
    <Skeleton className="h-8 w-48" />
    <Skeleton className="mt-3 h-4 w-60 max-w-full" />
    <Skeleton className="mt-8 h-10 w-full" />
    <Skeleton className="mt-4 h-10 w-full" />
    <Skeleton className="mt-6 h-11 w-full" />
  </AuthShell>
}

const artTimes = ['0:01', '0:38', '0:06', '0:01']

/** The showcase beside the form: one deployment going live and a preview on the side. Wide screens only. */
function AuthArt() {
  const t = useT()
  return (
    <aside aria-hidden className="auth-art m-3 ml-0 hidden flex-col lg:flex">
      <div className="relative flex flex-1 items-center justify-center px-10 pt-16 xl:px-16">
        <div className="relative w-full max-w-[440px]">
          <div className="auth-card rounded-2xl p-5">
            <div className="flex items-center justify-between gap-3">
              <span className="text-sm font-medium text-subtitle">{t.auth.artDeploy}</span>
              <StatusPill tone="live">{t.status.live}</StatusPill>
            </div>
            <div className="mt-3 flex min-w-0 items-center gap-2 font-mono text-[13px] text-title">
              <GitBranch className="size-3.5 shrink-0 text-description" />
              <span>main</span>
              <span className="text-description">·</span>
              <span className="text-description">a3f9c21</span>
              <span className="truncate font-sans text-subtitle">feat: new checkout</span>
            </div>
            <ol className="mt-4 flex flex-col gap-2.5 border-t border-border-light pt-4">
              {t.auth.artSteps.map((step, i) => (
                <li key={step} className="flex items-center gap-2.5 text-sm text-title">
                  <span className="grid size-4 shrink-0 place-items-center rounded-full bg-success text-white">
                    <Check className="size-2.5" strokeWidth={3} />
                  </span>
                  <span className="flex-1 truncate">{step}</span>
                  <span className="font-mono text-xs text-description">{artTimes[i]}</span>
                </li>
              ))}
            </ol>
            <div className="mt-4 flex items-center gap-2 rounded-lg bg-fill-weak px-3 py-2 font-mono text-[13px] text-title">
              <Globe className="size-3.5 shrink-0 text-description" />
              <span className="flex-1 truncate">app.example.com</span>
              <ArrowUpRight className="size-3.5 shrink-0 text-description" />
            </div>
          </div>
          <div className="auth-card absolute -right-6 -top-14 w-[248px] rotate-[2deg] rounded-xl px-4 py-3 xl:-right-12">
            <div className="flex items-center justify-between gap-2">
              <span className="flex items-center gap-1.5 text-xs font-medium text-subtitle">
                <GitPullRequest className="size-3.5" />
                {t.auth.artPreview} · #128
              </span>
              <StatusPill tone="building">{t.status.building}</StatusPill>
            </div>
            <div className="mt-1.5 truncate font-mono text-xs text-description">pr-128.preview.example.com</div>
          </div>
        </div>
      </div>
      <div className="px-10 pb-12 pt-10 xl:px-16">
        <p className="max-w-[520px] text-balance text-[32px]/[40px] font-medium tracking-[-0.02em] text-title">{t.auth.artHeadline}</p>
        <p className="mt-3 max-w-[480px] text-pretty font-desc text-base text-subtitle">{t.auth.artLede}</p>
      </div>
    </aside>
  )
}

function AuthShell({ children, wide, busy }: { children: React.ReactNode; wide?: boolean; busy?: boolean }) {
  const t = useT()
  return (
    <div className="grid min-h-dvh bg-bg lg:grid-cols-[minmax(0,1fr)_clamp(480px,54%,960px)]" aria-busy={busy || undefined}>
      <div className="flex min-h-dvh min-w-0 flex-col">
        <div className="flex h-16 shrink-0 items-center justify-between gap-3 px-5 sm:px-8 lg:h-[76px] lg:px-12">
          {/* Signed out, "/" is the public landing page. */}
          <Link to="/" className="-mx-1 flex min-h-11 items-center rounded-sm px-1 hover:opacity-80">
            <Lockup />
          </Link>
          <div className="flex items-center gap-2">
            <LangToggle />
            <ThemeToggle />
          </div>
        </div>
        <main className="flex flex-1 flex-col px-5 pb-10 pt-4 sm:items-center sm:justify-center sm:px-8 lg:px-12">
          <div className={cn('w-full', !busy && 'animate-reveal', wide ? 'max-w-[520px]' : 'max-w-[380px]')}>{children}</div>
        </main>
        <p className="px-5 pb-6 font-desc text-xs text-description sm:px-8 lg:px-12">{t.app.tagline}</p>
      </div>
      <AuthArt />
    </div>
  )
}

/**
 * Sign-in, registration and first-run setup: the form flat on the left with no card around it,
 * a deployment showcase on the right (wide screens). `wide` for forms with lists (the CLI consent page).
 */
export function AuthLayout({ children, wide }: { children: React.ReactNode; wide?: boolean }) {
  return <AuthShell wide={wide}>{children}</AuthShell>
}

/** "What happens next" steps (setup) and the divider label above them. */
export function Steps({ title, steps }: { title: string; steps: { title: string; body: string }[] }) {
  return (
    <>
      <div className="mb-4 mt-7 flex items-center gap-3 font-desc text-xs text-description before:h-px before:flex-1 before:bg-border after:h-px after:flex-1 after:bg-border">
        {title}
      </div>
      <ol className="flex flex-col gap-3">
        {steps.map((s, i) => (
          <li key={i} className="grid grid-cols-[24px_minmax(0,1fr)] gap-2.5 font-desc text-base text-description">
            <span className="grid size-6 place-items-center rounded-full bg-fill font-sans text-xs font-medium text-subtitle">
              {i + 1}
            </span>
            <div>
              <b className="block font-sans font-medium text-title">{s.title}</b>
              {s.body}
            </div>
          </li>
        ))}
      </ol>
    </>
  )
}

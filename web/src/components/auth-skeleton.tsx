import { Link } from '@tanstack/react-router'
import { Lockup } from './logo'
import { LangToggle, ThemeToggle } from './prefs-toggles'
import { Skeleton } from './ui/skeleton'

/** Lightweight pending skeleton for signed-out routes; keeps AuthArt and Lucide out of root entry. */
export function AuthSkeleton() {
  return (
    <div className="grid min-h-dvh bg-bg lg:grid-cols-[minmax(0,1fr)_clamp(480px,54%,960px)]" aria-busy="true">
      <div className="flex min-h-dvh min-w-0 flex-col">
        <div className="flex h-16 shrink-0 items-center justify-between gap-3 px-5 sm:px-8 lg:h-[76px] lg:px-12">
          <Link to="/" className="-mx-1 flex min-h-11 items-center rounded-sm px-1 hover:opacity-80">
            <Lockup />
          </Link>
          <div className="flex items-center gap-2">
            <LangToggle />
            <ThemeToggle />
          </div>
        </div>
        <main className="flex flex-1 flex-col px-5 pb-10 pt-4 sm:items-center sm:justify-center sm:px-8 lg:px-12">
          <div className="w-full max-w-[380px]">
            <Skeleton className="h-8 w-48" />
            <Skeleton className="mt-3 h-4 w-60 max-w-full" />
            <Skeleton className="mt-8 h-10 w-full" />
            <Skeleton className="mt-4 h-10 w-full" />
            <Skeleton className="mt-6 h-11 w-full" />
          </div>
        </main>
      </div>
      <aside aria-hidden className="auth-art m-3 ml-0 hidden flex-col lg:flex" />
    </div>
  )
}

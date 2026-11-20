import { FullPageSkeleton } from '@/components/shell'

/**
 * "/" is both the landing page and the console's entry: a visitor stays, a signed-in user is sent
 * on, and only the session check can tell which. A skeleton for either would be wrong half the
 * time and flip to the other, so "/" loads on the plain page background instead.
 *
 * `pnpm build` prerenders "/" into the shell every route serves on a hard load, so that shell
 * carries the console skeleton too. This runs before the first paint (an inline script in the
 * root document) and hides the skeleton on "/" only; every console page keeps it.
 */
export const homeBootScript = `(function(){if(location.pathname==='/')document.documentElement.dataset.boot='home'})()`

/** Marks the root for "/" when it is reached in the app rather than loaded (see styles.css). */
export function markHome() {
  if (typeof document !== 'undefined') document.documentElement.dataset.boot = 'home'
}

/** The plain page background "/" shows while it loads. */
export function HomePending() {
  return <div className="home-pending min-h-dvh bg-bg" aria-busy="true" />
}

/** The "/" route's pending view: the console skeleton and the plain background, one hidden by CSS. */
export function RoutePending() {
  return (
    <div className="boot-pending">
      <FullPageSkeleton />
      <HomePending />
    </div>
  )
}

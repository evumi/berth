import * as React from 'react'
import type { TimelineEvent } from './logic'

const QUERY = '(prefers-reduced-motion: reduce)'

export function prefersReducedMotion(): boolean {
  return typeof window !== 'undefined' && !!window.matchMedia?.(QUERY).matches
}

export function useReducedMotion(): boolean {
  return React.useSyncExternalStore(
    (cb) => {
      const m = window.matchMedia?.(QUERY)
      m?.addEventListener('change', cb)
      return () => m?.removeEventListener('change', cb)
    },
    prefersReducedMotion,
    () => false,
  )
}

/**
 * After the last event, wait `gap` ms, then run `next` or, without it, play the same events again.
 * The owner asked for every demo to loop rather than offer a replay button.
 */
export type Loop = { gap: number; next?: () => void }

/**
 * Plays a timeline (a list of {at, e}) with timeouts; a new play cancels the old one. With `loop`
 * it keeps going. Every timer is cleared on unmount.
 */
export function useScript<E>(apply: (e: E) => void) {
  const timers = React.useRef<number[]>([])
  const onVisible = React.useRef<(() => void) | null>(null)
  const applyRef = React.useRef(apply)
  applyRef.current = apply
  const stop = React.useCallback(() => {
    timers.current.forEach((t) => window.clearTimeout(t))
    timers.current = []
    if (onVisible.current) document.removeEventListener('visibilitychange', onVisible.current)
    onVisible.current = null
  }, [])
  const play = React.useCallback(
    function run(events: TimelineEvent<E>[], loop?: Loop) {
      stop()
      for (const ev of events) timers.current.push(window.setTimeout(() => applyRef.current(ev.e), ev.at))
      if (!loop) return
      const end = events.reduce((m, ev) => Math.max(m, ev.at), 0)
      const again = () => (loop.next ? loop.next() : run(events, loop))
      timers.current.push(
        window.setTimeout(() => {
          // A background tab waits here instead of looping for nobody; it picks up when shown.
          if (!document.hidden) return again()
          const resume = () => {
            if (document.hidden) return
            document.removeEventListener('visibilitychange', resume)
            onVisible.current = null
            again()
          }
          onVisible.current = resume
          document.addEventListener('visibilitychange', resume)
        }, end + loop.gap),
      )
    },
    [stop],
  )
  React.useEffect(() => stop, [stop])
  return { play, stop }
}

/** True once the element has scrolled into view; runs `onEnter` once, then stops observing. */
export function useReveal<T extends HTMLElement>(onEnter?: () => void) {
  const ref = React.useRef<T>(null)
  const [seen, setSeen] = React.useState(false)
  const enter = React.useRef(onEnter)
  enter.current = onEnter
  React.useEffect(() => {
    const el = ref.current
    if (!el) return
    if (prefersReducedMotion()) {
      setSeen(true)
      return
    }
    if (typeof IntersectionObserver === 'undefined') {
      setSeen(true)
      enter.current?.()
      return
    }
    const io = new IntersectionObserver(
      (entries) => {
        if (!entries.some((e) => e.isIntersecting)) return
        io.disconnect()
        setSeen(true)
        enter.current?.()
      },
      { rootMargin: '0px 0px -8% 0px' },
    )
    io.observe(el)
    return () => io.disconnect()
  }, [])
  return { ref, seen }
}

/** A polite live region's setter, provided by the page: copy results are announced through it. */
export const AnnounceContext = React.createContext<(message: string) => void>(() => {})
export const useAnnounce = () => React.useContext(AnnounceContext)

export function usePageOrigin(): { origin: string; host: string } {
  return React.useMemo(
    () => (typeof window === 'undefined' ? { origin: '', host: '' } : { origin: window.location.origin, host: window.location.host }),
    [],
  )
}

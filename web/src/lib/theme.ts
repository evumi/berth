import { useSyncExternalStore } from 'react'

export type ThemePref = 'light' | 'dark' | 'system'
const KEY = 'berth_theme'

/** Runs before first paint (inlined in <head>) so there is no light flash in dark mode. */
export const themeBootScript = `(function(){try{var p=localStorage.getItem('${KEY}')||'system';var d=p==='dark'||(p==='system'&&matchMedia('(prefers-color-scheme: dark)').matches);document.documentElement.dataset.theme=d?'dark':'light'}catch(e){}})()`

function read(): ThemePref {
  try {
    const v = localStorage.getItem(KEY)
    if (v === 'light' || v === 'dark' || v === 'system') return v
  } catch {
    // ignore
  }
  return 'system'
}

let pref: ThemePref = typeof window === 'undefined' ? 'system' : read()
const subs = new Set<() => void>()

function apply() {
  if (typeof document === 'undefined') return
  const dark = pref === 'dark' || (pref === 'system' && matchMedia('(prefers-color-scheme: dark)').matches)
  document.documentElement.dataset.theme = dark ? 'dark' : 'light'
}

if (typeof window !== 'undefined') {
  apply()
  matchMedia('(prefers-color-scheme: dark)').addEventListener('change', () => {
    if (pref === 'system') apply()
  })
}

export function setTheme(p: ThemePref) {
  pref = p
  try {
    localStorage.setItem(KEY, p)
  } catch {
    // ignore
  }
  apply()
  subs.forEach((f) => f())
}

/** The scheme in effect, following the <html data-theme> that apply() and the boot script set. */
export function useResolvedTheme(): 'light' | 'dark' {
  return useSyncExternalStore(
    (f) => {
      const mo = new MutationObserver(f)
      mo.observe(document.documentElement, { attributes: true, attributeFilter: ['data-theme'] })
      return () => mo.disconnect()
    },
    () => (document.documentElement.dataset.theme === 'dark' ? 'dark' : 'light'),
    () => 'light' as const,
  )
}

export function useTheme(): ThemePref {
  return useSyncExternalStore(
    (f) => {
      subs.add(f)
      return () => subs.delete(f)
    },
    () => pref,
    () => 'system' as ThemePref,
  )
}

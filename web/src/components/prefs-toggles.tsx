// Theme and language controls. Zero Radix/Lucide imports so landing, docs, sign-in, and root
// error pages never pull the icon chunk or FloatingUI into the initial bundle.
import * as React from 'react'
import { setTheme, useTheme, type ThemePref } from '@/lib/theme'
import { cn } from '@/lib/utils'
import { LANG_META, SUPPORTED_LANGS, setLang, useLang, useT, type Lang } from '@/i18n'

export const ctlCls =
  'grid size-8 shrink-0 place-items-center rounded-full border border-border-light bg-surface text-subtitle shadow-xs transition-colors hover:bg-fill-weak hover:text-title [&_svg]:size-4'

function ThemeIconSvg({ theme }: { theme: ThemePref }) {
  if (theme === 'light') {
    return (
      <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" aria-hidden>
        <circle cx="12" cy="12" r="4" />
        <path d="M12 2v2m0 16v2M4.93 4.93l1.41 1.41m11.32 11.32 1.41 1.41M2 12h2m16 0h2M6.34 17.66l-1.41 1.41M19.07 4.93l-1.41 1.41" />
      </svg>
    )
  }
  if (theme === 'dark') {
    return (
      <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" aria-hidden>
        <path d="M12 3a6 6 0 0 0 9 9 9 9 0 1 1-9-9Z" />
      </svg>
    )
  }
  return (
    <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" aria-hidden>
      <rect width="20" height="14" x="2" y="3" rx="2" />
      <line x1="8" x2="16" y1="21" y2="21" />
      <line x1="12" x2="12" y1="17" y2="21" />
    </svg>
  )
}

function LanguagesSvg() {
  return (
    <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" aria-hidden>
      <path d="m5 8 6 6" />
      <path d="m4 14 6-6 2-3" />
      <path d="M2 5h12" />
      <path d="M7 2h1" />
      <path d="m22 22-5-10-5 10" />
      <path d="M14 18h6" />
    </svg>
  )
}

export function ThemeToggle({ className }: { className?: string }) {
  const t = useT()
  const theme = useTheme()
  return (
    <button
      type="button"
      aria-label={t.common.theme}
      title={`${t.common.theme}: ${theme === 'light' ? t.common.themeLight : theme === 'dark' ? t.common.themeDark : t.common.themeSystem}`}
      onClick={() => setTheme(theme === 'dark' ? 'light' : theme === 'light' ? 'system' : 'dark')}
      className={cn(ctlCls, className)}
    >
      <ThemeIconSvg theme={theme} />
    </button>
  )
}

export function LangToggle({ className }: { className?: string }) {
  const t = useT()
  const lang = useLang()
  const [open, setOpen] = React.useState(false)
  const rootRef = React.useRef<HTMLDivElement>(null)
  const triggerRef = React.useRef<HTMLButtonElement>(null)
  const itemRefs = React.useRef<(HTMLButtonElement | null)[]>([])

  React.useEffect(() => {
    if (!open) return
    const onPointerDown = (e: PointerEvent) => {
      if (rootRef.current && !rootRef.current.contains(e.target as Node)) setOpen(false)
    }
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        setOpen(false)
        triggerRef.current?.focus()
      }
    }
    document.addEventListener('pointerdown', onPointerDown)
    document.addEventListener('keydown', onKeyDown)
    return () => {
      document.removeEventListener('pointerdown', onPointerDown)
      document.removeEventListener('keydown', onKeyDown)
    }
  }, [open])

  React.useEffect(() => {
    if (!open) return
    const idx = Math.max(0, SUPPORTED_LANGS.indexOf(lang))
    itemRefs.current[idx]?.focus()
  }, [open, lang])

  const select = (next: Lang) => {
    setLang(next)
    setOpen(false)
    triggerRef.current?.focus()
  }

  return (
    <div ref={rootRef} className="relative inline-flex">
      <button
        ref={triggerRef}
        type="button"
        aria-haspopup="menu"
        aria-expanded={open}
        aria-label={t.common.languageLabel}
        title={`${t.common.languageLabel}: ${LANG_META[lang].label}`}
        onClick={() => setOpen((v) => !v)}
        className={cn(ctlCls, className)}
      >
        <LanguagesSvg />
      </button>
      {open && (
        <div
          role="menu"
          data-state="open"
          aria-label={t.common.languageLabel}
          onKeyDown={(e) => {
            const cur = itemRefs.current.findIndex((el) => el === document.activeElement)
            if (e.key === 'ArrowDown') {
              e.preventDefault()
              itemRefs.current[(cur + 1) % SUPPORTED_LANGS.length]?.focus()
            } else if (e.key === 'ArrowUp') {
              e.preventDefault()
              itemRefs.current[(cur - 1 + SUPPORTED_LANGS.length) % SUPPORTED_LANGS.length]?.focus()
            } else if (e.key === 'Home') {
              e.preventDefault()
              itemRefs.current[0]?.focus()
            } else if (e.key === 'End') {
              e.preventDefault()
              itemRefs.current[SUPPORTED_LANGS.length - 1]?.focus()
            }
          }}
          className="absolute right-0 top-[calc(100%+6px)] z-50 min-w-40 animate-pop-in rounded-lg bg-surface-medium p-1 shadow-popover ring-[0.5px] ring-border-light"
        >
          {SUPPORTED_LANGS.map((l, idx) => (
            <button
              key={l}
              ref={(el) => { itemRefs.current[idx] = el }}
              type="button"
              role="menuitemradio"
              aria-checked={l === lang}
              onClick={() => select(l)}
              className="relative flex min-h-9 w-full cursor-default select-none items-center gap-2 rounded-md py-2 pl-2 pr-8 text-left text-base text-body outline-none hover:bg-fill-weak focus:bg-fill-weak focus-visible:shadow-none"
            >
              <span>{LANG_META[l].label}</span>
              {l === lang && (
                <span className="absolute right-2.5 inline-flex">
                  <svg viewBox="0 0 16 16" className="size-3.5 text-title" fill="none" aria-hidden>
                    <path d="m3.5 8.5 3 3 6-7" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" />
                  </svg>
                </span>
              )}
            </button>
          ))}
        </div>
      )}
    </div>
  )
}

// Theme and language controls. Their own module: the landing, docs, sign-in and error pages
// use them without the console shell.
import { Languages, Monitor, Moon, Sun, type LucideIcon } from 'lucide-react'
import { setTheme, useTheme, type ThemePref } from '@/lib/theme'
import { cn } from '@/lib/utils'
import { LANG_META, SUPPORTED_LANGS, setLang, useLang, useT, type Lang } from '@/i18n'
import { Menu, MenuContent, MenuRadioGroup, MenuRadioItem, MenuTrigger } from './ui/menu'

const themeIcon: Record<ThemePref, LucideIcon> = { light: Sun, dark: Moon, system: Monitor }
export const ctlCls =
  'grid size-8 shrink-0 place-items-center rounded-full border border-border-light bg-surface text-subtitle shadow-xs transition-colors hover:bg-fill-weak hover:text-title [&_svg]:size-4'

export function ThemeToggle({ className }: { className?: string }) {
  const t = useT()
  const theme = useTheme()
  const ThemeIcon = themeIcon[theme]
  return (
    <button
      type="button"
      aria-label={t.common.theme}
      title={`${t.common.theme}: ${theme === 'light' ? t.common.themeLight : theme === 'dark' ? t.common.themeDark : t.common.themeSystem}`}
      onClick={() => setTheme(theme === 'dark' ? 'light' : theme === 'light' ? 'system' : 'dark')}
      className={cn(ctlCls, className)}
    >
      <ThemeIcon strokeWidth={1.8} />
    </button>
  )
}

export function LangToggle({ className }: { className?: string }) {
  const t = useT()
  const lang = useLang()
  return (
    <Menu>
      <MenuTrigger asChild>
        <button
          type="button"
          aria-label={t.common.languageLabel}
          title={`${t.common.languageLabel}: ${LANG_META[lang].label}`}
          className={cn(ctlCls, className)}
        >
          <Languages strokeWidth={1.8} />
        </button>
      </MenuTrigger>
      <MenuContent align="end" className="min-w-40">
        <MenuRadioGroup value={lang} onValueChange={(v) => setLang(v as Lang)}>
          {SUPPORTED_LANGS.map((l) => (
            <MenuRadioItem key={l} value={l}>
              {LANG_META[l].label}
            </MenuRadioItem>
          ))}
        </MenuRadioGroup>
      </MenuContent>
    </Menu>
  )
}

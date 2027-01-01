import { Box, Container, Layers, Terminal } from 'lucide-react'
import { cn } from '@/lib/utils'

export type SandboxIconKind =
  | 'claude-code'
  | 'codex'
  | 'void'
  | 'alpine'
  | 'debian'
  | 'arch'
  | 'base'
  | 'python'
  | 'node'
  | 'bun'
  | 'go'
  | 'rust'
  | 'custom'
  | 'image'

/** Resolves a visual icon kind from a sandbox's template key or container image reference. */
export function resolveSandboxIconKind(template?: string, image?: string, isCustomTemplate?: boolean): SandboxIconKind {
  const key = (template ?? '').trim().toLowerCase()
  switch (key) {
    case 'bosun-claude-code':
      return 'claude-code'
    case 'bosun-codex':
      return 'codex'
    case 'claude-code':
    case 'codex':
    case 'void':
    case 'alpine':
    case 'debian':
    case 'arch':
    case 'base':
    case 'python':
    case 'node':
    case 'bun':
    case 'go':
    case 'rust':
      return key
  }
  const img = (image ?? '').trim().toLowerCase()
  if (img.includes('claude-code') || img.includes(':claude')) return 'claude-code'
  if (img.includes(':codex') || img.includes('/codex')) return 'codex'
  const repo = img.split('@')[0]!.split(':')[0]!
  const lastSeg = repo.split('/').pop() ?? repo
  if (repo.includes('void-linux') || lastSeg.startsWith('void-')) return 'void'
  if (lastSeg === 'alpine') return 'alpine'
  if (lastSeg === 'debian') return 'debian'
  if (lastSeg === 'archlinux') return 'arch'
  if (lastSeg === 'ubuntu') return 'base'
  if (lastSeg === 'python') return 'python'
  if (lastSeg === 'node') return 'node'
  if (lastSeg === 'bun') return 'bun'
  if (lastSeg === 'golang') return 'go'
  if (lastSeg === 'rust') return 'rust'
  return isCustomTemplate ? 'custom' : 'image'
}

// Explicit hex accents: styles.css resets `--color-*: initial`, so default Tailwind color names compile to nothing.
const ACCENT_BY_KIND: Record<SandboxIconKind, string> = {
  'claude-code': 'text-[#d97706] dark:text-[#fbbf24]',
  codex: 'text-[#059669] dark:text-[#34d399]',
  void: 'text-[#059669] dark:text-[#34d399]',
  alpine: 'text-[#0284c7] dark:text-[#38bdf8]',
  debian: 'text-[#e11d48] dark:text-[#fb7185]',
  arch: 'text-[#0891b2] dark:text-[#22d3ee]',
  base: 'text-[#ea580c] dark:text-[#fb923c]',
  python: 'text-[#2563eb] dark:text-[#60a5fa]',
  node: 'text-[#059669] dark:text-[#34d399]',
  bun: 'text-[#d97706] dark:text-[#fcd34d]',
  go: 'text-[#0891b2] dark:text-[#22d3ee]',
  rust: 'text-[#c2410c] dark:text-[#fb923c]',
  custom: 'text-subtitle',
  image: 'text-subtitle',
}

function Glyph({ kind, className }: { kind: SandboxIconKind; className?: string }) {
  const cls = cn('size-4', className)
  switch (kind) {
    case 'claude-code':
      return (
        <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" className={cls} aria-hidden>
          <path d="M12 3v18M4.2 7.5l15.6 9M19.8 7.5l-15.6 9" />
          <circle cx="12" cy="12" r="2.2" fill="currentColor" stroke="none" />
        </svg>
      )
    case 'codex':
      return (
        <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" className={cls} aria-hidden>
          <path d="M12 2.8 19.8 7.3v9.4L12 21.2l-7.8-4.5V7.3L12 2.8Z" />
          <path d="m9.2 10 2.1 2-2.1 2M12.8 14h2.5" />
        </svg>
      )
    case 'void':
      return (
        <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" className={cls} aria-hidden>
          <path d="M5.6 6.8a8.5 8.5 0 0 1 13.7 2.2" />
          <path d="M18.4 17.2a8.5 8.5 0 0 1-13.7-2.2" />
          <circle cx="12" cy="12" r="2.6" fill="currentColor" stroke="none" />
        </svg>
      )
    case 'alpine':
      return (
        <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" className={cls} aria-hidden>
          <path d="m3 17 5.5-8.5 4.2 6.2 2.8-3.8L21 17H3Z" />
        </svg>
      )
    case 'debian':
      return (
        <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" className={cls} aria-hidden>
          <path d="M12 12a2.2 2.2 0 1 0-2.2-2.2c0 2.5 2 4.4 4.6 4.4 3.2 0 5.6-2.5 5.6-5.7C20 4.8 16.5 2.5 12 2.5 6.8 2.5 3.5 6.6 3.5 11.8c0 5.1 3.7 9 8.8 9.7" />
        </svg>
      )
    case 'arch':
      return (
        <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" className={cls} aria-hidden>
          <path d="M12 3 4.5 20c2.2-1.2 4.2-1.8 5.6-1.9l.5-2.6a1.4 1.4 0 0 1 2.8 0l.5 2.6c1.4.1 3.4.7 5.6 1.9L12 3Z" />
        </svg>
      )
    case 'base':
      return <Terminal className={cls} strokeWidth={1.8} />
    case 'python':
      return (
        <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" className={cls} aria-hidden>
          <path d="M8.5 7.5V6a2.5 2.5 0 0 1 2.5-2.5h2A2.5 2.5 0 0 1 15.5 6v4.5a2 2 0 0 1-2 2h-3a2 2 0 0 0-2 2V18a2.5 2.5 0 0 0 2.5 2.5h2A2.5 2.5 0 0 0 15.5 18v-1.5" />
          <path d="M8.5 15.5H6A2.5 2.5 0 0 1 3.5 13v-2A2.5 2.5 0 0 1 6 8.5h4.5" />
          <path d="M15.5 8.5H18A2.5 2.5 0 0 1 20.5 11v2a2.5 2.5 0 0 1-2.5 2.5h-4.5" />
        </svg>
      )
    case 'node':
      return (
        <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" className={cls} aria-hidden>
          <path d="M12 3 19.5 7.3v9.4L12 21l-7.5-4.3V7.3L12 3Z" />
          <path d="M9.5 15V9.2l5 5.6V9" />
        </svg>
      )
    case 'bun':
      return (
        <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" className={cls} aria-hidden>
          <path d="M12 4.5c4.7 0 8.5 3.1 8.5 7.2 0 4-3.8 7.3-8.5 7.3s-8.5-3.3-8.5-7.3c0-4.1 3.8-7.2 8.5-7.2Z" />
          <circle cx="9.2" cy="11.5" r="0.9" fill="currentColor" stroke="none" />
          <circle cx="14.8" cy="11.5" r="0.9" fill="currentColor" stroke="none" />
          <path d="M10.5 14.3c.9.7 2.1.7 3 0" />
        </svg>
      )
    case 'go':
      return (
        <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" className={cls} aria-hidden>
          <path d="M3.5 9.5h4.5M2.5 12.5h4.5M4.5 15.5h3.5" />
          <path d="M14.5 9.5a3.5 3.5 0 1 0 3.5 3.5h-2.5" />
          <circle cx="19" cy="12.5" r="2.5" />
        </svg>
      )
    case 'rust':
      return (
        <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" className={cls} aria-hidden>
          <circle cx="12" cy="12" r="7.5" />
          <path d="M9.5 15.5v-7h3.2a2.1 2.1 0 0 1 0 4.2H9.5m3.3 0 2.2 2.8" />
        </svg>
      )
    case 'custom':
      return <Layers className={cls} strokeWidth={1.8} />
    case 'image':
      return <Container className={cls} strokeWidth={1.8} />
    default:
      return <Box className={cls} strokeWidth={1.8} />
  }
}

/** Framed brand/runtime icon tile for sandbox rows, detail headers, and launcher items. */
export function SandboxTemplateIcon({
  template,
  image,
  isCustomTemplate,
  size = 'md',
  className,
}: {
  template?: string
  image?: string
  isCustomTemplate?: boolean
  size?: 'sm' | 'md' | 'lg'
  className?: string
}) {
  const kind = resolveSandboxIconKind(template, image, isCustomTemplate)
  const boxCls =
    size === 'lg'
      ? 'size-11 rounded-xl [&_svg]:size-5'
      : size === 'sm'
        ? 'size-7 rounded-md [&_svg]:size-3.5'
        : 'size-9 rounded-lg [&_svg]:size-4'
  return (
    <span
      className={cn(
        'grid shrink-0 place-items-center border border-border-light bg-fill-weak/80 shadow-[inset_0_1px_0_rgba(255,255,255,0.06)]',
        boxCls,
        ACCENT_BY_KIND[kind],
        className,
      )}
    >
      <Glyph kind={kind} />
    </span>
  )
}

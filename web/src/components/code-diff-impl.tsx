// Lazy chunk: the diff view from @pierre/diffs (diffs.com), highlighted by the same Highlights
// engine and theme as the code editor. Imported only through components/code-diff.tsx.
import * as React from 'react'
import { MultiFileDiff } from '@pierre/diffs/react'
import { preloadHighlighter, registerCustomTheme } from '@pierre/diffs'
import { BERTH_THEME_NAME, berthTheme } from '@/lib/highlight/theme'
import { useResolvedTheme } from '@/lib/theme'
import type { EngineLang } from '@/lib/highlight/types'

registerCustomTheme(BERTH_THEME_NAME, () => Promise.resolve(berthTheme), 'zed')

/**
 * Must resolve before the first render (code-diff.tsx awaits it, after the engine): a FileDiff
 * that mounts while the shared highlighter is still loading stays empty.
 */
export function prepare(): Promise<void> {
  return preloadHighlighter({ themes: [BERTH_THEME_NAME], langs: ['json', 'yaml', 'bash', 'typescript', 'javascript', 'text'], preferredHighlighter: 'highlights' })
}

// Custom properties inherit into the diff's shadow root: fonts and colours from our tokens.
// Removed lines red-tinted, added green-tinted, the changed words in a stronger tint; the
// gutter carries a red (dashed) or green bar; a side with no line shows Pierre's hatching.
const vars = {
  '--diffs-font-family': 'var(--font-code)',
  '--diffs-header-font-family': 'var(--font-description)',
  '--diffs-font-size': '13px',
  '--diffs-line-height': '22px',
  '--diffs-tab-size': '2',
  '--diffs-font-features': '"liga" 0, "calt" 0',
  '--diffs-addition-color-override': 'var(--success)',
  '--diffs-deletion-color-override': 'var(--danger)',
  // Line tints are Pierre's own mix of the background with these colours (about 10%).
  '--diffs-bg-addition-emphasis-override': 'color-mix(in oklab, var(--success) 28%, transparent)',
  '--diffs-bg-deletion-emphasis-override': 'color-mix(in oklab, var(--danger) 24%, transparent)',
  '--diffs-fg-number-addition-override': 'var(--success-fg)',
  '--diffs-fg-number-deletion-override': 'var(--danger-fg)',
  '--diffs-fg-number-override': 'var(--hl-gutter)',
  '--diffs-bg-context-override': 'var(--hl-bg)',
  '--diffs-bg-context-gutter-override': 'var(--hl-bg)',
  '--diffs-bg-separator-override': 'var(--hl-panel)',
  '--diffs-bg-buffer-override': 'var(--fill-medium)',
  '--diffs-bg-selection-override': 'var(--hl-selection)',
} as React.CSSProperties

// Pierre dashes the removed-line bar against the tinted line colour; dash it against nothing so
// it reads as a dotted red bar beside the solid green one. (Goes in a nonce'd <style>.)
const BARS_CSS = `[data-indicators=bars] [data-line-type=change-deletion][data-column-number]::before {
  background-image: linear-gradient(0deg, transparent 50%, var(--diffs-deletion-base) 50%);
}`

export default function CodeDiffImpl({
  before,
  after,
  language,
  layout,
  wrap,
}: {
  before: string
  after: string
  language: EngineLang | 'text'
  layout: 'split' | 'unified'
  wrap: boolean
}) {
  const themeType = useResolvedTheme()
  const options = React.useMemo(
    () => ({
      theme: BERTH_THEME_NAME,
      themeType,
      preferredHighlighter: 'highlights' as const,
      diffStyle: layout,
      disableFileHeader: true,
      overflow: wrap ? ('wrap' as const) : ('scroll' as const),
      diffIndicators: 'bars' as const,
      lineDiffType: 'word-alt' as const,
      // 'simple': the line-info separators print fixed English ("2 unmodified lines").
      hunkSeparators: 'simple' as const,
      unsafeCSS: BARS_CSS,
    }),
    [themeType, layout, wrap],
  )
  return (
    <MultiFileDiff
      oldFile={{ name: `before.${language}`, contents: before, lang: language }}
      newFile={{ name: `after.${language}`, contents: after, lang: language }}
      options={options}
      style={vars}
      disableWorkerPool
    />
  )
}

import * as React from 'react'
import { toast } from '@/components/ui/feedback'
import { useDocsText } from '@/i18n/docs'

/** Copies text and shows "Copied" for a moment; a refused copy says so. */
export function useCopy(): { copied: string | null; copy: (key: string, text: string | undefined) => Promise<void> } {
  const t = useDocsText()
  const [copied, setCopied] = React.useState<string | null>(null)
  const timer = React.useRef<ReturnType<typeof setTimeout> | undefined>(undefined)
  React.useEffect(() => () => clearTimeout(timer.current), [])
  const copy = React.useCallback(
    async (key: string, text: string | undefined) => {
      try {
        if (text === undefined) throw new Error('nothing to copy')
        await navigator.clipboard.writeText(text)
      } catch {
        toast(t.copyFailed, 'danger')
        return
      }
      setCopied(key)
      clearTimeout(timer.current)
      timer.current = setTimeout(() => setCopied(null), 1600)
    },
    [t],
  )
  return { copied, copy }
}

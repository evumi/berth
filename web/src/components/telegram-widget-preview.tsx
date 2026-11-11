import * as React from 'react'
import { API_BASE } from '@/lib/api'
import { useResolvedTheme } from '@/lib/theme'
import { useT } from '@/i18n'
import { Segmented } from '@/components/common'

export const WIDGET_SAMPLES = ['deploying', 'live', 'failed', 'firing', 'resolved'] as const
export type WidgetSample = (typeof WIDGET_SAMPLES)[number]

/**
 * An example of the built-in Telegram widget card. The panel renders it with the real template
 * and sample data (GET …/notifications/telegram-preview) as its own document with a sandbox CSP,
 * so the panel's policy never has to admit inline script. The frame reports its height.
 */
export function TelegramWidgetPreview({ org, lang }: { org: string; lang: 'zh' | 'en' }) {
  const t = useT()
  const scheme = useResolvedTheme()
  const [sample, setSample] = React.useState<WidgetSample>('failed')
  const [height, setHeight] = React.useState(220)
  const frame = React.useRef<HTMLIFrameElement>(null)
  const mockDoc = useMockDoc(sample, lang, scheme)

  React.useEffect(() => {
    const onMessage = (e: MessageEvent) => {
      if (e.source !== frame.current?.contentWindow) return
      const h = (e.data as { berthWidgetHeight?: unknown } | null)?.berthWidgetHeight
      if (typeof h === 'number' && Number.isFinite(h)) setHeight(Math.min(600, Math.max(50, Math.ceil(h))))
    }
    window.addEventListener('message', onMessage)
    return () => window.removeEventListener('message', onMessage)
  }, [])

  const src = `${API_BASE}/orgs/${encodeURIComponent(org)}/notifications/telegram-preview?${new URLSearchParams({ sample, lang, scheme })}`
  return (
    <div className="flex flex-col gap-2">
      <Segmented
        size="sm"
        value={sample}
        onChange={setSample}
        aria-label={t.notify.previewSample}
        options={WIDGET_SAMPLES.map((s) => ({ value: s, label: t.notify.previewSamples[s] }))}
      />
      <div className="w-full max-w-[360px] overflow-hidden rounded-2xl border border-border-light">
        <iframe
          ref={frame}
          key={`${sample}-${lang}-${scheme}`}
          title={t.notify.previewTitle}
          sandbox="allow-scripts"
          referrerPolicy="no-referrer"
          {...(mockDoc != null ? { srcDoc: mockDoc } : { src })}
          style={{ height }}
          className="block w-full border-0"
        />
      </div>
      <p className="font-desc text-xs text-description">{t.notify.previewHint}</p>
    </div>
  )
}

/** VITE_MOCK has no panel behind /api: build the same document in the browser instead. */
function useMockDoc(sample: WidgetSample, lang: 'zh' | 'en', scheme: 'light' | 'dark'): string | null {
  const [doc, setDoc] = React.useState<string | null>(null)
  React.useEffect(() => {
    if (import.meta.env.VITE_MOCK !== '1') return
    let live = true
    void import('@/mock/telegram-widget').then((m) => live && setDoc(m.mockWidgetPreview(sample, lang, scheme)))
    return () => {
      live = false
    }
  }, [sample, lang, scheme])
  return import.meta.env.VITE_MOCK === '1' ? (doc ?? '') : null
}

import * as React from 'react'
import { cn } from '@/lib/utils'
import { useLandingText } from '@/i18n/landing'
import { DEPLOY_CMD, DOCS_PATH, LLMS_PATH, excerpt, llmsFinal, llmsPath, llmsTimeline, type LlmsState, type LlmsView, type PatchEvent } from './logic'
import { prefersReducedMotion, usePageOrigin, useScript } from './hooks'
import { Caret, CopyBtn, Section, Seg, SectionTitle } from './parts'

const reduce = (s: LlmsState, e: PatchEvent<LlmsState>): LlmsState => ({ ...s, ...e.patch })

/** First lines of a static file served by the panel; null when it is missing or not plain text. */
async function fetchExcerpt(path: string, lines: number, signal: AbortSignal): Promise<string | null> {
  try {
    const res = await fetch(path, { signal, headers: { Accept: 'text/plain, text/markdown' } })
    if (!res.ok) return null
    return excerpt(await res.text(), lines)
  } catch {
    return null
  }
}

export function Llms() {
  const t = useLandingText()
  const { origin } = usePageOrigin()
  const [s, dispatch] = React.useReducer(reduce, undefined, () => llmsFinal())
  const { play, stop } = useScript(dispatch)
  const [docs, setDocs] = React.useState<string | null>(null)
  const [index, setIndex] = React.useState<string | null>(null)
  const loaded = React.useRef(false)
  const abort = React.useRef<AbortController | null>(null)

  const load = () => {
    if (loaded.current) return
    loaded.current = true
    const ctl = new AbortController()
    abort.current = ctl
    void fetchExcerpt(`${DOCS_PATH}.md`, 14, ctl.signal).then((x) => x && setDocs(x))
    void fetchExcerpt(LLMS_PATH, 16, ctl.signal).then((x) => x && setIndex(x))
  }
  React.useEffect(() => {
    // Without motion nothing scrolls into "play", but the real text should still load.
    if (prefersReducedMotion()) load()
    return () => abort.current?.abort()
  }, [])

  const mdText = docs ?? t.mdFallback.join('\n')
  const indexText = index ?? t.indexFallback(origin).join('\n')
  const loop = () => {
    if (!prefersReducedMotion()) play(llmsTimeline(), { gap: 4000 })
  }
  // A view picked by hand stays for a while, then the loop resumes.
  const pick = (view: LlmsView) => {
    stop()
    dispatch({ patch: { view, path: llmsPath(view), caret: false } })
    if (!prefersReducedMotion()) play([], { gap: 8000, next: loop })
  }
  const copyText = s.view === 'md' ? mdText : s.view === 'llms' ? indexText : origin + DOCS_PATH

  return (
    <Section id="llms" onEnter={() => { load(); loop() }} className="flex flex-wrap items-start gap-x-14 gap-y-8">
      <div className="min-w-0 flex-[4_1_280px]">
        <SectionTitle mono className="mb-3 tracking-[-0.02em]">llms.txt</SectionTitle>
        <p className="m-0 mb-6 font-desc text-lg leading-[26px] text-description">{t.llmsLead}</p>
        <div className="flex flex-wrap items-center gap-2">
          <Seg<LlmsView>
            aria-label={t.viewsAria}
            value={s.view}
            onChange={pick}
            options={[
              { value: 'page', label: t.viewPage },
              { value: 'md', label: '.md' },
              { value: 'llms', label: 'llms.txt' },
            ]}
          />
        </div>
      </div>
      <div className="min-w-0 flex-[8_1_520px]">
        <div className="flex min-h-[60px] items-center justify-between gap-3 border-y border-y-border-light border-t-border">
          <span className="font-mono text-lg leading-[26px] text-title [overflow-wrap:anywhere]">
            <span className="text-description">{origin}</span>
            {s.path}
            {s.caret && <Caret />}
          </span>
          <CopyBtn text={copyText} className="shrink-0" />
        </div>
        <div className="mt-4 box-border min-h-[316px] rounded-lg border border-border-light bg-surface px-6 py-5 shadow-xs">
          {s.view === 'page' && <DocPage />}
          {s.view === 'md' && <Pre text={mdText} />}
          {s.view === 'llms' && <Pre text={indexText} />}
        </div>
      </div>
    </Section>
  )
}

function Pre({ text }: { text: string }) {
  return <pre className="m-0 animate-reveal whitespace-pre-wrap font-mono text-sm leading-[22px] text-title [overflow-wrap:anywhere]">{text}</pre>
}

/** A rendered docs page, as a picture of what the .md is the plain version of. */
function DocPage() {
  const t = useLandingText()
  const row = (label: string, value: string, last?: boolean, first?: boolean) => (
    <div className={cn('grid grid-cols-[96px_minmax(0,1fr)] gap-x-4 border-t py-2.5', first ? 'border-border' : 'border-border-light', last && 'border-b')}>
      <span className="font-desc text-description">{label}</span>
      <span className="font-mono text-sm text-title [overflow-wrap:anywhere]">{value}</span>
    </div>
  )
  return (
    <div className="animate-reveal">
      <div className="font-mono text-2xl font-medium leading-7 text-title">berth deployment create</div>
      <p className="mb-4 mt-1.5 font-desc text-subtitle">{t.docDesc}</p>
      {row(t.docRoute, 'POST /api/v1/orgs/{org}/services/{service}/deployments', false, true)}
      {row(t.docScope, 'deploy')}
      {row(t.docTool, 'berth_deploy', true)}
      <div className="mt-4 inline-flex gap-0.5 rounded-full bg-fill p-[3px]" aria-hidden>
        <span className="rounded-full bg-surface-strong px-3.5 py-1.5 font-medium shadow-xs">CLI</span>
        <span className="px-3.5 py-1.5 text-subtitle">MCP</span>
        <span className="px-3.5 py-1.5 text-subtitle">HTTP</span>
      </div>
      <div className="mt-3 font-mono text-sm leading-[22px] text-title [overflow-wrap:anywhere]"><span className="text-description">$ </span>{DEPLOY_CMD}</div>
    </div>
  )
}

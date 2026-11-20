import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { useQuery } from '@tanstack/react-query'
import { Check, Copy } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { Skeleton } from '@/components/ui/feedback'
import { ErrorState, Segmented } from '@/components/common'
import { useLang } from '@/i18n'
import { useDocsText } from '@/i18n/docs'
import { DocsDataError, docsQueries, llmsPrompt, twinPath, withHost, type Heading } from '@/lib/docs'
import { cn } from '@/lib/utils'
import { useDocsLocation } from './docs-context'
import { useCopy } from './use-copy'
import './docs.css'

export interface PagerLink {
  path: string
  label: string
  mono?: boolean
}

/**
 * One docs page: title and lead, the Page | Markdown toolbar, the content, previous/next, and
 * the "On this page" column with the llms.txt block. `path` is the page's path under /docs;
 * its Markdown twin is that path plus .md (in the viewer's language).
 */
export function DocFrame({
  path,
  crumb,
  title,
  mono,
  lead,
  toc,
  prev,
  next,
  prevLabel,
  nextLabel,
  children,
}: {
  path: string
  crumb: React.ReactNode
  title: string
  mono?: boolean
  lead?: React.ReactNode
  toc: Heading[]
  prev?: PagerLink
  next?: PagerLink
  prevLabel: string
  nextLabel: string
  children: React.ReactNode
}) {
  const t = useDocsText()
  const lang = useLang()
  const { host, protocol, origin } = useDocsLocation()
  const [view, setView] = React.useState<'page' | 'md'>('page')
  const { copied, copy } = useCopy()
  const mdPath = twinPath(path, lang)
  // Loaded up front: the Markdown view needs it, and a copy must run inside the click.
  const md = useQuery(docsQueries.markdown(mdPath))
  const text = md.data === undefined ? undefined : withHost(md.data, host, protocol)

  React.useEffect(() => {
    document.title = `${title} · Berth ${t.docs}`
  }, [title, t.docs])

  return (
    <>
      <main className="min-w-0 max-w-[780px] lg:col-start-2 lg:row-start-1">
        <div className="mb-3 font-desc text-base text-description">{crumb}</div>
        <h1 className={cn('text-balance text-3xl font-medium tracking-[-0.01em] text-title [overflow-wrap:anywhere]', mono && 'font-mono')}>{title}</h1>
        {lead && <p className="mt-3 text-pretty font-desc text-lg text-subtitle [overflow-wrap:anywhere]">{lead}</p>}

        <div className="mt-5 flex flex-wrap items-center justify-between gap-x-4 gap-y-2 border-y border-border py-2">
          <Segmented
            value={view}
            onChange={setView}
            aria-label={t.viewLabel}
            className="max-sm:h-[52px]"
            options={[
              { value: 'page', label: t.viewPage },
              { value: 'md', label: t.viewMarkdown },
            ]}
          />
          <div className="flex flex-wrap items-center gap-x-4 gap-y-1">
            <a href={mdPath} target="_blank" rel="noreferrer" className="inline-flex min-h-11 items-center rounded-sm font-mono text-sm text-subtitle hover:text-title">
              {mdPath}
            </a>
            <Button type="button" variant="primary" size="lg" className="max-sm:h-[52px]" onClick={() => void copy('md', text)}>
              {copied === 'md' ? <Check /> : <Copy />}
              {copied === 'md' ? t.copied : t.copyMarkdown}
            </Button>
          </div>
        </div>

        {view === 'md' ? (
          <MarkdownView state={md} text={text} loading={t.markdownLoading} />
        ) : (
          <div className="mt-8 animate-reveal motion-reduce:animate-none">{children}</div>
        )}

        {(prev || next) && (
          <div className="mt-12 flex flex-wrap justify-between gap-4 border-t border-border-light pt-5">
            {prev ? <PagerItem link={prev} label={prevLabel} /> : <span />}
            {next && <PagerItem link={next} label={nextLabel} end />}
          </div>
        )}
      </main>

      <aside aria-label={t.onThisPage} className="min-w-0 lg:col-start-2 lg:row-start-2 xl:sticky xl:top-6 xl:col-start-3 xl:row-start-1 xl:max-h-[calc(100dvh-3rem)] xl:overflow-y-auto">
        {toc.length > 0 && (
          <nav aria-label={t.onThisPage} className="flex flex-col">
            <div className="pb-1.5 font-desc text-sm text-description">{t.onThisPage}</div>
            {toc.map((h) => (
              <a key={h.id} href={`#${h.id}`} className="flex min-h-9 items-center rounded-xs py-1 text-base text-subtitle hover:text-title max-lg:min-h-11">
                {h.text}
              </a>
            ))}
          </nav>
        )}
        <div className={cn('flex flex-col', toc.length > 0 && 'mt-6 border-t border-border-light pt-4')}>
          <div className="pb-2 font-desc text-sm text-description">{t.llms}</div>
          <Button type="button" variant="secondary" size="lg" className="w-full max-sm:h-11" onClick={() => void copy('prompt', llmsPrompt(t.prompt, origin + mdPath, origin))}>
            {copied === 'prompt' ? <Check /> : <Copy />}
            {copied === 'prompt' ? t.copied : t.copyPrompt}
          </Button>
          {['/llms.txt', '/llms-full.txt'].map((href) => (
            <a key={href} href={href} className="mt-1 flex min-h-11 items-center rounded-xs font-mono text-sm text-subtitle hover:text-title">
              {href}
            </a>
          ))}
        </div>
      </aside>
    </>
  )
}

function MarkdownView({ state, text, loading }: { state: { isPending: boolean; error: unknown; refetch: () => unknown }; text?: string; loading: string }) {
  if (state.error) {
    return (
      <div className="mt-6">
        <ErrorState error={state.error instanceof DocsDataError ? new Error(state.error.url) : state.error} onRetry={() => void state.refetch()} />
      </div>
    )
  }
  if (text === undefined) {
    return (
      <div className="mt-6 flex flex-col gap-3" role="status" aria-label={loading}>
        <Skeleton className="h-5 w-1/3" />
        <Skeleton className="h-5 w-full" />
        <Skeleton className="h-5 w-2/3" />
      </div>
    )
  }
  return (
    <pre className="mt-6 animate-reveal overflow-x-auto whitespace-pre-wrap rounded-lg border border-border-light bg-surface px-5 py-4 font-mono text-sm leading-[22px] text-title shadow-xs [overflow-wrap:anywhere] motion-reduce:animate-none">
      {text}
    </pre>
  )
}

function PagerItem({ link, label, end }: { link: PagerLink; label: string; end?: boolean }) {
  return (
    <Link to="/docs/$" params={{ _splat: link.path }} className={cn('flex min-h-11 min-w-0 flex-col justify-center rounded-sm py-2 text-title hover:text-subtitle', end && 'items-end text-right')}>
      <span className="font-desc text-base text-description">{label}</span>
      <span className={cn('text-base [overflow-wrap:anywhere]', link.mono && 'font-mono text-sm')}>{link.label}</span>
    </Link>
  )
}

import * as React from 'react'
import { useNavigate } from '@tanstack/react-router'
import { CodeBlock } from '@/components/code-block'
import { Segmented } from '@/components/common'
import { fencedLanguage } from '@/lib/highlight/types'
import { parseDocsHref, withHost, type Segment } from '@/lib/docs'
import { useDocsLocation } from './docs-context'
import { DocDiagram } from './docs-diagrams'
import { FlowDiagram } from './docs-flow'
import { SequenceDiagram } from './docs-sequence'
import './docs.css'

/** Splits "a `b` c" into text and code parts, for the one-line labels the i18n text carries. */
export function InlineCode({ text }: { text: string }) {
  return (
    <>
      {text.split('`').map((part, i) =>
        i % 2 ? (
          <code key={i} className="rounded-xs bg-fill-weak px-1.5 py-px font-mono text-sm text-title">
            {part}
          </code>
        ) : (
          part
        ),
      )}
    </>
  )
}

/** Pre-rendered HTML from docsgen (our own content). Links into /docs navigate in the app. */
export function ProseHtml({ html, className }: { html: string; className?: string }) {
  const navigate = useNavigate()
  const { host, protocol } = useDocsLocation()
  const markup = React.useMemo(() => ({ __html: withHost(html, host, protocol) }), [html, host, protocol])
  const onClick = (e: React.MouseEvent<HTMLElement>) => {
    if (e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return
    const a = (e.target as HTMLElement).closest('a')
    const target = a ? parseDocsHref(a.getAttribute('href') ?? '') : null
    if (!target) return
    e.preventDefault()
    void navigate({ to: '/docs/$', params: { _splat: target.path }, hash: target.hash.slice(1) || undefined })
  }
  // The click handler is delegation for links inside injected HTML; the links stay real anchors.
  return <div className={['docs-prose', className].filter(Boolean).join(' ')} onClick={onClick} dangerouslySetInnerHTML={markup} />
}

/** The body of a guide or a command's extra sections: prose, code blocks and tab groups. */
export function DocSegments({ segments }: { segments: Segment[] }) {
  const { host, protocol } = useDocsLocation()
  return (
    <div className="flex flex-col [&>*+*]:mt-4">
      {segments.map((seg, i) => {
        if (seg.kind === 'code') {
          if (seg.lang === 'diagram:sequence') return <SequenceDiagram key={i} source={seg.code ?? ''} />
          if (seg.lang === 'diagram:flow') return <FlowDiagram key={i} source={seg.code ?? ''} />
          if (seg.lang?.startsWith('diagram:')) {
            return <DocDiagram key={i} kind={seg.lang} />
          }
          const language = fencedLanguage(seg.lang)
          const wrap = seg.lang !== 'text' && seg.lang !== 'ascii'
          return <CodeBlock key={i} code={withHost(seg.code ?? '', host, protocol)} language={language} label={seg.lang || undefined} wrap={wrap} />
        }
        if (seg.kind === 'tabs') return <DocTabs key={i} segment={seg} />
        return <ProseHtml key={i} html={seg.html ?? ''} />
      })}
    </div>
  )
}

/** A group of named panes, picked with the app's segmented control. */
function DocTabs({ segment }: { segment: Segment }) {
  const tabs = segment.tabs ?? []
  const [current, setCurrent] = React.useState(0)
  const index = Math.min(current, tabs.length - 1)
  const names = tabs.map((t, i) => ({ value: String(i), label: t.name }))
  if (tabs.length === 0) return null
  return (
    <div className="flex min-w-0 flex-col gap-3">
      <div className="max-w-full overflow-x-auto scrollbar-none">
        <Segmented value={String(index)} onChange={(v) => setCurrent(Number(v))} options={names} aria-label={segment.label} className="max-sm:h-[52px]" />
      </div>
      <div key={index} className="animate-reveal motion-reduce:animate-none">
        <DocSegments segments={tabs[index]!.body} />
      </div>
    </div>
  )
}

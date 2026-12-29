import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { useQuery } from '@tanstack/react-query'
import { Search } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { Callout, EmptyState, Skeleton } from '@/components/ui/feedback'
import { CodeBlock } from '@/components/code-block'
import { ErrorState, Mono, Segmented } from '@/components/common'
import { useLang } from '@/i18n'
import { useDocsText } from '@/i18n/docs'
import { DocsDataError, docsQueries, flatCommands, neighbors, withHost, type CommandDoc, type Heading } from '@/lib/docs'
import { cn } from '@/lib/utils'
import { DocFrame } from './doc-frame'
import { DocSegments, InlineCode, ProseHtml } from './docs-body'
import { useDocsData, useDocsLocation } from './docs-context'

const h2Cls = 'scroll-mt-6 text-2xl font-medium text-title'

export function GuideView({ path }: { path: string }) {
  const t = useDocsText()
  const { guides } = useDocsData()
  const index = guides.guides.findIndex((g) => g.path === path)
  const guide = guides.guides[index]
  // On a direct visit the content arrives after the router looked for the #section, so go there now.
  React.useEffect(() => {
    const id = decodeURIComponent(window.location.hash.slice(1))
    if (id && window.scrollY === 0) document.getElementById(id)?.scrollIntoView()
  }, [path])
  if (!guide) return <DocsNotFound />
  const { prev, next } = neighbors(guides.guides, index)
  const crumb = { start: t.start, mcp: t.mcp, apps: t.apps, platform: t.platform }[guide.section]
  return (
    <DocFrame
      path={path}
      crumb={crumb}
      title={guide.title}
      lead={<span dangerouslySetInnerHTML={{ __html: guide.lead }} className="[&_code]:rounded-xs [&_code]:bg-fill-weak [&_code]:px-1.5 [&_code]:font-mono [&_code]:text-sm [&_code]:text-title" />}
      toc={guide.toc}
      prev={prev && { path: prev.path, label: prev.nav }}
      next={next && { path: next.path, label: next.nav }}
      prevLabel={t.previous}
      nextLabel={t.next}
    >
      <DocSegments segments={guide.body} />
    </DocFrame>
  )
}

export function CommandIndexView() {
  const t = useDocsText()
  const { commands } = useDocsData()
  const toc: Heading[] = [{ id: 'scopes', text: t.scopes }, ...commands.groups.map((g) => ({ id: g.name, text: g.name }))]
  return (
    <DocFrame path="commands" crumb={t.reference} title={t.indexTitle} lead={t.indexLead} toc={toc} prevLabel={t.previous} nextLabel={t.next}>
      <h2 id="scopes" className={h2Cls}>
        {t.scopes}
      </h2>
      <dl className="mt-4 flex flex-col divide-y divide-border-light border-y border-border-light">
        {[
          { label: t.defaultScopes, scopes: commands.scopes.default },
          { label: t.highRiskScopes, scopes: commands.scopes.highRisk },
        ].map((row) => (
          <div key={row.label} className="flex flex-col gap-2 py-3">
            <dt className="font-desc text-base text-description">
              <InlineCode text={row.label} />
            </dt>
            <dd className="flex flex-wrap gap-x-3 gap-y-1 font-mono text-sm text-title">
              {row.scopes.map((s) => (
                <span key={s}>{s}</span>
              ))}
            </dd>
          </div>
        ))}
      </dl>
      {commands.groups.map((g) => (
        <section key={g.name} aria-labelledby={`g-${g.name}`} className="mt-12">
          <div className="flex flex-wrap items-baseline justify-between gap-x-4">
            <h2 id={g.name} className={cn(h2Cls, 'font-mono')}>
              <span id={`g-${g.name}`}>{g.name}</span>
            </h2>
            <span className="font-desc text-base text-description">{t.commandCount(g.commands.length)}</span>
          </div>
          {g.use && <p className="mt-1 font-desc text-base text-description">{g.use}</p>}
          <div className="mt-3 border-t border-border">
            {g.commands.map((c) => (
              <Link
                key={c.slug}
                to="/docs/$"
                params={{ _splat: `commands/${c.slug}` }}
                className="-mx-2 grid gap-x-4 gap-y-0.5 rounded-sm border-b border-border-light px-2 py-3 hover:bg-fill-weak md:grid-cols-[minmax(0,1fr)_minmax(0,1.6fr)_auto] md:items-baseline"
              >
                <span className="font-mono text-sm text-title [overflow-wrap:anywhere]">{c.name}</span>
                <span className="font-mono text-sm text-description [overflow-wrap:anywhere]">
                  {c.method} {c.path}
                </span>
                <span className="font-mono text-sm text-description">{c.scope}</span>
              </Link>
            ))}
          </div>
        </section>
      ))}
    </DocFrame>
  )
}

export function CommandView({ slug }: { slug: string }) {
  const t = useDocsText()
  const lang = useLang()
  const { commands } = useDocsData()
  const flat = React.useMemo(() => flatCommands(commands.groups), [commands])
  const index = flat.findIndex((c) => c.slug === slug)
  // A language switch keeps the page up while the other language loads; another command never borrows it.
  const doc = useQuery({
    ...docsQueries.command(lang, slug),
    enabled: index >= 0,
    placeholderData: (prev, prevQuery) => (prevQuery?.queryKey[3] === slug ? prev : undefined),
  })
  if (index < 0) return <DocsNotFound />
  const entry = flat[index]!
  if (doc.error) {
    return (
      <div className="min-w-0 lg:col-start-2 lg:row-start-1">
        {doc.error instanceof DocsDataError ? (
          <EmptyState icon={Search} title={t.missingTitle} body={t.missingBody} action={<Button variant="secondary" onClick={() => void doc.refetch()}>{t.retry}</Button>} />
        ) : (
          <ErrorState error={doc.error} onRetry={() => void doc.refetch()} />
        )}
      </div>
    )
  }
  if (!doc.data) {
    return (
      <div className="flex min-w-0 flex-col gap-4 lg:col-start-2 lg:row-start-1" aria-hidden>
        <Skeleton className="h-9 w-2/3" />
        <Skeleton className="h-5 w-1/2" />
        <Skeleton className="h-48 w-full rounded-lg" />
      </div>
    )
  }
  const { prev, next } = neighbors(flat, index)
  const d = doc.data
  return (
    <DocFrame
      path={`commands/${slug}`}
      crumb={
        <>
          <Link to="/docs/$" params={{ _splat: 'commands' }} className="rounded-xs hover:text-title">
            {t.reference}
          </Link>
          {entry.name !== d.group && <> / {d.group}</>}
        </>
      }
      title={d.title}
      mono
      lead={d.use}
      toc={d.toc}
      prev={prev && { path: `commands/${prev.slug}`, label: prev.name, mono: true }}
      next={next && { path: `commands/${next.slug}`, label: next.name, mono: true }}
      prevLabel={t.previousCommand}
      nextLabel={t.nextCommand}
    >
      <CommandBody doc={d} />
    </DocFrame>
  )
}

function CommandBody({ doc }: { doc: CommandDoc }) {
  const { host, protocol } = useDocsLocation()
  const [tab, setTab] = React.useState<'cli' | 'mcp' | 'http'>('cli')
  const u = doc.usage
  const tabs = (
    <Segmented
      size="sm"
      value={tab}
      onChange={setTab}
      aria-label={u.label}
      className="max-sm:h-[52px]"
      options={[
        { value: 'cli', label: 'CLI' },
        { value: 'mcp', label: 'MCP' },
        { value: 'http', label: 'HTTP' },
      ]}
    />
  )
  return (
    <div>
      <dl className="flex flex-col">
        {doc.meta.map((m) => (
          <div key={m.key} className="grid gap-x-4 gap-y-1 border-b border-border-light py-3 first:pt-0 sm:grid-cols-[120px_minmax(0,1fr)]">
            <dt className="font-desc text-base text-description">{m.key}</dt>
            <dd className="min-w-0">
              <ProseHtml html={m.html} />
            </dd>
          </div>
        ))}
      </dl>

      <h2 id="usage" className={cn(h2Cls, 'mt-12')}>
        {doc.toc[0]?.text}
      </h2>
      <div className="mt-4">
        {tab === 'cli' && <CodeBlock code={withHost(u.cli, host, protocol)} language="bash" tabs={tabs} wrap />}
        {tab === 'mcp' &&
          (u.mcp ? (
            <CodeBlock
              code={u.mcp}
              language="json"
              tabs={tabs}
              wrap
              note={<p className="px-3.5 pb-1 font-desc text-sm text-description">{u.mcpNote}</p>}
            />
          ) : (
            <div className="flex flex-col gap-3">
              <div className="max-w-full overflow-x-auto">{tabs}</div>
              <Callout tone="info">{u.mcpNote}</Callout>
            </div>
          ))}
        {tab === 'http' && <CodeBlock code={withHost(u.http, host, protocol)} language="text" tabs={tabs} wrap />}
      </div>
      {u.orgNote && <ProseHtml html={u.orgNote} className="mt-3 text-description" />}

      {doc.params && (
        <>
          <h2 id="params" className={cn(h2Cls, 'mt-12')}>
            {doc.params.title}
          </h2>
          <div className="mt-4 border-t border-border">
            <div className="hidden gap-x-4 border-b border-border-light py-2 font-desc text-sm text-description md:grid md:grid-cols-[200px_180px_minmax(0,1fr)]">
              <span>{doc.params.labels.flag}</span>
              <span>{doc.params.labels.where}</span>
              <span>{doc.params.labels.desc}</span>
            </div>
            {doc.params.rows.map((p) => (
              <div key={p.flag} className="grid gap-x-4 gap-y-1 border-b border-border-light py-3 md:grid-cols-[200px_180px_minmax(0,1fr)]">
                <div className="min-w-0 font-mono text-sm text-title [overflow-wrap:anywhere]">
                  {p.flag}
                  {p.required && <span className="ml-2 font-desc text-sm text-description">{doc.params!.labels.required}</span>}
                </div>
                <ProseHtml html={p.where} className="text-description" />
                <div className="min-w-0 font-desc text-base text-subtitle [overflow-wrap:anywhere]">
                  {p.desc}
                  {p.default && (
                    <span className="mt-0.5 block text-description">
                      {doc.params!.labels.default} <Mono>{p.default}</Mono>
                    </span>
                  )}
                </div>
              </div>
            ))}
          </div>
        </>
      )}

      {doc.body.length > 0 && (
        <div className="mt-2">
          <DocSegments segments={doc.body} />
        </div>
      )}
    </div>
  )
}

/** An address under /docs that is not a page. */
export function DocsNotFound() {
  const t = useDocsText()
  return (
    <div className="min-w-0 lg:col-start-2 lg:row-start-1">
      <EmptyState
        icon={Search}
        title={t.notFoundTitle}
        body={t.notFoundBody}
        action={
          <Button asChild variant="secondary">
            <Link to="/docs/$" params={{ _splat: 'commands' }}>
              {t.commandsLink}
            </Link>
          </Button>
        }
      />
    </div>
  )
}

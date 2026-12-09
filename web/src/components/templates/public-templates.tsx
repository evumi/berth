import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { useQuery } from '@tanstack/react-query'
import { Dialog as D } from 'radix-ui'
import {
  ArrowRight,
  ArrowUpRight,
  Check,
  ChevronLeft,
  ChevronRight,
  Copy,
  LayoutGrid,
  List,
  Search,
  X,
} from 'lucide-react'
import { CopyButton, Dot, ErrorState, Logo, Segmented } from '@/components/common'
import { SiteHeader } from '@/components/landing/site-header'
import { useReducedMotion } from '@/components/landing/hooks'
import { linkCls } from '@/components/landing/parts'
import { buttonVariants } from '@/components/ui/button'
import { Skeleton } from '@/components/ui/feedback'
import { LANG_META, SUPPORTED_LANGS, pickLangWithFallback, setLang, useLang } from '@/i18n'
import { usePublicTemplatesText } from '@/i18n/public-templates'
import { q } from '@/lib/queries'
import { resolveCategory, usedCategories, type TemplateCategory } from '@/lib/template-categories'
import type { Template } from '@/lib/types'
import { cn } from '@/lib/utils'
import './public-templates.css'
import {
  DB_DISPLAY_NAME,
  cliInstallCommand,
  countByCategory,
  filterAndSortTemplates,
  mcpInstallCommand,
  templateDatabases,
  templateServiceCount,
  usedDatabaseKinds,
  type DbFilterValue,
  type TemplateSort,
} from './catalog-logic'
import { DB_DOT, TemplateCardIcon, TemplateStackBadges } from './template-parts'

type LayoutMode = 'grid' | 'list'
type CmdMode = 'cli' | 'mcp'

function isSafeHttpUrl(raw: string | undefined): raw is string {
  return Boolean(raw && /^https?:\/\//i.test(raw))
}

async function copyPlainText(text: string): Promise<boolean> {
  try {
    await navigator.clipboard.writeText(text)
    return true
  } catch {
    const ta = document.createElement('textarea')
    ta.value = text
    ta.setAttribute('readonly', '')
    ta.style.position = 'fixed'
    ta.style.opacity = '0'
    document.body.appendChild(ta)
    ta.select()
    let ok = false
    try {
      ok = document.execCommand('copy')
    } catch {
      ok = false
    }
    ta.remove()
    return ok
  }
}

function InlineCmdCopy({ text, copyLabel, copiedLabel }: { text: string; copyLabel: string; copiedLabel: string }) {
  const [done, setDone] = React.useState(false)
  const timer = React.useRef<ReturnType<typeof setTimeout> | null>(null)
  React.useEffect(() => () => { if (timer.current) clearTimeout(timer.current) }, [])

  const onCopy = async () => {
    const ok = await copyPlainText(text)
    if (!ok) return
    setDone(true)
    if (timer.current) clearTimeout(timer.current)
    timer.current = setTimeout(() => setDone(false), 1500)
  }

  return (
    <button
      type="button"
      onClick={onCopy}
      aria-label={done ? copiedLabel : copyLabel}
      className="group/cmd inline-flex max-w-full items-center gap-1.5 rounded-xs border border-border-light bg-fill-weak px-2 py-1 font-mono text-xs text-subtitle transition-colors hover:border-border hover:bg-surface hover:text-title"
    >
      <span className="truncate">$ {text}</span>
      {done ? (
        <Check className="size-3.5 shrink-0 text-success" strokeWidth={2} />
      ) : (
        <Copy className="size-3.5 shrink-0 opacity-60 transition-opacity group-hover/cmd:opacity-100" strokeWidth={1.8} />
      )}
    </button>
  )
}

export default function PublicTemplatesPage({
  selectedSlug,
  onSelectSlug,
}: {
  selectedSlug: string | null
  onSelectSlug: (slug: string | null) => void
}) {
  const t = usePublicTemplatesText()
  const lang = useLang()
  const reduced = useReducedMotion()

  const catalog = useQuery(q.publicTemplates())
  const all = React.useMemo(() => catalog.data ?? [], [catalog.data])
  const categories = React.useMemo(() => usedCategories(all), [all])
  const dbKinds = React.useMemo(() => usedDatabaseKinds(all), [all])

  const [query, setQuery] = React.useState('')
  const [category, setCategory] = React.useState<TemplateCategory | null>(null)
  const [dbFilter, setDbFilter] = React.useState<DbFilterValue>('all')
  const [sort, setSort] = React.useState<TemplateSort>('featured')
  const [layout, setLayout] = React.useState<LayoutMode>('grid')
  const [drawerTab, setDrawerTab] = React.useState<CmdMode>('cli')
  const searchRef = React.useRef<HTMLInputElement>(null)

  const activeCategory = category && categories.includes(category) ? category : null
  const activeDbFilter: DbFilterValue =
    dbFilter === 'all' || dbFilter === 'none' || dbKinds.includes(dbFilter) ? dbFilter : 'all'

  // Compute category pill counts under current search + DB filters so every pill matches its result count.
  const withoutCategory = React.useMemo(
    () =>
      filterAndSortTemplates(all, {
        query,
        category: null,
        db: activeDbFilter,
        sort,
        categoryName: (c) => t.categories[c] ?? c,
      }),
    [all, query, activeDbFilter, sort, t.categories],
  )
  const catCounts = React.useMemo(() => countByCategory(withoutCategory), [withoutCategory])

  const items = React.useMemo(
    () =>
      activeCategory
        ? withoutCategory.filter((tpl) => resolveCategory(tpl) === activeCategory)
        : withoutCategory,
    [withoutCategory, activeCategory],
  )

  const selected = React.useMemo(
    () => (selectedSlug ? all.find((x) => x.id === selectedSlug) ?? null : null),
    [all, selectedSlug],
  )

  // Clear unknown ?t= query values once the catalog resolves.
  React.useEffect(() => {
    if (catalog.isSuccess && selectedSlug && !selected) {
      onSelectSlug(null)
    }
  }, [catalog.isSuccess, selectedSlug, selected, onSelectSlug])

  // Keep the closing template rendered during the 180ms slide-out animation.
  const lastSelectedRef = React.useRef<Template | null>(null)
  if (selected) lastSelectedRef.current = selected
  const drawerTemplate = selected ?? lastSelectedRef.current

  const openDetail = React.useCallback(
    (id: string) => {
      setDrawerTab('cli')
      onSelectSlug(id)
    },
    [onSelectSlug],
  )

  const closeDetail = React.useCallback(() => {
    onSelectSlug(null)
  }, [onSelectSlug])

  const stepDetail = React.useCallback(
    (delta: number) => {
      const pool = items.length > 0 ? items : all
      if (pool.length <= 1 || !selectedSlug) return
      const idx = pool.findIndex((x) => x.id === selectedSlug)
      const base = idx < 0 ? 0 : idx
      const next = pool[(base + delta + pool.length) % pool.length]
      if (next && next.id !== selectedSlug) openDetail(next.id)
    },
    [items, all, selectedSlug, openDetail],
  )

  // "/" focuses search; unmodified Left/Right steps through templates while the drawer is open.
  React.useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.metaKey || e.ctrlKey || e.altKey || e.defaultPrevented) return
      const target = e.target as HTMLElement | null
      const typing =
        target &&
        (target.tagName === 'INPUT' ||
          target.tagName === 'TEXTAREA' ||
          target.tagName === 'SELECT' ||
          target.isContentEditable)
      if (e.key === '/' && !typing && !selected) {
        e.preventDefault()
        searchRef.current?.focus()
        return
      }
      if (selected && !typing) {
        if (e.key === 'ArrowRight') {
          e.preventDefault()
          stepDetail(1)
        } else if (e.key === 'ArrowLeft') {
          e.preventDefault()
          stepDetail(-1)
        }
      }
    }
    document.addEventListener('keydown', onKey)
    return () => document.removeEventListener('keydown', onKey)
  }, [selected, stepDetail])

  const hasFilters = Boolean(query.trim() || activeCategory || activeDbFilter !== 'all')
  const resetFilters = () => {
    setQuery('')
    setCategory(null)
    setDbFilter('all')
  }

  const templateDesc = (tpl: Template) => pickLangWithFallback(lang, tpl.description) || tpl.description.en

  const dbOptions = React.useMemo(
    () => [
      { value: 'all' as DbFilterValue, label: t.dbAll },
      ...dbKinds.map((k) => ({
        value: k as DbFilterValue,
        label: <span className="font-mono text-xs">{DB_DISPLAY_NAME[k]}</span>,
      })),
      { value: 'none' as DbFilterValue, label: t.dbNone },
    ],
    [dbKinds, t.dbAll, t.dbNone],
  )

  return (
    <div className="ld tpl-page min-h-dvh bg-bg text-base text-body" data-lang={lang}>
      <SiteHeader active="templates" templateCount={all.length > 0 ? all.length : undefined} />

      <main>
        {/* 1. Compact Architectural Hero (Matches Landing & Benchmark border-y stage) */}
        <section className="mx-auto max-w-[1200px] px-4 pt-7 sm:px-8">
          <div className="border-y border-border">
            <div className="border-b border-border-light px-5 py-7 sm:px-7">
              <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2">
                <span className="font-mono text-xs tracking-[0.04em] text-description">{t.eyebrow}</span>
                <span className="flex flex-wrap items-center gap-2">
                  <span className="inline-flex items-center gap-1.5 rounded-full border border-border-light bg-surface px-2.5 py-1 font-mono text-xs text-title">
                    <Dot tone="ok" pulse={!reduced} />
                    {t.badgeGvisor}
                  </span>
                  <span className="inline-flex items-center gap-1.5 rounded-full border border-border-light bg-surface px-2.5 py-1 font-mono text-xs text-subtitle">
                    <Dot tone="neutral" />
                    {t.badgeEngines}
                  </span>
                </span>
              </div>

              <h1 className="m-0 mt-5 max-w-[820px] text-[clamp(28px,3.8vw,46px)] font-medium leading-[1.14] tracking-[-0.025em] text-title">
                {all.length > 0 ? t.heroTitle(all.length) : t.heroTitleBare}
              </h1>
              <p className="m-0 mt-3.5 max-w-[680px] font-desc text-lg leading-[28px] text-subtitle">
                {t.heroLead}
              </p>

              <div className="mt-6 flex flex-wrap items-center gap-x-5 gap-y-3">
                <Link
                  to="/console"
                  className={cn(buttonVariants({ variant: 'primary', size: 'lg' }), 'min-h-11 px-5 no-underline')}
                >
                  {t.heroCtaConsole}
                </Link>
                <a
                  href="/docs/commands/project-install-template"
                  className={cn(linkCls, 'inline-flex min-h-11 items-center gap-1.5 text-base')}
                >
                  {t.heroCtaDocs}
                  <ArrowRight className="size-4" strokeWidth={1.8} aria-hidden />
                </a>
              </div>
            </div>

            {/* Slim 4-column hairline telemetry strip */}
            <div className="tpl-kpis">
              <div className="tpl-kpi px-5 py-3.5 sm:px-6">
                <div className="flex items-baseline justify-between gap-2">
                  <span className="font-mono text-[22px] font-medium leading-none tracking-[-0.02em] tabular-nums text-title">
                    {all.length > 0 ? all.length : '—'}
                  </span>
                  <span className="font-desc text-xs text-description">{t.kpiTemplates}</span>
                </div>
                <span aria-hidden className="mt-2.5 block h-[2px] w-full overflow-hidden rounded-full bg-[var(--tpl-bar-bg)]">
                  <span className="block h-full w-full rounded-full bg-accent" />
                </span>
              </div>
              <div className="tpl-kpi px-5 py-3.5 sm:px-6">
                <div className="flex items-baseline justify-between gap-2">
                  <span className="font-mono text-[22px] font-medium leading-none tracking-[-0.02em] tabular-nums text-title">
                    {categories.length > 0 ? categories.length : '—'}
                  </span>
                  <span className="font-desc text-xs text-description">{t.kpiCategories}</span>
                </div>
                <span aria-hidden className="mt-2.5 block h-[2px] w-full overflow-hidden rounded-full bg-[var(--tpl-bar-bg)]">
                  <span className="block h-full w-2/3 rounded-full bg-primary" />
                </span>
              </div>
              <div className="tpl-kpi px-5 py-3.5 sm:px-6">
                <div className="flex items-baseline justify-between gap-2">
                  <span className="font-mono text-[22px] font-medium leading-none tracking-[-0.02em] tabular-nums text-title">
                    {dbKinds.length > 0 ? dbKinds.length : '—'}
                  </span>
                  <span className="font-desc text-xs text-description">{t.kpiDatabases}</span>
                </div>
                <span aria-hidden className="mt-2.5 block h-[2px] w-full overflow-hidden rounded-full bg-[var(--tpl-bar-bg)]">
                  <span className="block h-full w-1/2 rounded-full bg-primary" />
                </span>
              </div>
              <div className="tpl-kpi px-5 py-3.5 sm:px-6">
                <div className="flex items-baseline justify-between gap-2">
                  <span className="font-mono text-[22px] font-medium leading-none tracking-[-0.02em] tabular-nums text-title">
                    100%
                  </span>
                  <span className="font-desc text-xs text-description">{t.kpiPinned}</span>
                </div>
                <span aria-hidden className="mt-2.5 block h-[2px] w-full overflow-hidden rounded-full bg-[var(--tpl-bar-bg)]">
                  <span className="block h-full w-full rounded-full bg-success" />
                </span>
              </div>
            </div>
          </div>
        </section>

        {/* 2. Workbench Filter Bar + Architectural Catalog */}
        <section className="mx-auto max-w-[1200px] px-4 pt-6 sm:px-8">
          {/* Row A: Search + DB Filter + Sort + Layout Switch */}
          <div className="flex flex-wrap items-center justify-between gap-3 border-b border-border-light pb-3.5">
            <label className="flex h-10 min-w-[230px] flex-[1_1_300px] items-center gap-2.5 rounded-sm border border-input bg-surface px-3.5 transition-colors focus-within:border-input-hover focus-within:shadow-[0_0_0_2px_var(--bg),0_0_0_4px_var(--focus)]">
              <Search className="size-4 shrink-0 text-description" strokeWidth={1.8} aria-hidden />
              <input
                ref={searchRef}
                type="text"
                value={query}
                onChange={(e) => setQuery(e.target.value)}
                placeholder={all.length > 0 ? t.searchPlaceholder(all.length) : t.searchPlaceholderBare}
                aria-label={t.searchAria}
                spellCheck={false}
                autoComplete="off"
                className="min-w-0 flex-1 border-0 bg-transparent text-base text-title placeholder:text-description focus:outline-none focus-visible:shadow-none"
              />
              {query && (
                <button
                  type="button"
                  onClick={() => {
                    setQuery('')
                    searchRef.current?.focus()
                  }}
                  aria-label={t.clearSearch}
                  className="grid size-6 shrink-0 place-items-center rounded-xs text-description hover:bg-fill-weak hover:text-title"
                >
                  <X className="size-3.5" strokeWidth={2} />
                </button>
              )}
              <kbd className="hidden rounded-xs border border-border-light bg-fill-weak px-1.5 py-0.5 font-mono text-[11px] leading-none text-description sm:inline-block">
                /
              </kbd>
            </label>

            <div className="flex flex-wrap items-center gap-2.5">
              {/* Database stack segmented filter (roving tabIndex + arrow keys) */}
              <Segmented<DbFilterValue>
                size="sm"
                aria-label={t.dbFilterAria}
                value={activeDbFilter}
                onChange={setDbFilter}
                options={dbOptions}
                className="max-w-full overflow-x-auto"
              />

              {/* Sort selector */}
              <select
                aria-label={t.sortAria}
                value={sort}
                onChange={(e) => setSort(e.target.value as TemplateSort)}
                className="h-8 rounded-sm border border-border-light bg-surface px-2.5 pr-7 text-sm text-subtitle transition-colors hover:border-border focus:outline-none"
              >
                <option value="featured">{t.sortFeatured}</option>
                <option value="az">{t.sortAz}</option>
                <option value="services">{t.sortServices}</option>
              </select>

              {/* Grid vs Index Ledger switcher (roving tabIndex + arrow keys) */}
              <Segmented<LayoutMode>
                size="sm"
                aria-label={t.layoutAria}
                value={layout}
                onChange={setLayout}
                options={[
                  {
                    value: 'grid',
                    label: (
                      <span title={t.layoutGrid} className="inline-flex items-center">
                        <LayoutGrid className="size-3.5" strokeWidth={1.9} aria-hidden />
                        <span className="sr-only">{t.layoutGrid}</span>
                      </span>
                    ),
                  },
                  {
                    value: 'list',
                    label: (
                      <span title={t.layoutList} className="inline-flex items-center">
                        <List className="size-3.5" strokeWidth={1.9} aria-hidden />
                        <span className="sr-only">{t.layoutList}</span>
                      </span>
                    ),
                  },
                ]}
              />
            </div>
          </div>

          {/* Row B: 16 Closed Categories Rail */}
          {categories.length > 0 && (
            <div
              role="group"
              aria-label={t.categoryFilterAria}
              className="flex flex-wrap gap-1.5 py-3.5"
            >
              <button
                type="button"
                aria-pressed={activeCategory === null}
                onClick={() => setCategory(null)}
                className={cn(
                  'inline-flex h-8 items-center gap-1.5 rounded-full border px-3 text-sm font-medium transition-colors',
                  activeCategory === null
                    ? 'border-primary bg-primary text-on-primary'
                    : 'border-border-light bg-transparent text-subtitle hover:border-border hover:bg-fill-weak hover:text-title',
                )}
              >
                <span>{t.categoryAll}</span>
                <span className={cn('font-mono text-[11px] tabular-nums', activeCategory === null ? 'opacity-75' : 'text-description')}>
                  {withoutCategory.length}
                </span>
              </button>
              {categories.map((c) => {
                const isActive = activeCategory === c
                return (
                  <button
                    key={c}
                    type="button"
                    aria-pressed={isActive}
                    onClick={() => setCategory(c)}
                    className={cn(
                      'inline-flex h-8 items-center gap-1.5 rounded-full border px-3 text-sm font-medium transition-colors',
                      isActive
                        ? 'border-primary bg-primary text-on-primary'
                        : 'border-border-light bg-transparent text-subtitle hover:border-border hover:bg-fill-weak hover:text-title',
                    )}
                  >
                    <span>{t.categories[c] ?? c}</span>
                    <span className={cn('font-mono text-[11px] tabular-nums', isActive ? 'opacity-75' : 'text-description')}>
                      {catCounts[c] ?? 0}
                    </span>
                  </button>
                )
              })}
            </div>
          )}

          {/* Count Summary + Submit Link */}
          <div className="mb-3 flex flex-wrap items-center justify-between gap-2 pt-1 text-sm text-description">
            <div className="flex items-center gap-3">
              <span className="font-mono text-xs tabular-nums">
                {catalog.isPending
                  ? '—'
                  : hasFilters
                    ? t.resultFiltered(items.length, all.length)
                    : t.resultAll(all.length)}
              </span>
              {hasFilters && (
                <button
                  type="button"
                  onClick={resetFilters}
                  className="text-xs font-medium text-accent transition-opacity hover:opacity-80"
                >
                  {t.resetFilters}
                </button>
              )}
            </div>
            <a
              href="https://github.com/evumi/berth-templates"
              target="_blank"
              rel="noreferrer"
              className="inline-flex items-center gap-1 text-sm text-subtitle no-underline transition-colors hover:text-title"
            >
              <span>{t.submitLink}</span>
              <ArrowRight className="size-3.5" strokeWidth={1.8} aria-hidden />
            </a>
          </div>

          {/* 3. Catalog Matrix / Index Ledger */}
          {catalog.isPending ? (
            <div className="tpl-grid">
              {Array.from({ length: 9 }, (_, i) => (
                <div key={i} className="-ml-px -mt-px flex min-h-[204px] flex-col border border-border-light bg-surface p-6">
                  <div className="flex items-center gap-3">
                    <Skeleton className="size-[38px] rounded-[9px]" />
                    <div className="flex-1">
                      <Skeleton className="h-4 w-28" />
                      <Skeleton className="mt-1.5 h-3 w-16" />
                    </div>
                  </div>
                  <Skeleton className="mt-4 h-3.5 w-full" />
                  <Skeleton className="mt-2 h-3.5 w-4/5" />
                  <div className="mt-auto pt-6">
                    <Skeleton className="h-3 w-32" />
                  </div>
                </div>
              ))}
            </div>
          ) : catalog.isError ? (
            <ErrorState error={catalog.error} onRetry={() => catalog.refetch()} />
          ) : items.length === 0 ? (
            <div className="rounded-lg border border-dashed border-border bg-surface px-6 py-14 text-center">
              <div className="text-md font-medium text-title">{t.emptyTitle}</div>
              <p className="mx-auto mt-2 max-w-md font-desc text-base text-description">{t.emptyDesc}</p>
              {hasFilters && (
                <button
                  type="button"
                  onClick={resetFilters}
                  className={cn(buttonVariants({ variant: 'secondary', size: 'md' }), 'mt-5')}
                >
                  {t.resetFilters}
                </button>
              )}
            </div>
          ) : layout === 'grid' ? (
            <div className="tpl-grid">
              {items.map((tpl) => {
                const cat = resolveCategory(tpl)
                const totalSvc = templateServiceCount(tpl)
                return (
                  <button
                    key={tpl.id}
                    type="button"
                    onClick={() => openDetail(tpl.id)}
                    className="tpl-cell px-6 pb-5 pt-[22px] text-left focus-visible:outline-none"
                  >
                    <div className="flex items-start justify-between gap-3">
                      <div className="flex min-w-0 items-center gap-3">
                        <TemplateCardIcon tpl={tpl} />
                        <div className="min-w-0">
                          <div className="truncate text-[15.5px] font-medium tracking-[-0.01em] text-title">
                            {tpl.name}
                          </div>
                          <div className="mt-0.5 truncate font-mono text-[11px] text-description">
                            {cat ? t.categories[cat] : tpl.id}
                          </div>
                        </div>
                      </div>
                      <div className="flex shrink-0 flex-wrap justify-end gap-1">
                        <TemplateStackBadges tpl={tpl} standaloneLabel={t.standaloneLabel} />
                      </div>
                    </div>

                    <p className="mt-3.5 line-clamp-2 font-desc text-base leading-[1.58] text-subtitle">
                      {templateDesc(tpl)}
                    </p>

                    <div className="mt-auto pt-4">
                      <div className="flex items-center justify-between gap-2 border-t border-border-light pt-3.5">
                        <span className="truncate font-mono text-[11.5px] text-description">
                          {t.servicesUnit(totalSvc)} · {tpl.id}
                        </span>
                        <span className="inline-flex shrink-0 items-center gap-1 text-sm font-medium text-subtitle">
                          <span>{t.inspect}</span>
                          <span className="tpl-arrow" aria-hidden>→</span>
                        </span>
                      </div>
                    </div>
                  </button>
                )
              })}
            </div>
          ) : (
            <div className="border-x border-t border-border-light">
              <div className="tpl-ledger-row border-b border-border bg-fill-weak px-5 py-2.5 font-mono text-xs text-description">
                <div>{t.ledgerColApp}</div>
                <div className="tpl-ledger-hide-md">{t.ledgerColCat}</div>
                <div>{t.ledgerColStack}</div>
                <div className="tpl-ledger-hide-md">{t.ledgerColSvc}</div>
                <div className="tpl-ledger-hide-md">{t.ledgerColCmd}</div>
                <div />
              </div>
              {items.map((tpl) => {
                const cat = resolveCategory(tpl)
                const totalSvc = templateServiceCount(tpl)
                const shortCmd = `berth project install-template --template ${tpl.id}`
                return (
                  <div
                    key={tpl.id}
                    className="tpl-ledger-row border-b border-border-light bg-surface px-5 py-3 transition-colors hover:bg-surface-medium"
                  >
                    <button
                      type="button"
                      onClick={() => openDetail(tpl.id)}
                      className="flex min-w-0 items-center gap-3 rounded-xs text-left focus-visible:outline-none"
                    >
                      <TemplateCardIcon tpl={tpl} size="sm" />
                      <span className="min-w-0">
                        <span className="block truncate text-base font-medium text-title">{tpl.name}</span>
                        <span className="block truncate font-desc text-xs text-description">{templateDesc(tpl)}</span>
                      </span>
                    </button>
                    <div className="tpl-ledger-hide-md truncate font-mono text-xs text-subtitle">
                      {cat ? t.categories[cat] : '—'}
                    </div>
                    <div className="flex flex-wrap gap-1">
                      <TemplateStackBadges tpl={tpl} standaloneLabel={t.standaloneLabel} />
                    </div>
                    <div className="tpl-ledger-hide-md font-mono text-xs text-description">
                      {t.servicesUnit(totalSvc)}
                    </div>
                    <div className="tpl-ledger-hide-md min-w-0">
                      <InlineCmdCopy text={shortCmd} copyLabel={t.copy} copiedLabel={t.copied} />
                    </div>
                    <button
                      type="button"
                      onClick={() => openDetail(tpl.id)}
                      aria-label={`${tpl.name}: ${t.inspect}`}
                      className="grid size-7 place-items-center rounded-xs text-description transition-colors hover:text-title"
                    >
                      <span aria-hidden>→</span>
                    </button>
                  </div>
                )
              })}
            </div>
          )}
        </section>

        {/* 4. Calm Closing Band */}
        <section className="mx-auto max-w-[1200px] px-4 pt-20 sm:px-8">
          <div className="flex flex-wrap items-center justify-between gap-6 border-y border-border py-8">
            <div className="max-w-[580px]">
              <h2 className="m-0 text-[clamp(22px,2.4vw,28px)] font-medium tracking-[-0.02em] text-title">
                {t.closingTitle}
              </h2>
              <p className="m-0 mt-2 font-desc text-md leading-6 text-subtitle">{t.closingLead}</p>
            </div>
            <div className="flex flex-wrap items-center gap-2.5">
              <Link to="/console" className={cn(buttonVariants({ variant: 'secondary', size: 'lg' }), 'min-h-11 no-underline')}>
                {t.closingCompose}
              </Link>
              <a
                href="https://github.com/evumi/berth-templates"
                target="_blank"
                rel="noreferrer"
                className={cn(buttonVariants({ variant: 'primary', size: 'lg' }), 'min-h-11 no-underline')}
              >
                {t.closingSubmit}
                <ArrowUpRight className="size-4" strokeWidth={1.8} aria-hidden />
              </a>
            </div>
          </div>
        </section>
      </main>

      {/* Unified Berth Public Footer */}
      <footer className="mx-auto flex max-w-[1200px] flex-wrap items-center justify-between gap-x-6 gap-y-3 px-4 pb-10 pt-8 sm:px-8">
        <span className="inline-flex items-center gap-2.5 text-subtitle">
          <Logo className="size-5" />
          <span className="font-desc">{t.footTag}</span>
        </span>
        <span className="inline-flex flex-wrap items-center gap-x-6 gap-y-1">
          <a
            href="https://github.com/evumi/berth"
            target="_blank"
            rel="noreferrer"
            className="inline-flex min-h-11 items-center rounded-xs text-subtitle no-underline hover:text-title"
          >
            {t.footGithub}
          </a>
          <a
            href="https://github.com/evumi/berth-templates"
            target="_blank"
            rel="noreferrer"
            className="inline-flex min-h-11 items-center rounded-xs text-subtitle no-underline hover:text-title"
          >
            {t.footTemplatesRepo}
          </a>
          <a
            href="https://github.com/evumi/berth/issues"
            target="_blank"
            rel="noreferrer"
            className="inline-flex min-h-11 items-center rounded-xs text-subtitle no-underline hover:text-title"
          >
            {t.footIssues}
          </a>
          <span role="group" aria-label={t.langLabel} className="inline-flex flex-wrap items-center gap-4">
            {SUPPORTED_LANGS.map((l) => (
              <button
                key={l}
                type="button"
                aria-pressed={lang === l}
                onClick={() => setLang(l)}
                className={cn(
                  'min-h-11 rounded-xs px-1',
                  lang === l ? 'font-medium text-title' : 'text-subtitle hover:text-title',
                )}
              >
                {LANG_META[l].label}
              </button>
            ))}
          </span>
        </span>
      </footer>

      {/* 5. Slide-over Template Detail Drawer (Radix Dialog, synced with ?t=<slug> via TanStack Router) */}
      <D.Root open={!!selected} onOpenChange={(open) => { if (!open) closeDetail() }}>
        <D.Portal>
          <D.Overlay className="fixed inset-0 z-50 bg-overlay backdrop-blur-[2px] data-[state=open]:animate-fade-in data-[state=closed]:animate-fade-out" />
          <D.Content className="tpl-drawer fixed inset-y-0 right-0 z-50 flex w-[min(600px,100vw)] flex-col border-l border-border bg-surface shadow-modal outline-none">
            {drawerTemplate && (() => {
              const cur = drawerTemplate
              const cat = resolveCategory(cur)
              const dbs = templateDatabases(cur)
              const images = Object.entries(cur.images ?? {})
              const drawerCmd = drawerTab === 'cli' ? cliInstallCommand(cur.id) : mcpInstallCommand(cur.id)
              const appNodes = cur.services.length > 0 ? cur.services : cur.kind === 'git' ? ['worker'] : []
              return (
                <>
                  {/* Top Bar */}
                  <div className="flex shrink-0 items-center justify-between gap-3 border-b border-border-light px-5 py-3.5">
                    <div className="flex items-center gap-1.5">
                      <button
                        type="button"
                        onClick={() => stepDetail(-1)}
                        aria-label={t.drawerPrev}
                        className="grid size-7 place-items-center rounded-sm border border-border-light text-subtitle transition-colors hover:bg-fill-weak hover:text-title"
                      >
                        <ChevronLeft className="size-4" strokeWidth={1.8} />
                      </button>
                      <button
                        type="button"
                        onClick={() => stepDetail(1)}
                        aria-label={t.drawerNext}
                        className="grid size-7 place-items-center rounded-sm border border-border-light text-subtitle transition-colors hover:bg-fill-weak hover:text-title"
                      >
                        <ChevronRight className="size-4" strokeWidth={1.8} />
                      </button>
                      <span className="ml-1.5 font-mono text-xs text-description">templates / {cur.id}</span>
                    </div>
                    <D.Close
                      aria-label={t.drawerClose}
                      className="grid size-8 place-items-center rounded-full text-subtitle transition-colors hover:bg-fill-weak hover:text-title"
                    >
                      <X className="size-4" strokeWidth={1.8} />
                    </D.Close>
                  </div>

                  {/* Scrollable Detail Body */}
                  <div className="min-h-0 flex-1 overflow-y-auto px-6 py-6 scrollbar-thin">
                    <div className="flex items-start gap-3.5">
                      <TemplateCardIcon tpl={cur} size="lg" />
                      <div className="min-w-0 flex-1">
                        <div className="flex flex-wrap items-center gap-2">
                          <D.Title className="text-[22px] font-medium leading-7 tracking-[-0.02em] text-title">
                            {cur.name}
                          </D.Title>
                          {cat && (
                            <span className="rounded-full bg-fill px-2.5 py-0.5 font-mono text-[11px] text-subtitle">
                              {t.categories[cat]}
                            </span>
                          )}
                        </div>
                        <D.Description className="mt-1.5 font-desc text-base leading-6 text-subtitle">
                          {templateDesc(cur)}
                        </D.Description>
                        <div className="mt-2.5 flex flex-wrap items-center gap-3 text-xs">
                          {isSafeHttpUrl(cur.website) && (
                            <a
                              href={cur.website}
                              target="_blank"
                              rel="noreferrer"
                              className="inline-flex items-center gap-1 font-medium text-title no-underline hover:text-accent"
                            >
                              {t.drawerWebsite}
                              <ArrowUpRight className="size-3.5" strokeWidth={1.8} />
                            </a>
                          )}
                          <span className="inline-flex items-center gap-1.5 font-mono text-success-fg">
                            <Dot tone="ok" />
                            {t.badgeGvisor}
                          </span>
                        </div>
                      </div>
                    </div>

                    {/* Deploy CLI / MCP */}
                    <div className="mt-6">
                      <div className="mb-2 flex items-center justify-between gap-2">
                        <span className="text-sm font-medium text-title">{t.drawerWayTitle}</span>
                        <div className="inline-flex items-center gap-0.5 rounded-full border border-border-light bg-fill-weak p-0.5">
                          {(['cli', 'mcp'] as const).map((m) => (
                            <button
                              key={m}
                              type="button"
                              aria-pressed={drawerTab === m}
                              onClick={() => setDrawerTab(m)}
                              className={cn(
                                'h-6 rounded-full px-2.5 font-mono text-xs font-medium uppercase transition-colors',
                                drawerTab === m ? 'bg-surface text-title shadow-xs' : 'text-description hover:text-title',
                              )}
                            >
                              {m}
                            </button>
                          ))}
                        </div>
                      </div>
                      <div className="flex items-center justify-between gap-2.5 rounded-sm border border-border bg-bg px-3.5 py-2.5">
                        <code className="min-w-0 flex-1 overflow-x-auto whitespace-nowrap font-mono text-xs text-title">
                          <span className="mr-1.5 text-accent">{drawerTab === 'cli' ? '$' : 'mcp'}</span>
                          {drawerCmd}
                        </code>
                        <CopyButton value={drawerCmd} label={t.copy} className="h-7 shrink-0 px-2.5 text-xs" />
                      </div>
                    </div>

                    {/* Topology */}
                    <div className="mt-6">
                      <div className="mb-2.5 text-sm font-medium text-title">{t.drawerTopoTitle}</div>
                      <div className="flex flex-col gap-2 rounded-md border border-border-light bg-bg p-3.5">
                        <div className="flex items-center justify-between rounded-sm border border-dashed border-border px-3 py-2 font-mono text-xs text-subtitle">
                          <span>{t.drawerIngress}</span>
                          <span className="text-description">{t.drawerTlsAuto}</span>
                        </div>
                        <div className="ml-4 h-3 border-l border-border" aria-hidden />
                        <div className="flex flex-col gap-1.5">
                          {appNodes.map((svc) => (
                            <div
                              key={svc}
                              className="flex items-center justify-between gap-2 rounded-sm border border-border-light bg-surface px-3 py-2.5"
                            >
                              <span className="inline-flex items-center gap-2 font-mono text-sm font-medium text-title">
                                <Dot tone="ok" />
                                {svc}
                              </span>
                              <span className="font-mono text-[11px] text-description">
                                {cur.kind === 'git' ? 'Worker (Git)' : 'gVisor (runsc)'}
                              </span>
                            </div>
                          ))}
                        </div>
                        <div className="ml-4 h-3 border-l border-border" aria-hidden />
                        {dbs.length > 0 || cur.duckdb ? (
                          <div className="flex flex-col gap-1.5">
                            {dbs.map((db) => (
                              <div
                                key={db.env_prefix + db.name}
                                className="flex flex-wrap items-center justify-between gap-2 rounded-sm border border-border-light bg-surface px-3 py-2.5"
                              >
                                <span className="inline-flex items-center gap-2">
                                  <span className={cn('size-1.5 rounded-full', DB_DOT[db.kind])} aria-hidden />
                                  <span className="font-mono text-sm font-medium text-title">{db.name}</span>
                                  <span className="rounded-xs bg-fill px-1.5 py-0.5 font-mono text-[11px] text-subtitle">
                                    {DB_DISPLAY_NAME[db.kind]}
                                  </span>
                                </span>
                                <span className="font-mono text-[11px] text-description">
                                  {cur.kind === 'git' && db.kind === 'libsql'
                                    ? 'LIBSQL_URL · LIBSQL_AUTH_TOKEN'
                                    : `${db.pool_mode ? `${db.pool_mode} pool · ` : ''}${db.env_prefix}_*`}
                                </span>
                              </div>
                            ))}
                            {cur.duckdb && (
                              <div className="flex flex-wrap items-center justify-between gap-2 rounded-sm border border-border-light bg-surface px-3 py-2.5">
                                <span className="inline-flex items-center gap-2">
                                  <span className="size-1.5 rounded-full bg-warning" aria-hidden />
                                  <span className="font-mono text-sm font-medium text-title">{cur.duckdb.service}</span>
                                  <span className="rounded-xs bg-fill px-1.5 py-0.5 font-mono text-[11px] text-subtitle">
                                    DuckDB
                                  </span>
                                </span>
                                <span className="font-mono text-[11px] text-description">
                                  {cur.duckdb.mount_path ?? '/data'}
                                  {cur.duckdb.r2 ? ' · R2' : ''}
                                </span>
                              </div>
                            )}
                          </div>
                        ) : (
                          <div className="rounded-sm border border-dashed border-border-light px-3 py-2 font-desc text-xs text-description">
                            {t.standaloneLabel}
                          </div>
                        )}
                      </div>
                    </div>

                    {/* Digest-pinned Images */}
                    {images.length > 0 && (
                      <div className="mt-6">
                        <div className="mb-1.5 text-sm font-medium text-title">{t.drawerImagesTitle}</div>
                        <div className="divide-y divide-border-light border-t border-border-light">
                          {images.map(([svc, img]) => (
                            <div key={svc} className="flex items-center justify-between gap-3 py-2 font-mono text-xs">
                              <span className="shrink-0 text-title">{svc}</span>
                              <span className="min-w-0 truncate text-description" title={img}>
                                {img}
                              </span>
                            </div>
                          ))}
                        </div>
                      </div>
                    )}

                    {/* Variables */}
                    <div className="mt-6">
                      <div className="mb-1.5 text-sm font-medium text-title">{t.drawerVarsTitle}</div>
                      {cur.variables.length === 0 ? (
                        <p className="font-desc text-sm text-description">{t.drawerNoVars}</p>
                      ) : (
                        <div className="divide-y divide-border-light border-t border-border-light">
                          {cur.variables.map((v) => {
                            const desc = pickLangWithFallback(lang, v.description) || v.description.en
                            const pillCls = v.required
                              ? 'bg-[color-mix(in_oklab,var(--accent)_13%,transparent)] text-accent'
                              : v.generate
                                ? 'bg-success-bg text-success-fg'
                                : 'bg-fill text-subtitle'
                            const pillText = v.required
                              ? t.drawerRequired
                              : v.generate
                                ? `${t.drawerAutoGen}: ${v.generate}`
                                : v.default !== undefined && v.default !== ''
                                  ? `${t.drawerDefault}: ${v.default}`
                                  : t.drawerOptional
                            return (
                              <div key={v.key} className="flex items-start justify-between gap-3 py-2.5">
                                <div className="min-w-0 flex-1">
                                  <div className="truncate font-mono text-xs text-title">{v.key}</div>
                                  {desc && <div className="mt-0.5 font-desc text-xs text-description">{desc}</div>}
                                </div>
                                <span
                                  title={pillText}
                                  className={cn(
                                    'max-w-[200px] shrink-0 truncate rounded-full px-2 py-0.5 font-mono text-[11px]',
                                    pillCls,
                                  )}
                                >
                                  {pillText}
                                </span>
                              </div>
                            )
                          })}
                        </div>
                      )}
                    </div>
                  </div>

                  {/* Sticky Drawer Footer */}
                  <div className="flex shrink-0 flex-wrap items-center justify-between gap-3 border-t border-border-light bg-surface-medium px-6 py-3.5">
                    <a
                      href="https://github.com/evumi/berth-templates"
                      target="_blank"
                      rel="noreferrer"
                      className="inline-flex items-center gap-1 font-mono text-xs text-description no-underline hover:text-title"
                    >
                      <span>{t.drawerSourceRepo}</span>
                      <ArrowUpRight className="size-3.5" strokeWidth={1.8} />
                    </a>
                    <Link
                      to="/console"
                      className={cn(buttonVariants({ variant: 'primary', size: 'md' }), 'no-underline')}
                    >
                      {t.drawerDeployBtn}
                      <ArrowRight className="size-4" strokeWidth={1.8} aria-hidden />
                    </Link>
                  </div>
                </>
              )
            })()}
          </D.Content>
        </D.Portal>
      </D.Root>
    </div>
  )
}

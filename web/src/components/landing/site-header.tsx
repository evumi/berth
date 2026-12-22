import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { useQuery } from '@tanstack/react-query'
import {
  ArrowRight,
  ArrowUpRight,
  BookOpen,
  Box,
  ChevronDown,
  Cloud,
  Cpu,
  FileCode2,
  Gauge,
  GitBranch,
  LayoutGrid,
  Menu as MenuIcon,
  ShieldCheck,
  Terminal,
  X,
} from 'lucide-react'
import { Lockup } from '@/components/common'
import { LangToggle, ThemeToggle } from '@/components/prefs-toggles'
import { buttonVariants } from '@/components/ui/button'
import { useLandingText } from '@/i18n/landing'
import { q } from '@/lib/queries'
import { cn } from '@/lib/utils'
import { prefersReducedMotion } from './hooks'
import './landing.css'

type PanelId = 'product' | 'developers'
export type SiteHeaderActive = 'home' | 'templates' | 'benchmark'

interface PanelLink {
  label: string
  sub: string
  icon: React.ComponentType<{ className?: string; strokeWidth?: number }>
  to?: '/' | '/templates' | '/benchmark'
  hash?: string
  href?: string
  external?: boolean
  mono?: boolean
}

const PANEL_WIDTH: Record<PanelId, number> = {
  product: 620,
  developers: 560,
}

const useIsoLayoutEffect = typeof window !== 'undefined' ? React.useLayoutEffect : React.useEffect

/**
 * Shared sticky header across public landing routes (/, /templates, /benchmark).
 * Desktop renders a Fish Audio-style floating morphing nav island centered in the flex middle slot,
 * enclosing both the top pill row and its expanding dropdown body inside one continuous card.
 */
export function SiteHeader({
  active = 'home',
  templateCount,
}: {
  active?: SiteHeaderActive
  templateCount?: number
}) {
  const t = useLandingText()
  const countQuery = useQuery({
    ...q.publicTemplates(),
    enabled: templateCount === undefined,
    select: (items) => items.length,
  })
  const tplCount = templateCount ?? (countQuery.data && countQuery.data > 0 ? countQuery.data : undefined)

  const [scrolled, setScrolled] = React.useState(false)
  const [openPanel, setOpenPanel] = React.useState<PanelId | null>(null)
  const [renderedPanel, setRenderedPanel] = React.useState<PanelId | null>(null)
  const [hoveredTab, setHoveredTab] = React.useState<string | null>(null)
  const [mobileOpen, setMobileOpen] = React.useState(false)
  const [barWidth, setBarWidth] = React.useState<number | null>(null)
  const [bodyHeight, setBodyHeight] = React.useState(0)

  const headerRef = React.useRef<HTMLElement>(null)
  const islandRef = React.useRef<HTMLDivElement>(null)
  const barRef = React.useRef<HTMLDivElement>(null)
  const contentRef = React.useRef<HTMLDivElement>(null)
  const productBtnRef = React.useRef<HTMLButtonElement>(null)
  const devBtnRef = React.useRef<HTMLButtonElement>(null)
  const mobileBtnRef = React.useRef<HTMLButtonElement>(null)
  const closeTimer = React.useRef<ReturnType<typeof setTimeout> | null>(null)
  const unmountTimer = React.useRef<ReturnType<typeof setTimeout> | null>(null)

  const clearTimers = React.useCallback(() => {
    if (closeTimer.current) {
      clearTimeout(closeTimer.current)
      closeTimer.current = null
    }
    if (unmountTimer.current) {
      clearTimeout(unmountTimer.current)
      unmountTimer.current = null
    }
  }, [])

  React.useEffect(() => clearTimers, [clearTimers])

  // Track scroll state for progressive blur header and elevated resting pill.
  React.useEffect(() => {
    const onScroll = () => setScrolled(window.scrollY > 12)
    onScroll()
    window.addEventListener('scroll', onScroll, { passive: true })
    return () => window.removeEventListener('scroll', onScroll)
  }, [])

  // Measure the collapsed pill bar width so width morphing stays exact across language changes.
  useIsoLayoutEffect(() => {
    const el = barRef.current
    if (!el) return
    const measure = () => {
      const w = Math.ceil(el.getBoundingClientRect().width)
      if (w > 0) setBarWidth(w)
    }
    measure()
    if (typeof ResizeObserver === 'undefined') return
    const ro = new ResizeObserver(measure)
    ro.observe(el)
    return () => ro.disconnect()
  }, [t, tplCount])

  // Measure the pinned-width dropdown content height to animate overflow-hidden expansion cleanly.
  useIsoLayoutEffect(() => {
    if (!openPanel) {
      setBodyHeight(0)
      return
    }
    const el = contentRef.current
    if (!el) return
    const measure = () => setBodyHeight(Math.ceil(el.scrollHeight))
    measure()
    if (typeof ResizeObserver === 'undefined') return
    const ro = new ResizeObserver(measure)
    ro.observe(el)
    return () => ro.disconnect()
  }, [openPanel, renderedPanel, t])

  const showPanel = React.useCallback(
    (panel: PanelId) => {
      clearTimers()
      setRenderedPanel(panel)
      setOpenPanel(panel)
    },
    [clearTimers],
  )

  const closeImmediately = React.useCallback(
    (opts?: { keepHover?: boolean }) => {
      clearTimers()
      setOpenPanel(null)
      if (!opts?.keepHover) setHoveredTab(null)
      unmountTimer.current = setTimeout(() => setRenderedPanel(null), 320)
    },
    [clearTimers],
  )

  const scheduleClose = React.useCallback(() => {
    clearTimers()
    closeTimer.current = setTimeout(() => {
      setOpenPanel(null)
      setHoveredTab(null)
      unmountTimer.current = setTimeout(() => setRenderedPanel(null), 320)
    }, 115)
  }, [clearTimers])

  // Escape (with focus restoration) & outside pointer close.
  React.useEffect(() => {
    if (!openPanel && !mobileOpen) return
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== 'Escape') return
      const activeEl = document.activeElement
      if (openPanel) {
        const trigger = openPanel === 'product' ? productBtnRef.current : devBtnRef.current
        const focusInside = Boolean(activeEl && islandRef.current?.contains(activeEl))
        closeImmediately()
        if (focusInside) trigger?.focus()
      }
      if (mobileOpen) {
        const focusInside = Boolean(activeEl && headerRef.current?.contains(activeEl))
        setMobileOpen(false)
        if (focusInside) mobileBtnRef.current?.focus()
      }
    }
    const onPointerDown = (e: PointerEvent) => {
      const node = e.target as Node
      if (openPanel && islandRef.current && !islandRef.current.contains(node)) {
        closeImmediately()
      }
      if (mobileOpen && headerRef.current && !headerRef.current.contains(node)) {
        setMobileOpen(false)
      }
    }
    document.addEventListener('keydown', onKey)
    document.addEventListener('pointerdown', onPointerDown)
    return () => {
      document.removeEventListener('keydown', onKey)
      document.removeEventListener('pointerdown', onPointerDown)
    }
  }, [openPanel, mobileOpen, closeImmediately])

  const productPlatform: PanelLink[] = [
    { label: t.navItemCli, sub: t.navItemCliSub, icon: Terminal, to: '/', hash: 'start' },
    { label: t.navItemMcp, sub: t.navItemMcpSub, icon: ShieldCheck, to: '/', hash: 'mcp' },
    { label: t.navItemSbx, sub: t.navItemSbxSub, icon: Box, to: '/', hash: 'sandboxes' },
    { label: t.navItemCloud, sub: t.navItemCloudSub, icon: Cloud, to: '/', hash: 'cloud-compute' },
    { label: t.navItemCmd, sub: t.navItemCmdSub, icon: LayoutGrid, to: '/', hash: 'commands' },
  ]
  const productExplore: PanelLink[] = [
    { label: t.navItemTpl, sub: t.navItemTplSub, icon: LayoutGrid, to: '/templates' },
    { label: t.navItemBench, sub: t.navItemBenchSub, icon: Gauge, to: '/benchmark' },
  ]
  const devDocs: PanelLink[] = [
    { label: t.navItemDocsInstall, sub: t.navItemDocsInstallSub, icon: BookOpen, href: '/docs/cli/install' },
    { label: t.navItemDocsCmd, sub: t.navItemDocsCmdSub, icon: Terminal, href: '/docs/commands' },
    { label: t.navItemDocsMcp, sub: t.navItemDocsMcpSub, icon: ShieldCheck, href: '/docs/mcp/connect' },
    { label: t.navItemDocsCloud, sub: t.navItemDocsCloudSub, icon: Cloud, href: '/docs/platform/cloud-compute' },
    { label: t.navItemDocsRunner, sub: t.navItemDocsRunnerSub, icon: Cpu, href: '/docs/platform/github-runners' },
  ]
  const devOpen: PanelLink[] = [
    { label: 'llms.txt', sub: t.navItemLlmsSub, icon: FileCode2, href: '/llms.txt', mono: true },
    { label: 'GitHub', sub: t.navItemGithubSub, icon: GitBranch, href: 'https://github.com/evumi/berth', external: true },
    { label: t.navItemTplRepo, sub: t.navItemTplRepoSub, icon: GitBranch, href: 'https://github.com/evumi/berth-templates', external: true, mono: true },
  ]

  // Account for the 2px horizontal border on .ld-nav-island (box-sizing: border-box).
  const islandWidth = React.useMemo(() => {
    if (!barWidth) return undefined
    const collapsed = barWidth + 2
    if (!openPanel) return collapsed
    return Math.max(collapsed, PANEL_WIDTH[openPanel])
  }, [barWidth, openPanel])

  const handleAnchor = (hash: string) => {
    closeImmediately()
    setMobileOpen(false)
    if (active === 'home' && typeof document !== 'undefined') {
      const target = document.getElementById(hash)
      if (target) {
        target.scrollIntoView({ behavior: prefersReducedMotion() ? 'auto' : 'smooth' })
        window.history.replaceState(null, '', `#${hash}`)
      }
    }
  }

  const renderPanelLink = (item: PanelLink) => {
    const Icon = item.icon
    const inner = (
      <>
        <span className="mt-0.5 grid size-8 shrink-0 place-items-center rounded-sm border border-border-light bg-fill-weak text-title transition-colors duration-150 group-hover:border-border group-hover:bg-surface">
          <Icon className="size-4" strokeWidth={1.75} />
        </span>
        <span className="min-w-0 flex-1">
          <span className="flex items-center gap-1.5 text-sm font-medium leading-5 text-title">
            <span className={cn(item.mono && 'font-mono text-[13px]')}>{item.label}</span>
            {item.external && <ArrowUpRight className="size-3.5 text-description" strokeWidth={1.8} aria-hidden />}
          </span>
          <span className="mt-0.5 block font-desc text-xs leading-[18px] text-description">{item.sub}</span>
        </span>
      </>
    )
    const cls =
      'group flex items-start gap-3 rounded-lg px-3 py-2.5 text-left no-underline transition-colors duration-150 hover:bg-fill-weak focus-visible:bg-fill-weak'

    if (item.to === '/' && item.hash) {
      if (active === 'home') {
        return (
          <a
            key={item.label}
            href={`#${item.hash}`}
            className={cls}
            onClick={(e) => {
              e.preventDefault()
              handleAnchor(item.hash!)
            }}
          >
            {inner}
          </a>
        )
      }
      return (
        <Link
          key={item.label}
          to="/"
          hash={item.hash}
          className={cls}
          onClick={() => {
            closeImmediately()
            setMobileOpen(false)
          }}
        >
          {inner}
        </Link>
      )
    }
    if (item.to) {
      return (
        <Link
          key={item.label}
          to={item.to}
          className={cls}
          onClick={() => {
            closeImmediately()
            setMobileOpen(false)
          }}
        >
          {inner}
        </Link>
      )
    }
    return (
      <a
        key={item.label}
        href={item.href}
        {...(item.external ? { target: '_blank', rel: 'noreferrer' } : {})}
        className={cls}
        onClick={() => {
          closeImmediately()
          setMobileOpen(false)
        }}
      >
        {inner}
      </a>
    )
  }

  const tabBtnCls =
    'relative z-10 inline-flex h-9 items-center gap-1.5 rounded-full px-3 text-sm font-medium no-underline transition-colors duration-150 whitespace-nowrap'

  const pillBg = (id: string, isActiveRoute?: boolean) => (
    <span
      aria-hidden
      className={cn(
        'pointer-events-none absolute inset-0 rounded-full transition-opacity duration-150',
        hoveredTab === id || openPanel === id
          ? 'bg-fill opacity-100'
          : isActiveRoute
            ? 'bg-fill-weak opacity-100'
            : 'bg-fill opacity-0',
      )}
    />
  )

  return (
    <header ref={headerRef} className="ld-header" data-scrolled={scrolled ? 'true' : 'false'}>
      <div className="relative mx-auto flex h-16 max-w-[1200px] items-center justify-between gap-4 px-4 sm:px-8">
        {/* Left: Berth lockup */}
        <Link
          to="/"
          aria-label="Berth"
          onClick={() => {
            closeImmediately()
            setMobileOpen(false)
          }}
          className="relative z-10 inline-flex min-h-11 shrink-0 items-center rounded-xs no-underline"
        >
          <Lockup className="[&_svg]:size-6" />
        </Link>

        {/* Center (Desktop >= 1200px): Centered in the flex middle slot so wide ja/es right CTAs never collide */}
        <div className="relative hidden h-12 min-w-0 flex-1 items-center justify-center min-[1200px]:flex">
          <div
            ref={islandRef}
            className="ld-nav-island"
            data-open={openPanel ? 'true' : 'false'}
            data-scrolled={scrolled ? 'true' : 'false'}
            style={islandWidth ? { width: `${islandWidth}px` } : undefined}
            onPointerEnter={(e) => {
              if (e.pointerType === 'mouse') clearTimers()
            }}
            onPointerLeave={(e) => {
              if (e.pointerType === 'mouse') scheduleClose()
            }}
            onBlur={(e) => {
              if (openPanel && !islandRef.current?.contains(e.relatedTarget as Node | null)) {
                closeImmediately()
              }
            }}
          >
            <nav aria-label={t.navLabel} className="flex h-12 items-center justify-center">
              <div ref={barRef} className="inline-flex shrink-0 items-center gap-0.5 px-1.5">
                {/* Product (Expandable) */}
                <div className="relative">
                  {pillBg('product', active === 'home' && !openPanel)}
                  <button
                    ref={productBtnRef}
                    type="button"
                    aria-expanded={openPanel === 'product'}
                    aria-controls="site-nav-product"
                    onPointerEnter={(e) => {
                      if (e.pointerType !== 'mouse') return
                      setHoveredTab('product')
                      showPanel('product')
                    }}
                    onClick={() => (openPanel === 'product' ? closeImmediately() : showPanel('product'))}
                    className={cn(tabBtnCls, openPanel === 'product' || active === 'home' ? 'text-title' : 'text-subtitle hover:text-title')}
                  >
                    <span>{t.navProduct}</span>
                    <ChevronDown
                      className={cn(
                        'size-3.5 text-description transition-transform duration-200',
                        openPanel === 'product' && 'rotate-180 text-title',
                      )}
                      strokeWidth={2}
                      aria-hidden
                    />
                  </button>
                </div>

                {/* Templates (Direct top-level destination) */}
                <div className="relative">
                  {pillBg('templates', active === 'templates')}
                  <Link
                    to="/templates"
                    onPointerEnter={(e) => {
                      if (e.pointerType !== 'mouse') return
                      setHoveredTab('templates')
                      if (openPanel) closeImmediately({ keepHover: true })
                    }}
                    onPointerLeave={(e) => {
                      if (e.pointerType === 'mouse') setHoveredTab(null)
                    }}
                    onClick={() => closeImmediately()}
                    className={cn(tabBtnCls, active === 'templates' ? 'text-title' : 'text-subtitle hover:text-title')}
                  >
                    {active === 'templates' && <span className="size-1.5 shrink-0 rounded-full bg-accent" aria-hidden />}
                    <span>{t.navTemplates}</span>
                    {tplCount !== undefined && (
                      <span className="rounded-full bg-fill px-1.5 py-px font-mono text-[11px] leading-4 tabular-nums text-subtitle">
                        {tplCount}
                      </span>
                    )}
                  </Link>
                </div>

                {/* Developers (Expandable) */}
                <div className="relative">
                  {pillBg('developers')}
                  <button
                    ref={devBtnRef}
                    type="button"
                    aria-expanded={openPanel === 'developers'}
                    aria-controls="site-nav-developers"
                    onPointerEnter={(e) => {
                      if (e.pointerType !== 'mouse') return
                      setHoveredTab('developers')
                      showPanel('developers')
                    }}
                    onClick={() => (openPanel === 'developers' ? closeImmediately() : showPanel('developers'))}
                    className={cn(tabBtnCls, openPanel === 'developers' ? 'text-title' : 'text-subtitle hover:text-title')}
                  >
                    <span>{t.navDevelopers}</span>
                    <ChevronDown
                      className={cn(
                        'size-3.5 text-description transition-transform duration-200',
                        openPanel === 'developers' && 'rotate-180 text-title',
                      )}
                      strokeWidth={2}
                      aria-hidden
                    />
                  </button>
                </div>

                {/* Benchmark (Direct) */}
                <div className="relative">
                  {pillBg('benchmark', active === 'benchmark')}
                  <Link
                    to="/benchmark"
                    onPointerEnter={(e) => {
                      if (e.pointerType !== 'mouse') return
                      setHoveredTab('benchmark')
                      if (openPanel) closeImmediately({ keepHover: true })
                    }}
                    onPointerLeave={(e) => {
                      if (e.pointerType === 'mouse') setHoveredTab(null)
                    }}
                    onClick={() => closeImmediately()}
                    className={cn(tabBtnCls, active === 'benchmark' ? 'text-title' : 'text-subtitle hover:text-title')}
                  >
                    {active === 'benchmark' && <span className="size-1.5 shrink-0 rounded-full bg-accent" aria-hidden />}
                    <span>{t.navBenchmark}</span>
                  </Link>
                </div>

                {/* Docs (Direct) */}
                <div className="relative">
                  {pillBg('docs')}
                  <a
                    href="/docs/cli/install"
                    onPointerEnter={(e) => {
                      if (e.pointerType !== 'mouse') return
                      setHoveredTab('docs')
                      if (openPanel) closeImmediately({ keepHover: true })
                    }}
                    onPointerLeave={(e) => {
                      if (e.pointerType === 'mouse') setHoveredTab(null)
                    }}
                    onClick={() => closeImmediately()}
                    className={cn(tabBtnCls, 'text-subtitle hover:text-title')}
                  >
                    <span>{t.navDocs}</span>
                  </a>
                </div>
              </div>
            </nav>

            {/* Expanding Dropdown Body inside the same continuous floating island */}
            <div
              className="ld-nav-body"
              data-open={openPanel ? 'true' : 'false'}
              style={{
                height: openPanel ? `${bodyHeight}px` : '0px',
                opacity: openPanel ? 1 : 0,
                pointerEvents: openPanel ? 'auto' : 'none',
              }}
              aria-hidden={!openPanel}
              inert={!openPanel}
            >
              <div
                ref={contentRef}
                className="mx-auto border-t border-border-light"
                style={
                  renderedPanel
                    ? { width: `${PANEL_WIDTH[renderedPanel]}px`, maxWidth: 'calc(100vw - 34px)' }
                    : undefined
                }
              >
                {renderedPanel === 'product' && (
                  <div id="site-nav-product" key="product" className="ld-nav-panel px-4 pb-3.5 pt-3.5">
                    <div className="grid grid-cols-[minmax(0,1.25fr)_1px_minmax(0,1fr)] gap-3">
                      <div>
                        <div className="px-3 pb-1.5 font-mono text-[11px] uppercase tracking-[0.04em] text-description">
                          {t.navColPlatform}
                        </div>
                        <div className="flex flex-col gap-0.5">{productPlatform.map(renderPanelLink)}</div>
                      </div>
                      <div className="my-1 bg-border-light" aria-hidden />
                      <div className="flex flex-col">
                        <div className="px-3 pb-1.5 font-mono text-[11px] uppercase tracking-[0.04em] text-description">
                          {t.navColExplore}
                        </div>
                        <div className="flex flex-col gap-0.5">{productExplore.map(renderPanelLink)}</div>
                      </div>
                    </div>
                    <div className="mt-3 flex items-center justify-between border-t border-border-light px-3 pt-2.5 text-xs">
                      <span className="font-mono text-description">{t.navFooterHint}</span>
                      <Link
                        to="/"
                        onClick={() => closeImmediately()}
                        className="inline-flex items-center gap-1 font-medium text-title no-underline transition-colors hover:text-accent"
                      >
                        <span>{t.navOverview}</span>
                        <ArrowRight className="size-3.5" strokeWidth={1.8} aria-hidden />
                      </Link>
                    </div>
                  </div>
                )}

                {renderedPanel === 'developers' && (
                  <div id="site-nav-developers" key="developers" className="ld-nav-panel px-4 pb-3.5 pt-3.5">
                    <div className="grid grid-cols-[minmax(0,1fr)_1px_minmax(0,1fr)] gap-3">
                      <div>
                        <div className="px-3 pb-1.5 font-mono text-[11px] uppercase tracking-[0.04em] text-description">
                          {t.navColDocs}
                        </div>
                        <div className="flex flex-col gap-0.5">{devDocs.map(renderPanelLink)}</div>
                      </div>
                      <div className="my-1 bg-border-light" aria-hidden />
                      <div>
                        <div className="px-3 pb-1.5 font-mono text-[11px] uppercase tracking-[0.04em] text-description">
                          {t.navColOpen}
                        </div>
                        <div className="flex flex-col gap-0.5">{devOpen.map(renderPanelLink)}</div>
                      </div>
                    </div>
                  </div>
                )}
              </div>
            </div>
          </div>
        </div>

        {/* Right: Quiet Utilities + Two-tier CTA + Mobile Menu Toggle */}
        <div className="relative z-10 flex shrink-0 items-center gap-2">
          <div className="flex items-center gap-1.5">
            <ThemeToggle className="max-sm:size-10" />
            <LangToggle className="max-sm:size-10" />
          </div>
          <span className="hidden h-4 w-px bg-border-light sm:block" aria-hidden />
          <Link
            to="/console"
            className={cn(
              buttonVariants({ variant: 'secondary', size: 'md' }),
              'hidden h-9 px-3.5 no-underline sm:inline-flex',
            )}
          >
            {t.navConsole}
          </Link>
          {active === 'home' ? (
            <a
              href="#install"
              onClick={(e) => {
                e.preventDefault()
                handleAnchor('install')
              }}
              className={cn(
                buttonVariants({ variant: 'primary', size: 'md' }),
                'h-9 px-4 no-underline max-sm:px-3',
              )}
            >
              {t.navInstall}
            </a>
          ) : (
            <Link
              to="/"
              hash="install"
              className={cn(
                buttonVariants({ variant: 'primary', size: 'md' }),
                'h-9 px-4 no-underline max-sm:px-3',
              )}
            >
              {t.navInstall}
            </Link>
          )}
          <button
            ref={mobileBtnRef}
            type="button"
            aria-expanded={mobileOpen}
            aria-controls="site-nav-mobile"
            aria-label={mobileOpen ? t.navMenuClose : t.navMenuOpen}
            onClick={() => setMobileOpen((v) => !v)}
            className="grid size-9 shrink-0 place-items-center rounded-full border border-border-light bg-surface text-subtitle shadow-xs transition-colors hover:bg-fill-weak hover:text-title min-[1200px]:hidden"
          >
            {mobileOpen ? <X className="size-4" strokeWidth={1.8} /> : <MenuIcon className="size-4" strokeWidth={1.8} />}
          </button>
        </div>
      </div>

      {/* Mobile & Tablet (< 1200px) Smooth Expandable Overlay Menu Drawer */}
      <div
        id="site-nav-mobile"
        className="ld-mobile-drawer border-b border-border-light bg-surface shadow-popover min-[1200px]:hidden"
        data-open={mobileOpen ? 'true' : 'false'}
        aria-hidden={!mobileOpen}
        inert={!mobileOpen}
      >
        <div className="ld-mobile-drawer-inner">
          <div className="mx-auto max-h-[calc(100dvh-4rem)] max-w-[1200px] overflow-y-auto px-4 pb-5 pt-3 sm:px-8">
            <div className="grid gap-5 sm:grid-cols-2">
              <div>
                <div className="px-3 pb-1.5 font-mono text-[11px] uppercase tracking-[0.04em] text-description">
                  {t.navColPlatform}
                </div>
                <div className="flex flex-col gap-0.5">
                  {productPlatform.map(renderPanelLink)}
                </div>
              </div>
              <div>
                <div className="px-3 pb-1.5 font-mono text-[11px] uppercase tracking-[0.04em] text-description">
                  {t.navColExplore} &amp; {t.navColDocs}
                </div>
                <div className="flex flex-col gap-0.5">
                  {productExplore.map(renderPanelLink)}
                  {devDocs.slice(0, 2).map(renderPanelLink)}
                  {devOpen[0] && renderPanelLink(devOpen[0])}
                </div>
              </div>
            </div>
            <div className="mt-4 flex items-center gap-2 border-t border-border-light pt-4 sm:hidden">
              <Link
                to="/console"
                onClick={() => setMobileOpen(false)}
                className={cn(buttonVariants({ variant: 'secondary', size: 'lg' }), 'flex-1 no-underline')}
              >
                {t.navConsole}
              </Link>
              <Link
                to="/templates"
                onClick={() => setMobileOpen(false)}
                className={cn(buttonVariants({ variant: 'primary', size: 'lg' }), 'flex-1 no-underline')}
              >
                {t.navTemplates}
                {tplCount !== undefined && <span className="font-mono text-xs opacity-80">{tplCount}</span>}
              </Link>
            </div>
          </div>
        </div>
      </div>
    </header>
  )
}

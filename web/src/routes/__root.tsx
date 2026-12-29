import type { ReactNode } from 'react'
import { HeadContent, Link, Outlet, Scripts, createRootRouteWithContext, useHydrated } from '@tanstack/react-router'
import { QueryClientProvider, type QueryClient } from '@tanstack/react-query'
import appCss from '@/styles.css?url'
import onestFontUrl from '@/fonts/onest-latin-wght.woff2?url'
import { themeBootScript } from '@/lib/theme'
import { useInputModality } from '@/lib/input-modality'
import { sidebarBootScript } from '@/lib/sidebar'
import { RoutePending, homeBootScript } from '@/components/landing/skeleton'
import { langBootScript } from '@/lib/lang-boot'
import { CSP_NONCE_META, CSP_NONCE_PLACEHOLDER } from '@/lib/csp'
import { Toaster } from '@/components/ui/toaster'
import { ServerWarnings } from '@/components/server-warnings'
import { Button } from '@/components/ui/button'
import { HeroLayout } from '@/components/hero-layout'
import { useT, errorText, loadActiveLang, useLangBootError } from '@/i18n'
import { useAssetRecovery } from '@/components/app-recovery'

const favicon =
  "data:image/svg+xml,%3Csvg xmlns='http://www.w3.org/2000/svg' viewBox='0 0 24 24' fill='none'%3E%3Crect width='24' height='24' rx='6.5' fill='%231d1d1c'/%3E%3Cpath d='M8.6 11.2V8.4a.9.9 0 0 1 .9-.9h3.2l2.6 3.7' stroke='%23fbfaf9' stroke-width='1.7' stroke-linejoin='round'/%3E%3Cpath d='M4.9 11.2h14.2l-1.75 3.9a1.6 1.6 0 0 1-1.46.95H8.11a1.6 1.6 0 0 1-1.46-.95Z' fill='%23fbfaf9'/%3E%3Cpath d='M4.6 18.9c1.23.85 2.47.85 3.7 0s2.47-.85 3.7 0 2.47.85 3.7 0 2.47-.85 3.7 0' stroke='%23fbfaf9' stroke-width='1.6' stroke-linecap='round'/%3E%3C/svg%3E"

export const Route = createRootRouteWithContext<{ queryClient: QueryClient }>()({
  head: () => ({
    meta: [
      { charSet: 'utf-8' },
      { name: 'viewport', content: 'width=device-width, initial-scale=1, viewport-fit=cover' },
      { name: 'color-scheme', content: 'light dark' },
      // Filled in per response by the panel (see src/lib/csp.ts).
      { name: CSP_NONCE_META, content: CSP_NONCE_PLACEHOLDER },
      { title: 'Berth' },
      {
        name: 'description',
        content: 'Self-hosted PaaS for apps & AI agents. Deploy apps, databases, Workers, and gVisor sandboxes on your own Linux servers with unified Web, CLI, and MCP.',
      },
      { property: 'og:type', content: 'website' },
      { property: 'og:site_name', content: 'Berth' },
      { property: 'og:title', content: 'Berth — Self-hosted PaaS for apps & AI agents' },
      {
        property: 'og:description',
        content: 'Deploy apps, databases, Workers, and gVisor sandboxes on your own Linux servers — one Go binary with Web, CLI, and MCP.',
      },
      // Prefix replaced per request with the validated panel origin by internal/panel/webui.
      { property: 'og:image', content: '__BERTH_ORIGIN__/og-image.png' },
      { property: 'og:image:type', content: 'image/png' },
      { property: 'og:image:width', content: '1280' },
      { property: 'og:image:height', content: '640' },
      { property: 'og:image:alt', content: 'Berth — Self-hosted PaaS for apps & AI agents' },
      { name: 'twitter:card', content: 'summary_large_image' },
      { name: 'twitter:title', content: 'Berth — Self-hosted PaaS for apps & AI agents' },
      {
        name: 'twitter:description',
        content: 'Deploy apps, databases, Workers, and gVisor sandboxes on your own Linux servers — one Go binary with Web, CLI, and MCP.',
      },
      { name: 'twitter:image', content: '__BERTH_ORIGIN__/og-image.png' },
    ],
    links: [
      { rel: 'preload', href: onestFontUrl, as: 'font', type: 'font/woff2', crossOrigin: 'anonymous' },
      { rel: 'stylesheet', href: appCss },
      { rel: 'icon', href: favicon },
    ],
  }),
  shellComponent: RootDocument,
  component: RootComponent,
  notFoundComponent: NotFound,
  errorComponent: RootError,
})

function RootDocument({ children }: { children: ReactNode }) {
  useInputModality()
  return (
    <html lang="zh-CN" suppressHydrationWarning>
      <head>
        <script dangerouslySetInnerHTML={{ __html: themeBootScript }} />
        <script dangerouslySetInnerHTML={{ __html: sidebarBootScript }} />
        <script dangerouslySetInnerHTML={{ __html: homeBootScript }} />
        <script dangerouslySetInnerHTML={{ __html: langBootScript }} />
        <HeadContent />
      </head>
      <body>
        {children}
        <Scripts />
      </body>
    </html>
  )
}

function RootComponent() {
  const { queryClient } = Route.useRouteContext()
  // Every hard load hydrates the one shell prerendered for "/". Whatever page the address names,
  // the first render has to repeat that shell, or React drops it and starts over.
  const hydrated = useHydrated()
  const langBootError = useLangBootError()
  return (
    <QueryClientProvider client={queryClient}>
      {!hydrated ? (
        <RoutePending />
      ) : langBootError ? (
        <RootError error={langBootError} reset={() => void loadActiveLang()} />
      ) : (
        <Outlet />
      )}
      <Toaster />
      <ServerWarnings />
    </QueryClientProvider>
  )
}

function NotFound() {
  const t = useT()
  return (
    <HeroLayout>
      <span className="grid size-14 place-items-center rounded-lg border border-border-light bg-surface text-title shadow-xs">
        <svg viewBox="0 0 24 24" className="size-6" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" aria-hidden>
          <path d="M9 17H7A5 5 0 0 1 7 7" />
          <path d="M15 7h2a5 5 0 0 1 4 8" />
          <line x1="8" x2="12" y1="12" y2="12" />
          <line x1="2" x2="22" y1="2" y2="22" />
        </svg>
      </span>
      <h1 className="mt-5 text-3xl font-medium text-title">{t.notFound.title}</h1>
      <p className="mt-2 text-pretty font-desc text-base text-description">{t.notFound.body}</p>
      <p className="mt-3 w-full truncate rounded-md bg-fill-weak px-3 py-1.5 font-mono text-xs text-subtitle">
        {typeof location === 'undefined' ? '' : location.host + location.pathname}
      </p>
      <Button asChild variant="primary" size="xl" className="mt-6 w-full">
        <Link to="/">{t.notFound.home}</Link>
      </Button>
    </HeroLayout>
  )
}

function RootError({ error, reset }: { error: unknown; reset: () => void }) {
  const t = useT()
  const { assetError, retry } = useAssetRecovery(error, reset)
  return (
    <HeroLayout>
      <span className="grid size-14 place-items-center rounded-lg border border-danger-border bg-danger-bg text-danger-fg">
        <svg viewBox="0 0 24 24" className="size-6" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" aria-hidden>
          <circle cx="12" cy="12" r="10" />
          <line x1="12" x2="12" y1="8" y2="12" />
          <line x1="12" x2="12.01" y1="16" y2="16" />
        </svg>
      </span>
      <h1 className="mt-5 text-3xl font-medium text-title">{t.notFound.errorTitle}</h1>
      <p className="mt-2 text-pretty font-desc text-base text-description">{t.notFound.errorBody}</p>
      <p className="mt-3 w-full rounded-md bg-fill-weak px-3 py-1.5 font-mono text-xs text-subtitle [overflow-wrap:anywhere]">
        {assetError ? t.common.assetLoadFailed : errorText(t, error)}
      </p>
      <Button variant="primary" size="xl" className="mt-6 w-full" onClick={retry}>
        <svg viewBox="0 0 24 24" className="size-5" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden>
          <path d="M21 12a9 9 0 1 1-9-9c2.52 0 4.93 1 6.74 2.74L21 8" />
          <path d="M21 3v5h-5" />
        </svg>
        {t.notFound.reload}
      </Button>
      <Button asChild variant="ghost" className="mt-2 w-full">
        <Link to="/">{t.notFound.home}</Link>
      </Button>
    </HeroLayout>
  )
}

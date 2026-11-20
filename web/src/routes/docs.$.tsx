import { createFileRoute } from '@tanstack/react-router'
import { CommandIndexView, CommandView, DocsNotFound, GuideView } from '@/components/docs/docs-views'
import { docsTarget } from '@/lib/docs'

// /docs/cli/install, /docs/mcp/connect, /docs/commands and /docs/commands/<slug>: one splat
// route, so the layout (nav, search) stays mounted while a reader moves between pages.
export const Route = createFileRoute('/docs/$')({
  component: DocsPage,
})

function DocsPage() {
  const { _splat } = Route.useParams()
  const target = docsTarget(_splat)
  // Keyed by page: view, tab and scroll state belong to one page.
  switch (target.kind) {
    case 'guide':
      return <GuideView key={target.path} path={target.path} />
    case 'index':
      return <CommandIndexView key="commands" />
    case 'command':
      return <CommandView key={target.slug} slug={target.slug} />
    default:
      return <DocsNotFound />
  }
}

import { createFileRoute } from '@tanstack/react-router'
import { DocsShell } from '@/components/docs/docs-shell'

// Public: the docs never ask for a session and never redirect to /login.
export const Route = createFileRoute('/docs')({
  head: () => ({ meta: [{ title: 'Berth Docs' }] }),
  component: DocsShell,
})

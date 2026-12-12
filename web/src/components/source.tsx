import { useT } from '@/i18n'
import { Box, Braces, Database, GitBranch, Globe } from 'lucide-react'
import type { Service, Source, ServiceKind } from '@/lib/types'
import { cn } from '@/lib/utils'

export function GitHubMark({ className }: { className?: string }) {
  return (
    <svg viewBox="0 0 16 16" className={className} fill="currentColor" aria-hidden>
      <path d="M8 0C3.58 0 0 3.58 0 8c0 3.54 2.29 6.53 5.47 7.59.4.07.55-.17.55-.38 0-.19-.01-.82-.01-1.49-2.01.37-2.53-.49-2.69-.94-.09-.23-.48-.94-.82-1.13-.28-.15-.68-.52-.01-.53.63-.01 1.08.58 1.23.82.72 1.21 1.87.87 2.33.66.07-.52.28-.87.51-1.07-1.78-.2-3.64-.89-3.64-3.95 0-.87.31-1.59.82-2.15-.08-.2-.36-1.02.08-2.12 0 0 .67-.21 2.2.82.64-.18 1.32-.27 2-.27.68 0 1.36.09 2 .27 1.53-1.04 2.2-.82 2.2-.82.44 1.1.16 1.92.08 2.12.51.56.82 1.27.82 2.15 0 3.07-1.87 3.75-3.65 3.95.29.25.54.73.54 1.48 0 1.07-.01 1.93-.01 2.2 0 .21.15.46.55.38A8.013 8.013 0 0 0 16 8c0-4.42-3.58-8-8-8Z" />
    </svg>
  )
}

export function sourceLabel(s: Source, kind?: ServiceKind, direct = 'Static'): string {
  if (s.type === 'static' || (kind === 'static' && !s.repo_url)) return direct
  if (s.type === 'git') return (s.repo_url ?? '').replace(/^https:\/\/(www\.)?(github\.com\/)?/, '').replace(/\.git$/, '')
  if (s.type === 'worker') return 'Worker'
  if (s.type === 'image') return s.image ?? ''
  if (s.type === 'database') return `${s.database_kind ?? 'db'} ${s.database_version ?? ''}`.trim()
  return s.compose_service ?? 'compose'
}

export function SourceIcon({ service, className }: { service: Pick<Service, 'source' | 'stateful' | 'kind'>; className?: string }) {
  const Icon = service.kind === 'static' || service.source.type === 'static' ? Globe :
    service.source.type === 'worker' ? Braces : service.source.type === 'database' || service.stateful ? Database : service.source.type === 'git' ? (service.source.git_connection_id ? GitBranch : GitHubMark) : Box
  return (
    <span className={cn('grid size-9 shrink-0 place-items-center rounded-[10px] border border-border-light bg-surface shadow-xs', className)}>
      <Icon className="size-4 text-subtitle" />
    </span>
  )
}

export function SourceLine({ source, kind, className }: { source: Source; kind?: ServiceKind; className?: string }) {
  const t = useT()
  return (
    <span className={cn('inline-flex min-w-0 items-center gap-2 text-xs text-description', className)}>
      <span className="truncate font-mono">{sourceLabel(source, kind, t.staticSite.workbench.direct)}</span>
      {source.type === 'git' && source.repo_url && source.branch && (
        <span className="inline-flex min-w-0 max-w-[50%] items-center gap-1 text-description" title={source.branch}>
          <GitBranch aria-hidden className="size-3 shrink-0" />
          <span className="truncate font-mono">{source.branch}</span>
        </span>
      )}
    </span>
  )
}

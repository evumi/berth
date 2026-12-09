import { templateIcon } from '@/lib/template-categories'
import type { DatabaseKind, Template } from '@/lib/types'
import { cn } from '@/lib/utils'
import { DB_SHORT_NAME, templateDbKinds } from './catalog-logic'

export const DB_DOT: Record<DatabaseKind, string> = {
  postgres: 'bg-info',
  mysql: 'bg-warning',
  redis: 'bg-accent',
  mongodb: 'bg-success',
  libsql: 'bg-primary',
}

export function TemplateCardIcon({
  tpl,
  size = 'md',
}: {
  tpl: Pick<Template, 'id' | 'icon' | 'category'>
  size?: 'sm' | 'md' | 'lg'
}) {
  const Icon = templateIcon(tpl)
  const boxCls = size === 'sm' ? 'size-8 rounded-sm' : size === 'lg' ? 'size-12 rounded-md' : 'size-[38px] rounded-[9px]'
  const iconCls = size === 'sm' ? 'size-4' : size === 'lg' ? 'size-[22px]' : 'size-[18px]'
  return (
    <span
      className={cn(
        'grid shrink-0 place-items-center border border-border-light bg-fill-weak text-title',
        boxCls,
      )}
      aria-hidden
    >
      <Icon className={iconCls} strokeWidth={1.7} />
    </span>
  )
}

export function TemplateStackBadges({
  tpl,
  standaloneLabel,
}: {
  tpl: Pick<Template, 'kind' | 'database' | 'databases' | 'duckdb'>
  standaloneLabel: string
}) {
  const kinds = templateDbKinds(tpl)
  const hasExtras = Boolean(tpl.duckdb || tpl.kind === 'git')
  if (kinds.length === 0 && !hasExtras) {
    return (
      <span className="inline-flex items-center rounded-xs border border-border-light bg-fill-weak px-1.5 py-0.5 font-mono text-[11px] leading-4 text-description">
        {standaloneLabel}
      </span>
    )
  }
  return (
    <>
      {tpl.kind === 'git' && (
        <span className="inline-flex items-center rounded-xs border border-border-light bg-fill-weak px-1.5 py-0.5 font-mono text-[11px] leading-4 text-title">
          Worker
        </span>
      )}
      {kinds.map((kind) => (
        <span
          key={kind}
          className="inline-flex items-center gap-1.5 rounded-xs border border-border-light bg-fill-weak px-1.5 py-0.5 font-mono text-[11px] leading-4 text-subtitle"
        >
          <span className={cn('size-1.5 shrink-0 rounded-full', DB_DOT[kind])} aria-hidden />
          {DB_SHORT_NAME[kind]}
        </span>
      ))}
      {tpl.duckdb && (
        <span className="inline-flex items-center gap-1.5 rounded-xs border border-border-light bg-fill-weak px-1.5 py-0.5 font-mono text-[11px] leading-4 text-subtitle">
          <span className="size-1.5 shrink-0 rounded-full bg-warning" aria-hidden />
          DuckDB
        </span>
      )}
    </>
  )
}

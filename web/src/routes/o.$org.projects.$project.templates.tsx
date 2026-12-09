import * as React from 'react'
import { Link, createFileRoute } from '@tanstack/react-router'
import { useQuery } from '@tanstack/react-query'
import { ArrowRight, Database, FileCode2, LayoutTemplate, Search } from 'lucide-react'
import { api } from '@/lib/api'
import { qk } from '@/lib/queries'
import { matchesTemplate, usedCategories, type TemplateCategory } from '@/lib/template-categories'
import type { Template } from '@/lib/types'
import { cn } from '@/lib/utils'
import { pickLangWithFallback, useLang, useT } from '@/i18n'
import { can, useOrgRole } from '@/components/shell'
import { ErrorState, PageHeader } from '@/components/common'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { IconInput } from '@/components/ui/input'
import { EmptyState, Skeleton } from '@/components/ui/feedback'
import { TemplateIcon, TemplateInstallDialog } from '@/components/template-install'

export const Route = createFileRoute('/o/$org/projects/$project/templates')({
  component: TemplatesPage,
})

function TemplatesPage() {
  const t = useT()
  const lang = useLang()
  const { org, project } = Route.useParams()
  const canWrite = can(useOrgRole(org), 'member')
  const list = useQuery({ queryKey: qk.templates, queryFn: async () => (await api.templates()).items, staleTime: Infinity })
  const [chosen, setChosen] = React.useState<Template | null>(null)
  const [filter, setFilter] = React.useState('')
  const [category, setCategory] = React.useState<TemplateCategory | null>(null)
  const needle = filter.trim().toLowerCase()
  // Git templates are workers; they are created from 新建服务 → 新建云函数.
  const all = (list.data ?? []).filter((x) => x.kind !== 'git')
  const categories = usedCategories(all)
  // A category that no longer has templates (the catalog refreshed) is just "All".
  const active = category && categories.includes(category) ? category : null
  const items = all.filter((x) => matchesTemplate(x, pickLangWithFallback(lang, x.description) || x.description.en, needle, active))

  return (
    <>
      <PageHeader
        title={t.templates.title}
        description={t.templates.subtitle}
        actions={
          <>
            <IconInput
              icon={<Search />}
              placeholder={t.templates.search}
              aria-label={t.templates.search}
              value={filter}
              onChange={(e) => setFilter(e.target.value)}
              wrapperClassName="w-full sm:w-60"
            />
            <Button asChild>
              <Link to="/o/$org/projects/$project/compose" params={{ org, project }}>
                <FileCode2 />
                {t.compose.title}
              </Link>
            </Button>
          </>
        }
      />
      {categories.length > 0 && (
        <div role="group" aria-label={t.templates.categoryFilter} className="mb-4 flex flex-wrap gap-2">
          {[null, ...categories].map((c) => (
            <button
              key={c ?? 'all'}
              type="button"
              aria-pressed={active === c}
              onClick={() => setCategory(c)}
              className={cn(
                'inline-flex h-8 items-center rounded-full border border-border bg-surface px-3 text-base text-subtitle transition-colors duration-100 hover:bg-fill-weak hover:text-title focus-visible:shadow-[0_0_0_2px_var(--background),0_0_0_4px_var(--focus)]',
                active === c && 'border-primary bg-fill-weak text-title',
              )}
            >
              {c ? t.templates.categories[c] ?? c : t.templates.categoryAll}
            </button>
          ))}
        </div>
      )}
      {list.isPending ? (
        <div className="grid gap-3 sm:grid-cols-2 xl:grid-cols-3">
          {[0, 1, 2, 3, 4, 5].map((i) => (
            <div key={i} className="rounded-lg border border-border-light bg-surface p-4 shadow-xs">
              <Skeleton className="size-10 rounded-md" />
              <Skeleton className="mt-3 h-4 w-28" />
              <Skeleton className="mt-2 h-3 w-full" />
            </div>
          ))}
        </div>
      ) : list.isError ? (
        <ErrorState error={list.error} onRetry={() => list.refetch()} />
      ) : items.length === 0 ? (
        <EmptyState
          className="rounded-lg border border-dashed border-border bg-surface-medium"
          icon={needle || active ? Search : LayoutTemplate}
          title={needle || active ? t.templates.noMatch : t.templates.empty}
        />
      ) : (
        <div className="grid gap-3 sm:grid-cols-2 xl:grid-cols-3">
          {items.map((tpl) => (
            <button
              key={tpl.id}
              type="button"
              disabled={!canWrite}
              onClick={() => setChosen(tpl)}
              className="group flex min-w-0 flex-col rounded-lg border border-border-light bg-surface p-4 text-left shadow-xs transition-colors duration-100 hover:border-border hover:bg-fill-weak disabled:cursor-default disabled:hover:bg-surface"
            >
              <div className="flex items-start justify-between gap-3">
                <TemplateIcon tpl={tpl} />
                {tpl.database && (
                  <Badge tone="outline">
                    <Database />
                    {t.db.kinds[tpl.database.kind]}
                  </Badge>
                )}
              </div>
              <div className="mt-3 text-md font-medium text-title">{tpl.name}</div>
              <p className="mt-1 line-clamp-2 font-desc text-base text-description">{pickLangWithFallback(lang, tpl.description) || tpl.description.en}</p>
              <div className="mt-auto flex items-center justify-between gap-2 pt-4 font-desc text-sm text-description">
                <span>{t.templates.serviceCount(tpl.services.length + (tpl.database ? 1 : 0))}</span>
                <span className="inline-flex items-center gap-1 font-sans font-medium text-title opacity-0 transition-opacity group-hover:opacity-100 group-focus-visible:opacity-100">
                  {t.templates.use}
                  <ArrowRight className="size-3.5" />
                </span>
              </div>
            </button>
          ))}
        </div>
      )}
      {chosen && <TemplateInstallDialog key={chosen.id} org={org} project={project} tpl={chosen} onClose={() => setChosen(null)} />}
    </>
  )
}

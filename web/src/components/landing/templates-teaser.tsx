import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { useQuery } from '@tanstack/react-query'
import { ArrowRight } from 'lucide-react'
import { pickLangWithFallback, useLang } from '@/i18n'
import { useLandingText } from '@/i18n/landing'
import { usePublicTemplatesText } from '@/i18n/public-templates'
import { q } from '@/lib/queries'
import { resolveCategory } from '@/lib/template-categories'
import { cn } from '@/lib/utils'
import {
  filterAndSortTemplates,
  templateServiceCount,
} from '@/components/templates/catalog-logic'
import { TemplateCardIcon, TemplateStackBadges } from '@/components/templates/template-parts'
import '../templates/public-templates.css'
import { Section, SectionTitle, linkCls } from './parts'

/**
 * Compact 6-card homepage showcase linking visitors from / into the full /templates catalog.
 * Renders nothing when the catalog is empty or unreachable so the landing page never breaks.
 */
export function TemplatesTeaser() {
  const t = useLandingText()
  const pt = usePublicTemplatesText()
  const lang = useLang()
  const catalog = useQuery(q.publicTemplates())

  const all = React.useMemo(() => catalog.data ?? [], [catalog.data])
  const featured = React.useMemo(
    () =>
      filterAndSortTemplates(all, {
        query: '',
        category: null,
        db: 'all',
        sort: 'featured',
        categoryName: (c) => pt.categories[c] ?? c,
      }).slice(0, 6),
    [all, pt.categories],
  )

  if (featured.length === 0) return null

  return (
    <Section id="templates">
      <div className="mb-6 flex flex-wrap items-end justify-between gap-x-8 gap-y-4">
        <div className="min-w-0">
          <div className="mb-2 font-mono text-xs tracking-[0.04em] text-description">
            {t.tplTeaserEyebrow} · {all.length}
          </div>
          <SectionTitle>{t.tplTeaserTitle}</SectionTitle>
          <p className="m-0 mt-2 max-w-[620px] font-desc text-lg leading-[26px] text-description">
            {t.tplTeaserLead}
          </p>
        </div>
        <Link to="/templates" className={cn(linkCls, 'inline-flex min-h-11 items-center gap-1.5 text-base font-medium')}>
          <span>{t.tplTeaserAll(all.length)}</span>
          <ArrowRight className="size-4" strokeWidth={1.8} aria-hidden />
        </Link>
      </div>

      <div className="tpl-grid">
        {featured.map((tpl) => {
          const cat = resolveCategory(tpl)
          const desc = pickLangWithFallback(lang, tpl.description) || tpl.description.en
          return (
            <Link
              key={tpl.id}
              to="/templates"
              search={{ t: tpl.id }}
              className="tpl-cell px-6 pb-5 pt-[22px] text-left no-underline focus-visible:outline-none"
            >
              <div className="flex items-start justify-between gap-3">
                <div className="flex min-w-0 items-center gap-3">
                  <TemplateCardIcon tpl={tpl} />
                  <div className="min-w-0">
                    <div className="truncate text-[15.5px] font-medium tracking-[-0.01em] text-title">
                      {tpl.name}
                    </div>
                    <div className="mt-0.5 truncate font-mono text-[11px] text-description">
                      {cat ? pt.categories[cat] : tpl.id}
                    </div>
                  </div>
                </div>
                <div className="flex shrink-0 flex-wrap justify-end gap-1">
                  <TemplateStackBadges tpl={tpl} standaloneLabel={pt.standaloneLabel} />
                </div>
              </div>

              <p className="mt-3.5 line-clamp-2 font-desc text-base leading-[1.58] text-subtitle">{desc}</p>

              <div className="mt-auto pt-4">
                <div className="flex items-center justify-between gap-2 border-t border-border-light pt-3.5">
                  <span className="truncate font-mono text-[11.5px] text-description">
                    {pt.servicesUnit(templateServiceCount(tpl))} · {tpl.id}
                  </span>
                  <span className="tpl-arrow text-subtitle" aria-hidden>→</span>
                </div>
              </div>
            </Link>
          )
        })}
      </div>
    </Section>
  )
}

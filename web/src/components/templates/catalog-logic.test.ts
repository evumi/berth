import { describe, expect, it } from 'vitest'
import type { Template } from '@/lib/types'
import {
  cliInstallCommand,
  countByCategory,
  filterAndSortTemplates,
  mcpInstallCommand,
  templateDatabases,
  templateDbKinds,
  templateServiceCount,
  usedDatabaseKinds,
} from './catalog-logic'

function mk(overrides: Partial<Template> & Pick<Template, 'id' | 'name'>): Template {
  return {
    description: { en: `${overrides.name} description`, zh: `${overrides.name} 描述` },
    icon: overrides.id,
    services: [overrides.id],
    variables: [],
    ...overrides,
  }
}

describe('catalog-logic', () => {
  const sample: Template[] = [
    mk({
      id: 'zeta',
      name: 'Zeta App',
      category: 'other',
      services: ['zeta'],
    }),
    mk({
      id: 'n8n',
      name: 'n8n',
      category: 'automation',
      services: ['n8n'],
      databases: [{ name: 'n8n-pg', kind: 'postgres', link_to: ['n8n'], env_prefix: 'PG', bind: 'either' }],
    }),
    mk({
      id: 'immich',
      name: 'Immich',
      category: 'media',
      services: ['immich-server', 'immich-ml'],
      databases: [
        { name: 'immich-pg', kind: 'postgres', link_to: ['immich-server'], env_prefix: 'DB', bind: 'new' },
        { name: 'immich-redis', kind: 'redis', link_to: ['immich-server'], env_prefix: 'REDIS', bind: 'new' },
      ],
    }),
    mk({
      id: 'ghost',
      name: 'Ghost',
      category: 'cms',
      services: ['ghost'],
      database: { name: 'ghost-mysql', kind: 'mysql', link_to: ['ghost'] },
    }),
  ]

  it('normalizes both databases[] and legacy singular database', () => {
    expect(templateDatabases(sample[0]!)).toEqual([])
    expect(templateDatabases(sample[3]!)).toEqual([
      { name: 'ghost-mysql', kind: 'mysql', link_to: ['ghost'], env_prefix: 'DB', bind: 'new' },
    ])
    expect(templateDbKinds(sample[2]!)).toEqual(['postgres', 'redis'])
    expect(templateServiceCount(sample[2]!)).toBe(4)
    expect(
      templateServiceCount(
        mk({ id: 'blog', name: 'Blog', kind: 'git', services: [], database: { name: 'd2', kind: 'libsql', link_to: ['worker'] } }),
      ),
    ).toBe(2)
  })

  it('computes category and database counts', () => {
    expect(countByCategory(sample)).toEqual({ other: 1, automation: 1, media: 1, cms: 1 })
    expect(usedDatabaseKinds(sample)).toEqual(['postgres', 'mysql', 'redis'])
  })

  it('ranks featured apps before unranked ones and supports az & services sorting', () => {
    const featured = filterAndSortTemplates(sample, {
      query: '',
      category: null,
      db: 'all',
      sort: 'featured',
      categoryName: (c) => c,
    })
    expect(featured.map((x) => x.id)).toEqual(['n8n', 'immich', 'ghost', 'zeta'])

    const az = filterAndSortTemplates(sample, {
      query: '',
      category: null,
      db: 'all',
      sort: 'az',
      categoryName: (c) => c,
    })
    expect(az.map((x) => x.id)).toEqual(['ghost', 'immich', 'n8n', 'zeta'])

    const bySvc = filterAndSortTemplates(sample, {
      query: '',
      category: null,
      db: 'all',
      sort: 'services',
      categoryName: (c) => c,
    })
    expect(bySvc.map((x) => x.id)).toEqual(['zeta', 'ghost', 'n8n', 'immich'])
  })

  it('filters by query, category, and database kind', () => {
    const pgOnly = filterAndSortTemplates(sample, {
      query: '',
      category: null,
      db: 'postgres',
      sort: 'featured',
      categoryName: (c) => c,
    })
    expect(pgOnly.map((x) => x.id)).toEqual(['n8n', 'immich'])

    const standalone = filterAndSortTemplates(sample, {
      query: '',
      category: null,
      db: 'none',
      sort: 'featured',
      categoryName: (c) => c,
    })
    expect(standalone.map((x) => x.id)).toEqual(['zeta'])

    const bySearch = filterAndSortTemplates(sample, {
      query: 'redis',
      category: null,
      db: 'all',
      sort: 'featured',
      categoryName: (c) => c,
    })
    expect(bySearch.map((x) => x.id)).toEqual(['immich'])
  })

  it('formats authentic Berth CLI and MCP commands', () => {
    expect(cliInstallCommand('n8n')).toBe('berth project install-template --project <project> --template n8n')
    expect(mcpInstallCommand('n8n')).toBe(
      'berth_write({ command: "project install-template", args: { project: "<project>", template: "n8n" } })',
    )
  })
})

import { describe, expect, it } from 'vitest'
import { detailLines, exportFileName, groupPlan, hasSecrets, itemLabel, planWrites, type ImportPlan, type PlanItem } from './transfer'

const item = (p: Partial<PlanItem>): PlanItem => ({ kind: 'service', project: 'shop', name: 'web', status: 'create', action: 'create', ...p })

describe('transfer helpers', () => {
  it('detects a sealed secrets block in JSON and YAML', () => {
    expect(hasSecrets('{"apiVersion":"berth.dev/v1","secrets":{"alg":"scrypt+aes-256-gcm"}}')).toBe(true)
    expect(hasSecrets('{"apiVersion":"berth.dev/v1"}')).toBe(false)
    expect(hasSecrets('apiVersion: berth.dev/v1\nsecrets:\n  alg: scrypt+aes-256-gcm\n')).toBe(true)
    expect(hasSecrets('apiVersion: berth.dev/v1\nprojects: []\n')).toBe(false)
    expect(hasSecrets('{not json')).toBe(false)
  })

  it('groups a plan by project with the project row first', () => {
    const groups = groupPlan([
      item({ kind: 'variable', name: 'TOKEN' }),
      item({ kind: 'project', name: 'shop' }),
      item({ kind: 'domain', name: 'a.example.com', project: 'blog' }),
      item({ kind: 'service', name: 'api' }),
    ])
    expect(groups.map((g) => g.project)).toEqual(['shop', 'blog'])
    expect(groups[0]!.items.map((i) => i.kind)).toEqual(['project', 'service', 'variable'])
  })

  it('knows whether applying writes anything', () => {
    const plan = (items: PlanItem[]): ImportPlan => ({
      dry_run: true, conflict: 'skip', values: 'none', items, warnings: [],
      summary: { create: 0, update: 0, unchanged: 0, conflict: 0, skipped: 0 },
    })
    expect(planWrites(plan([item({ status: 'unchanged', action: 'none' }), item({ status: 'conflict', action: 'skip' })]))).toBe(false)
    expect(planWrites(plan([item({ status: 'update', action: 'rename' })]))).toBe(true)
  })

  it('labels rows and files', () => {
    expect(itemLabel(item({ kind: 'variable', service: 'web', name: 'TOKEN' }))).toBe('web · TOKEN')
    expect(itemLabel(item({ kind: 'config_file', service: 'web', name: '/etc/app.yml' }))).toBe('web · /etc/app.yml')
    expect(itemLabel(item({ kind: 'domain', service: 'web', name: 'shop.example.com' }))).toBe('shop.example.com → web')
    expect(exportFileName('shop')).toBe('berth-export-shop.json')
    expect(exportFileName(undefined)).toBe('berth-export.json')
    expect(detailLines({ source: { type: 'image', image: 'nginx:1' }, command: [], build: null })).toEqual(['source: {"type":"image","image":"nginx:1"}'])
  })
})

import { fileLanguage } from './worker'
import { describe, expect, it } from 'vitest'
import type { ServiceWithStatus } from './types'
import { artifactTags, defaultStaticForm, toStaticConfigInput } from '@/components/static-site-fields'
import {
  artifactMatches,
  production,
  sparklinePath,
  changeFile,
  decodeStaticText,
  editableFile,
  embedCode,
  localAssetPath,
  patchFiles,
  previewEntry,
  textLimit,
  validNewFile,
} from './artifacts'

describe('artifact drafts', () => {
  it('keeps the baseline immutable, restores edits, and sends only changed paths', () => {
    const original = new Map<string, string | null>()
    const edit = changeFile(original, 'doc.md', 'Hello', 'Hi', true)
    const removed = changeFile(edit, 'assets/img.png', null, undefined, true)
    const created = changeFile(removed, 'new.txt', '')
    expect(patchFiles(created)).toEqual({
      upsert: [
        { path: 'doc.md', content: 'Hello' },
        { path: 'new.txt', content: '' },
      ],
      delete: ['assets/img.png'],
    })
    expect(original.size).toBe(0)
    expect(edit.size).toBe(1)
    const undone = changeFile(changeFile(created, 'doc.md', 'Hi', 'Hi', true), 'new.txt', null)
    expect(patchFiles(undone)).toEqual({ upsert: [], delete: ['assets/img.png'] })
  })
  it('rejects traversal, reserved paths, collisions and binary data', () => {
    for (const path of [
      '/a.css',
      '../a.md',
      'a/b/../c.md',
      './a.txt',
      'bad\\a.txt',
      'C:/test.html',
      '.git/license.txt',
      '_berth/a.js',
      '_berth_manifest.json',
      'index.html',
      'index.html/child.js',
      'other.txt',
      'file.png',
    ]) {
      expect(validNewFile(path, ['index.html', 'other.txt/file.md']), path).toBe(false)
    }
    for (const ext of ['html', 'css', 'js', 'json', 'md', 'svg', 'csv'])
      expect(validNewFile('文章/file.' + ext, [])).toBe(true)
    expect(editableFile('a.txt', textLimit + 1)).toBe(false)
    expect(() => decodeStaticText(Uint8Array.of(0xff).buffer)).toThrow()
    expect(() => decodeStaticText(Uint8Array.of(0).buffer)).toThrow()
    expect(decodeStaticText(new TextEncoder().encode('\uFEFF标题').buffer)).toBe('\uFEFF标题')
    expect(fileLanguage('report.md')).toBe('markdown')
    expect(fileLanguage('ICON.SVG')).toBe('xml')
  })
  it('uses the HTML entry for asset edits and ignores removed entries', () => {
    const files = ['index.html', 'example.html', 'style.css']
    expect(previewEntry('style.css', files, new Map())).toBe('index.html')
    expect(previewEntry('style.css', files, new Map([['index.html', null]]))).toBe('example.html')
  })
  it('resolves only relative snapshot resources and escapes published embed URLs', () => {
    expect(localAssetPath('docs/index.html', '../assets/a%20b.css?x=1#id')).toBe('assets/a b.css')
    expect(localAssetPath('docs/index.html', '/assets/index.js')).toBe('assets/index.js')
    for (const url of [
      'https://evil.invalid/a',
      '//evil.invalid/a',
      'javascript:test',
      'data:text/html,x',
      '\\x.css',
      '%zz',
    ])
      expect(localAssetPath('index.html', url)).toBeUndefined()
    expect(embedCode('javascript:alert(1)')).toBe('')
    const result = embedCode('https://example.test/?q="x"&lang=ja')
    expect(result).toContain('q=%22x%22&amp;lang=ja')
    expect(result).toContain('sandbox="allow-scripts"')
    expect(result).not.toContain('allow-same-origin')
  })
})

describe('artifact settings and discovery', () => {
  it('keeps the Evumi default distinct from opt-out and explicit opt-in', () => {
    const form = defaultStaticForm()
    const initial = toStaticConfigInput(form)
    expect(initial).not.toHaveProperty('auto_evumi')
    for (const auto_evumi of [false, true]) {
      const current = { ...initial, auto_evumi }
      const existing = defaultStaticForm(current)
      expect(toStaticConfigInput(existing, current).auto_evumi).toBe(auto_evumi)
      existing.artifact.autoEvumi = null
      expect(toStaticConfigInput(existing, current)).toMatchObject({ auto_evumi: null })
    }
  })

  it('draws seven actual buckets and keeps an empty week on the baseline', () => {
    expect(sparklinePath([0, 1, 2, 4, 1, 0, 2])).toEqual([
      '0,26.00',
      '20,20.00',
      '40,14.00',
      '60,2.00',
      '80,20.00',
      '100,26.00',
      '120,14.00',
    ])
    expect(sparklinePath(Array(7).fill(0))?.every((p) => p.endsWith(',26.00'))).toBe(true)
    expect(sparklinePath([])).toBeUndefined()
    expect(sparklinePath([0, 0, -1, 0, 0, 0, 0])).toBeUndefined()
    expect(sparklinePath([0, 1, NaN, 0, 0, 0, 0])).toBeUndefined()
  })

  it('uses only the production entry for artifact links', () => {
    const prod = { kind: 'production', url: 'https://public.example' }
    const preview = { kind: 'preview', url: 'https://preview.example' }
    expect(production({ environments: [preview, prod] } as ServiceWithStatus)).toBe(prod)
    expect(production({ environments: [preview] } as ServiceWithStatus)).toBeUndefined()
  })

  it('preserves proxy flags and explicitly clears state, tags and proxies', () => {
    expect(artifactTags(' Team,TEAM， user    research , ')).toEqual(['team', 'user research'])
    const cfg = {
      ...toStaticConfigInput(defaultStaticForm()),
      state_enabled: true,
      state_public_write: true,
      tags: ['docs'],
      proxy_routes: [{ service_id: 'svc', prefix: '/api/', strip_prefix: true }],
    }
    const form = defaultStaticForm(cfg)
    expect(toStaticConfigInput(form, cfg)).toMatchObject(cfg)
    form.artifact.routes[0]!.strip_prefix = false
    expect(cfg.proxy_routes[0]!.strip_prefix).toBe(true)
    form.artifact.state = false
    form.artifact.tags = ''
    form.artifact.routes = []
    expect(toStaticConfigInput(form, cfg)).toMatchObject({
      state_enabled: false,
      state_public_write: false,
      tags: [],
      proxy_routes: [],
    })
  })
  it('filters by type, tag, keyword and expiry together', () => {
    const service = {
      name: 'example',
      kind: 'static',
      static: { artifact_kind: 'doc', title: 'Brief', tags: ['qa'], expires_at: '2026-06-01T00:00:00Z' },
    } as ServiceWithStatus
    const filters = { kind: 'doc', tag: 'qa', query: ' BRIEF ', expiry: 'active' }
    expect(artifactMatches(service, filters, 0)).toBe(true)
    expect(artifactMatches(service, filters, Date.parse('2026-06-01T00:00:00Z'))).toBe(false)
    for (const change of [{ kind: 'site' }, { tag: 'eng' }, { query: 'budget' }, { expiry: 'permanent' }])
      expect(artifactMatches(service, { ...filters, ...change }, 0)).toBe(false)
    expect(artifactMatches({ ...service, kind: 'http' }, filters, 0)).toBe(false)
  })
})

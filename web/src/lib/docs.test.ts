import { afterEach, describe, expect, it, vi } from 'vitest'
import { DocsDataError, commandMatches, docsDataLang, docsQueries, fetchDocsJson, fetchDocsMarkdown, docsTarget, filterGroups, flatCommands, isSearchShortcut, llmsPrompt, neighbors, parseDocsHref, shortName, twinPath, withHost, type CommandEntry, type CommandGroup } from './docs'

const cmd = (name: string, use = '', aliases: string[] = []): CommandEntry => ({
  name, slug: name.replace(/ /g, '-'), use, aliases, method: 'GET', path: '/api/v1/x', scope: 'read', readOnly: true, destructive: false, highRisk: false, mcpTool: 'berth_read',
})
const groups: CommandGroup[] = [
  { name: 'whoami', use: '', commands: [cmd('whoami', 'Show your account')] },
  { name: 'deployment', use: '', commands: [cmd('deployment create', 'Queue a deployment', ['deploy']), cmd('deployment get', 'Show one deployment'), cmd('deployment watch', 'Follow a build')] },
  { name: 'service', use: '', commands: [cmd('service list', 'List services'), cmd('service get', 'Show a service')] },
]

describe('withHost', () => {
  it('replaces the placeholder host everywhere, keeping the page scheme', () => {
    const text = 'berth login --panel https://berth.example.com\nPOST https://berth.example.com/api/v1/x\nbrew berth.example.com'
    expect(withHost(text, 'panel.acme.io')).toBe('berth login --panel https://panel.acme.io\nPOST https://panel.acme.io/api/v1/x\nbrew panel.acme.io')
    expect(withHost('https://berth.example.com/mcp', 'localhost:5173', 'http:')).toBe('http://localhost:5173/mcp')
  })
  it('leaves text alone without a host or when the host is the placeholder', () => {
    expect(withHost('https://berth.example.com', '')).toBe('https://berth.example.com')
    expect(withHost('https://berth.example.com', 'berth.example.com')).toBe('https://berth.example.com')
  })
})

describe('docsTarget', () => {
  it('resolves the fixed docs URLs', () => {
    expect(docsTarget('cli/install')).toEqual({ kind: 'guide', path: 'cli/install' })
    expect(docsTarget('cli/ci')).toEqual({ kind: 'guide', path: 'cli/ci' })
    expect(docsTarget('cli/action')).toEqual({ kind: 'guide', path: 'cli/action' })
    expect(docsTarget('mcp/secrets/')).toEqual({ kind: 'guide', path: 'mcp/secrets' })
    expect(docsTarget('apps/headers')).toEqual({ kind: 'guide', path: 'apps/headers' })
    expect(docsTarget('apps/services')).toEqual({ kind: 'guide', path: 'apps/services' })
    expect(docsTarget('apps/static-sites')).toEqual({ kind: 'guide', path: 'apps/static-sites' })
    expect(docsTarget('apps/sandboxes')).toEqual({ kind: 'guide', path: 'apps/sandboxes' })
    expect(docsTarget('platform/architecture')).toEqual({ kind: 'guide', path: 'platform/architecture' })
    expect(docsTarget('platform/plugins')).toEqual({ kind: 'guide', path: 'platform/plugins' })
    for (const path of ['platform/waf', 'platform/waf-detection', 'platform/waf-reference', 'platform/extensions', 'platform/geo-routing']) expect(docsTarget(path)).toEqual({ kind: 'guide', path })
    expect(docsTarget('platform/otel')).toEqual({ kind: 'guide', path: 'platform/otel' })
    expect(docsTarget('platform/notifications')).toEqual({ kind: 'guide', path: 'platform/notifications' })
    expect(docsTarget('platform/podman')).toEqual({ kind: 'guide', path: 'platform/podman' })
    expect(docsTarget('platform/cloud-compute')).toEqual({ kind: 'guide', path: 'platform/cloud-compute' })
    expect(docsTarget('platform/github-runners')).toEqual({ kind: 'guide', path: 'platform/github-runners' })
    expect(docsTarget('platform/benchmark')).toEqual({ kind: 'guide', path: 'platform/benchmark' })
    expect(docsTarget('commands')).toEqual({ kind: 'index' })
    expect(docsTarget('commands/deployment-create')).toEqual({ kind: 'command', slug: 'deployment-create' })
  })
  it('does not accept anything else', () => {
    for (const p of ['', undefined, 'cli', 'cli/nope', 'commands/a/b', 'commands/../x', 'commands/Deploy', 'zh/cli/install']) expect(docsTarget(p)).toEqual({ kind: 'unknown' })
  })
})

describe('paths', () => {
  it('puts Chinese twins under /docs/zh and maps ja/es to English twins and data bundles', () => {
    expect(twinPath('cli/install', 'en')).toBe('/docs/cli/install.md')
    expect(twinPath('commands', 'zh')).toBe('/docs/zh/commands.md')
    expect(twinPath('cli/install', 'ja')).toBe('/docs/cli/install.md')
    expect(twinPath('cli/install', 'es')).toBe('/docs/cli/install.md')
    expect(docsDataLang('zh')).toBe('zh')
    expect(docsDataLang('en')).toBe('en')
    expect(docsDataLang('ja')).toBe('en')
    expect(docsDataLang('es')).toBe('en')
  })
  it('parses site-relative docs links', () => {
    expect(parseDocsHref('/docs/commands/deployment-watch')).toEqual({ path: 'commands/deployment-watch', hash: '' })
    expect(parseDocsHref('/docs/cli/login#device')).toEqual({ path: 'cli/login', hash: '#device' })
    expect(parseDocsHref('/docs')).toEqual({ path: '', hash: '' })
    expect(parseDocsHref('/llms.txt')).toBeNull()
    expect(parseDocsHref('https://example.com/docs/x')).toBeNull()
  })
  it('fills the prompt', () => {
    expect(llmsPrompt('Read {url} for {panel}.', 'https://p/docs/x.md', 'https://p')).toBe('Read https://p/docs/x.md for https://p.')
  })
})

describe('nav filtering', () => {
  it('keeps every group for an empty query', () => {
    expect(filterGroups(groups, '  ').map((g) => g.name)).toEqual(['whoami', 'deployment', 'service'])
    expect(filterGroups(groups, '')[0]!.single).toBe(true)
    expect(filterGroups(groups, '')[1]!.single).toBe(false)
  })
  it('matches name, alias and summary, and drops empty groups', () => {
    expect(filterGroups(groups, 'deploy').map((g) => [g.name, g.commands.length])).toEqual([['deployment', 3]])
    expect(filterGroups(groups, 'get').flatMap((g) => g.commands.map((c) => c.name))).toEqual(['deployment get', 'service get'])
    expect(filterGroups(groups, 'follow').flatMap((g) => g.commands.map((c) => c.name))).toEqual(['deployment watch'])
    expect(filterGroups(groups, 'nothing')).toEqual([])
  })
  it('needs every word to match', () => {
    expect(commandMatches(groups[1]!.commands[0]!, 'deployment queue')).toBe(true)
    expect(commandMatches(groups[1]!.commands[0]!, 'deployment service')).toBe(false)
  })
  it('names a command inside its group and walks neighbours in order', () => {
    expect(shortName(groups[1]!.commands[0]!, 'deployment')).toBe('create')
    expect(shortName(groups[0]!.commands[0]!, 'whoami')).toBe('whoami')
    const flat = flatCommands(groups)
    expect(flat).toHaveLength(6)
    expect(neighbors(flat, 0).prev).toBeUndefined()
    expect(neighbors(flat, 2).prev?.name).toBe('deployment create')
    expect(neighbors(flat, 5).next).toBeUndefined()
    expect(neighbors(flat, -1)).toEqual({ prev: undefined, next: undefined })
  })
})

describe('search shortcut', () => {
  const key = (over: object) => ({ key: '/', metaKey: false, ctrlKey: false, altKey: false, defaultPrevented: false, target: { tagName: 'BODY' }, ...over })
  it('fires on a bare slash outside fields', () => {
    expect(isSearchShortcut(key({}))).toBe(true)
  })
  it('stays out of the way while typing or with modifiers', () => {
    expect(isSearchShortcut(key({ target: { tagName: 'INPUT' } }))).toBe(false)
    expect(isSearchShortcut(key({ target: { tagName: 'DIV', isContentEditable: true } }))).toBe(false)
    expect(isSearchShortcut(key({ ctrlKey: true }))).toBe(false)
    expect(isSearchShortcut(key({ key: 'a' }))).toBe(false)
    expect(isSearchShortcut(key({ defaultPrevented: true }))).toBe(false)
  })
})

describe('docs data errors', () => {
  afterEach(() => vi.unstubAllGlobals())
  const answer = (status: number, body = '{}') => vi.stubGlobal('fetch', vi.fn(async () => new Response(body, { status })))

  it('calls only a 404 or the app shell "missing data"', async () => {
    answer(404)
    await expect(fetchDocsJson('/docs/commands.json')).rejects.toBeInstanceOf(DocsDataError)
    answer(200, '<!doctype html><html></html>')
    await expect(fetchDocsMarkdown('/docs/cli/install.md')).rejects.toBeInstanceOf(DocsDataError)
  })

  it('keeps server and network failures as ordinary, retryable errors', async () => {
    answer(502)
    await expect(fetchDocsJson('/docs/commands.json')).rejects.not.toBeInstanceOf(DocsDataError)
    vi.stubGlobal('fetch', vi.fn(async () => { throw new TypeError('Failed to fetch') }))
    await expect(fetchDocsJson('/docs/commands.json')).rejects.toBeInstanceOf(TypeError)
  })

  it('routes ja and es docs data queries to the en bundle instead of 404ing', async () => {
    const fetchMock = vi.fn(async () => new Response('{}', { status: 200 }))
    vi.stubGlobal('fetch', fetchMock)

    const zhGuides = docsQueries.guides('zh')
    const jaGuides = docsQueries.guides('ja')
    const esGuides = docsQueries.guides('es')
    expect(zhGuides.queryKey).toEqual(['docs', 'guides', 'zh'])
    expect(jaGuides.queryKey).toEqual(['docs', 'guides', 'en'])
    expect(esGuides.queryKey).toEqual(['docs', 'guides', 'en'])

    const jaCmd = docsQueries.command('ja', 'deploy')
    const esCmd = docsQueries.command('es', 'deploy')
    expect(jaCmd.queryKey).toEqual(['docs', 'command', 'en', 'deploy'])
    expect(esCmd.queryKey).toEqual(['docs', 'command', 'en', 'deploy'])

    await (jaGuides.queryFn as () => Promise<unknown>)()
    await (esCmd.queryFn as () => Promise<unknown>)()
    expect(fetchMock).toHaveBeenNthCalledWith(1, '/docs/data/en/guides.json', expect.any(Object))
    expect(fetchMock).toHaveBeenNthCalledWith(2, '/docs/data/en/commands/deploy.json', expect.any(Object))
  })
})

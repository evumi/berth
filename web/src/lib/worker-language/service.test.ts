import { afterEach, describe, expect, it } from 'vitest'
import types from 'virtual:worker-language-types'
import { WorkerLanguageService } from './service'
import type { LanguageProject } from './protocol'

const services: WorkerLanguageService[] = []
const create = (project: LanguageProject) => { const service = new WorkerLanguageService(types); services.push(service); service.update(project); return service }
const project = (content: string, rest: LanguageProject['files'] = [], dependencies = {}): LanguageProject => ({ files: [{ path: 'functions/main.ts', content }, ...rest], dependencies })
const messages = (service: WorkerLanguageService) => service.run('diagnostics', 'functions/main.ts', 0).map((diagnostic) => diagnostic.message)
afterEach(() => { for (const service of services) service.dispose(); services.length = 0 })

describe('browser TypeScript language service', () => {
  it('links project sources and real SDK declarations, and removes project links after rename/deletion', () => {
    const content = "import { greeting } from '@/lib/greeting'\nimport { queue } from '@evumi/berth'\nconst ordinary = '@/lib/greeting'"
    const position = content.indexOf('@/lib/greeting') + 3
    const service = create(project(content, [{ path: 'lib/greeting.ts', content: 'export const greeting = "draft"' }]))
    expect(service.run('definition', 'functions/main.ts', position)).toMatchObject({ path: 'lib/greeting.ts' })
    expect(service.run('hover', 'functions/main.ts', position)).toMatchObject({ display: 'lib/greeting.ts', target: { path: 'lib/greeting.ts' } })
    const sdk = content.indexOf('@evumi/berth') + 3
    const sdkDefinition = service.run('definition', 'functions/main.ts', sdk)
    expect(sdkDefinition).toMatchObject({ readOnly: true, path: '/node_modules/@evumi/berth/index.d.ts' })
    expect(service.run('hover', 'functions/main.ts', sdk)?.target).toMatchObject({ readOnly: true })
    expect(service.run('declaration', sdkDefinition!.path, 0)?.content).toContain('createClient')
    expect(service.run('hover', 'functions/main.ts', content.lastIndexOf('@/lib/greeting') + 3)?.target).toBeUndefined()
    service.update(project(content, [{ path: 'lib/renamed.ts', content: 'export const greeting = "draft"' }]))
    expect(service.run('definition', 'functions/main.ts', position)).toBeNull()
    expect(service.run('hover', 'functions/main.ts', position)?.target).toBeUndefined()
    const renamed = content.replace('@/lib/greeting', '@/lib/renamed')
    service.update(project(renamed, [{ path: 'lib/renamed.ts', content: 'export const greeting = "draft"' }]))
    expect(service.run('hover', 'functions/main.ts', position)?.target?.path).toBe('lib/renamed.ts')
    service.update(project(renamed))
    expect(service.run('hover', 'functions/main.ts', position)?.target).toBeUndefined()
  })

  it('keeps quoted dotted property signatures, multiline types and their TypeScript display parts', () => {
    const content = 'const rules = {"eventJson.markers.responseBuiltAt": {$exists: true}}\n'
    const service = create(project(content))
    const hover = service.run('hover', 'functions/main.ts', content.indexOf('eventJson') + 3)
    expect(hover?.display).toBe('(property) "eventJson.markers.responseBuiltAt": {\n    $exists: boolean;\n}')
    expect(hover?.displayParts).toEqual(expect.arrayContaining([{ text: '"eventJson.markers.responseBuiltAt"', kind: 'propertyName' }, { text: 'boolean', kind: 'keyword' }, { text: '\n', kind: 'lineBreak' }]))
    expect(hover?.displayParts?.map((part) => part.text).join('')).toBe(hover?.display)
  })

  it('opens real SDK symbol declarations on demand and gates optional SDK declarations by dependencies', () => {
    const content = "import { openBunDocumentStore } from '@evumi/berth/documents/bun'\nimport { config } from '@evumi/berth-config'\nimport { z } from 'zod'\nexport { openBunDocumentStore }"
    const service = create(project(content))
    const symbol = service.run('definition', 'functions/main.ts', content.indexOf('openBunDocumentStore') + 3)
    expect(symbol).toMatchObject({ path: '/node_modules/@evumi/berth/documents/bun.d.ts', readOnly: true })
    const declaration = service.run('declaration', symbol!.path, 0)
    expect(declaration?.content).toContain('openBunDocumentStore(filename: string): Promise<OwnedDocumentStore>')
    expect(service.run('definition', 'functions/main.ts', content.indexOf("'zod'") + 2)).toBeNull()
    expect(service.run('declaration', '/typescript/lib.dom.d.ts', 0)).toBeNull()
    expect(service.run('declaration', '/node_modules/@evumi/berth-config/index.d.ts', 0)).toBeNull()
    service.update(project(content, [], { '@evumi/berth-config': '0.0.1' }))
    expect(service.run('definition', 'functions/main.ts', content.indexOf('@evumi/berth-config') + 3)).toMatchObject({ readOnly: true })
    expect(service.run('declaration', '/node_modules/@evumi/berth-config/index.d.ts', 0)?.content).toContain('ConfigClient')
    service.update(project(content))
    expect(service.run('declaration', '/node_modules/@evumi/berth-config/index.d.ts', 0)).toBeNull()
  })

  it('resolves @/ imports from unsaved files, diagnoses types, completes members, shows docs and follows definitions', () => {
    const content = "import { item } from '@/lib/items'\nconst wrong: number = item.title\nitem."
    const service = create(project(content, [{ path: 'lib/items.ts', content: '/** Shared project record. */\nexport const item = { title: "draft", count: 1 }' }]))
    expect(messages(service)).toContain("TS2322: Type 'string' is not assignable to type 'number'.")
    expect(messages(service).some((message) => message.includes('Cannot find module'))).toBe(false)
    expect(service.run('completions', 'functions/main.ts', content.length).map((entry) => entry.label)).toEqual(expect.arrayContaining(['title', 'count']))
    const info = service.run('hover', 'functions/main.ts', content.indexOf('item.title'))
    expect(info?.display).toContain('title: string')
    expect(info?.documentation).toContain('Shared project record')
    expect(service.run('definition', 'functions/main.ts', content.indexOf('item.title'))).toMatchObject({ path: 'lib/items.ts' })
    service.update(project(content.replace('item.title', 'item.count').replace(/\nitem\.$/, ''), [{ path: 'lib/items.ts', content: 'export const item = { count: 2 }' }]))
    expect(messages(service)).toEqual([])
  })

  it('lists virtual @/ paths and completes in the middle of an SDK member', () => {
    const pathSource = "import { greeting } from '@/lib/'"
    const service = create(project(pathSource, [{ path: 'lib/greeting.ts', content: 'export const greeting = 1' }]))
    expect(service.run('completions', 'functions/main.ts', pathSource.length - 1).map((entry) => entry.label)).toContain('greeting')
    const member = "import type { FunctionContext } from '@evumi/berth/worker'\nfunction test(ctx: FunctionContext) { ctx.query }"
    service.update(project(member))
    expect(service.run('completions', 'functions/main.ts', member.length - 4).map((entry) => entry.label)).toContain('query')
    const directory = "import {} from '@/lib/'"
    service.update(project(directory, [{ path: 'lib/old/module.ts', content: 'export const x = 1' }]))
    expect(service.run('completions', 'functions/main.ts', directory.length - 1).map((entry) => entry.label)).toContain('old')
    service.update(project(directory, [{ path: 'lib/new/module.ts', content: 'export const x = 1' }]))
    expect(service.run('completions', 'functions/main.ts', directory.length - 1).map((entry) => entry.label)).not.toContain('old')
    expect(service.run('completions', 'functions/main.ts', directory.length - 1).map((entry) => entry.label)).toContain('new')
  })

  it('uses generated SDK declarations to validate contexts, queues, alarms, lifecycle and document generics', () => {
    const content = `import type { FunctionContext, WorkerLifecycle } from '@evumi/berth/worker'
import { queue, alarm, type Handlers } from '@evumi/berth'
import { openBunDocumentStore } from '@evumi/berth/documents/bun'
import { openLibSQLDocumentStore } from '@evumi/berth/documents/libsql'
const handlers: Handlers = { scheduled(controller) { console.log(controller.name) } }
const hooks: WorkerLifecycle = { onStart(runtime) { runtime.state.set('started', runtime.startedAt) } }
export async function GET(ctx: FunctionContext) {
  const db = await openBunDocumentStore(Bun.env.BERTH_SQLITE_PATH ?? '/data/worker.sqlite')
  const remote = await openLibSQLDocumentStore({ url: Bun.env.LIBSQL_URL!, authToken: Bun.env.LIBSQL_AUTH_TOKEN })
  const items = remote.collection<{ title: string }>('items')
  await items.insertOne({ title: 123 })
  await queue('jobs').send({ query: ctx.query.get('q') }, { delaySeconds: 'bad' })
  await alarm('wake').setAlarm(new Date())
  return db.collection('items').find().limit(2).toArray()
}`
    const service = create(project(content))
    const errors = messages(service)
    expect(errors).toHaveLength(2)
    expect(errors.every((message) => message.includes('not assignable'))).toBe(true)
    const position = content.indexOf('.find()') + 1
    expect(service.run('completions', 'functions/main.ts', position).map((entry) => entry.label)).toContain('insertOne')
    expect(service.run('details', 'functions/main.ts', position, 'insertOne')?.display).toContain('insertedId: string')
    const hover = service.run('hover', 'functions/main.ts', content.indexOf('items.insertOne'))
    expect(hover?.display).toContain('title: string')
  })

  it('loads real Web and Bun env, SQLite, Redis and S3 declarations', () => {
    const service = create(project(`import { Database } from 'bun:sqlite'
import { RedisClient, S3Client } from 'bun'
const db = new Database(':memory:')
const rows = db.query<{ title: string }, []>('select title from items').all()
const title: number = rows[0].title
const redis = new RedisClient(Bun.env.REDIS_URL)
const object = new S3Client({ bucket: Bun.env.BERTH_S3_BUCKET }).file('hello.txt')
const response: Response = new Response(await object.text())
await redis.set('status', response.status.toString())
const url: URL = new URL('https://example.com')
const invalid: string = Bun.env.PORT
`))
    expect(messages(service)).toEqual(expect.arrayContaining([
      "TS2322: Type 'string' is not assignable to type 'number'.",
      "TS2322: Type 'string | undefined' is not assignable to type 'string'.\n  Type 'undefined' is not assignable to type 'string'.",
    ]))
    expect(messages(service)).toHaveLength(2)
    service.update(project('Bun.env.'))
    expect(service.run('completions', 'functions/main.ts', 'Bun.env.'.length).map((entry) => entry.label)).toEqual(expect.arrayContaining(['BERTH_CONFIG_URL', 'BERTH_KV_PREFIX', 'BERTH_S3_BUCKET', 'LIBSQL_URL']))
  })

  it('makes berth-config available only when explicitly added, and leaves external npm imports unresolved', () => {
    const content = "import { config } from '@evumi/berth-config'\nimport { z } from 'zod'\nconst value: number = await config.get<string>('x')"
    const service = create(project(content))
    expect(messages(service).some((message) => message.includes("Cannot find module '@evumi/berth-config'"))).toBe(true)
    service.update(project(content, [], { '@evumi/berth-config': '0.0.1', zod: '^4.0.0' }))
    expect(messages(service).some((message) => message.includes("Cannot find module '@evumi/berth-config'"))).toBe(false)
    expect(messages(service).some((message) => message.includes("Cannot find module 'zod'"))).toBe(true)
    expect(messages(service).some((message) => message.includes('not assignable'))).toBe(true)
    service.update(project(content))
    expect(messages(service).some((message) => message.includes("Cannot find module '@evumi/berth-config'"))).toBe(true)
  })

  it('removes deleted/renamed module caches and isolates independent projects', () => {
    const content = "import { secret } from '@/lib/secret'\nexport const result: number = secret"
    const a = create(project(content, [{ path: 'lib/secret.ts', content: 'export const secret = 1' }]))
    expect(messages(a)).toEqual([])
    const b = create(project(content))
    expect(messages(b).some((message) => message.includes('Cannot find module'))).toBe(true)
    a.update(project(content, [{ path: 'lib/renamed.ts', content: 'export const secret = 2' }]))
    expect(messages(a).some((message) => message.includes('Cannot find module'))).toBe(true)
    a.update(project(content.replace('@/lib/secret', '@/lib/renamed'), [{ path: 'lib/renamed.ts', content: 'export const secret = 2' }]))
    expect(messages(a)).toEqual([])
    expect(messages(b).some((message) => message.includes('Cannot find module'))).toBe(true)
  })
})

import { describe, expect, it } from 'vitest'
import { execFileSync } from 'node:child_process'
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { alarmSnippets, buildBody, checkQueueForm, jsName, parseDelay, queueBody, queueSnippets, showBody, type QueueForm } from './queues'
import type { Queue } from './types'

const form = (p: Partial<QueueForm> = {}): QueueForm => ({
  name: 'emails',
  mode: 'push',
  consumer_service_id: 'svc_worker',
  path: '/jobs/emails',
  max_batch_size: '10',
  max_batch_timeout: '5',
  concurrency: '10',
  max_attempts: '5',
  timeout_seconds: '30',
  retention_seconds: 604800,
  route_to_consumers: false,
  ...p,
})

describe('checkQueueForm', () => {
  it.each([
    [{ name: '' }, 'name', 'nameRequired'],
    [{ name: 'Emails' }, 'name', 'nameFormat'],
    [{ name: '-x' }, 'name', 'nameFormat'],
    [{ name: 'a'.repeat(64) }, 'name', 'nameFormat'],
    [{ consumer_service_id: '' }, 'consumer_service_id', 'consumerRequired'],
    [{ path: 'jobs' }, 'path', 'pathFormat'],
    [{ path: '/a b' }, 'path', 'pathFormat'],
    [{ path: '/' + 'a'.repeat(512) }, 'path', 'pathFormat'],
    [{ max_batch_size: '0' }, 'max_batch_size', 'range'],
    [{ max_batch_timeout: '61' }, 'max_batch_timeout', 'range'],
    [{ concurrency: '101' }, 'concurrency', 'range'],
    [{ max_attempts: '21' }, 'max_attempts', 'range'],
    [{ timeout_seconds: '1.5' }, 'timeout_seconds', 'range'],
  ] as const)('%o → %s %s', (p, field, error) => {
    expect(checkQueueForm(form(p), true)).toEqual({ field, error })
  })
  it('accepts the defaults, a query in the path, and pull without a consumer', () => {
    expect(checkQueueForm(form(), true)).toBeUndefined()
    expect(checkQueueForm(form({ path: '/jobs?kind=a', max_batch_timeout: '0' }), true)).toBeUndefined()
    expect(checkQueueForm(form({ mode: 'pull', consumer_service_id: '', path: '' }), true)).toBeUndefined()
    // The name is not checked when editing.
    expect(checkQueueForm(form({ name: '' }), false)).toBeUndefined()
  })
})

describe('queueBody', () => {
  const prev: Queue = {
    name: 'emails',
    mode: 'push',
    consumer_service_id: 'svc_worker',
    consumer_service_name: 'worker',
    path: '/jobs/emails',
    max_batch_size: 10,
    max_batch_timeout: 5,
    concurrency: 10,
    max_attempts: 5,
    timeout_seconds: 30,
    retention_seconds: 604800,
    created_at: '',
    updated_at: '',
    stats: null,
  }
  it('sends everything for a new queue and only changes for an edit', () => {
    expect(queueBody(form({ name: ' emails ' }))).toMatchObject({ name: 'emails', mode: 'push', concurrency: 10, retention_seconds: 604800 })
    expect(queueBody(form({ concurrency: '4' }), prev)).toEqual({ concurrency: 4 })
    expect(queueBody(form(), prev)).toEqual({})
    expect(queueBody(form({ mode: 'pull' }), prev)).toEqual({ mode: 'pull' })
    expect(queueBody(form({ mode: 'pull' }))).not.toHaveProperty('consumer_service_id')
    // route_to_consumers: absent while off and unchanged, sent when turned on or off again.
    expect(queueBody(form({ name: 'a' }))).not.toHaveProperty('route_to_consumers')
    expect(queueBody(form({ name: 'a', route_to_consumers: true }))).toMatchObject({ route_to_consumers: true })
    expect(queueBody(form({ route_to_consumers: true }), prev)).toEqual({ route_to_consumers: true })
    expect(queueBody(form({ route_to_consumers: false }), { ...prev, route_to_consumers: true })).toEqual({ route_to_consumers: false })
    expect(queueBody(form({ route_to_consumers: true }), { ...prev, route_to_consumers: true })).toEqual({})
  })
})

describe('parseDelay', () => {
  it.each([
    ['', { ok: true }],
    ['30', { ok: true, seconds: 30 }],
    ['30s', { ok: true, seconds: 30 }],
    ['5m', { ok: true, seconds: 300 }],
    ['1h30m', { ok: true, seconds: 5400 }],
    ['604800', { ok: true, seconds: 604800 }],
    ['604801', { ok: false }],
    ['169h', { ok: false }],
    ['soon', { ok: false }],
    ['-5', { ok: false }],
  ] as const)('%s', (s, want) => expect(parseDelay(s)).toEqual(want))
})

describe('message bodies', () => {
  it('builds json, text and bytes bodies', () => {
    expect(buildBody('json', '{"a":1}')).toEqual({ ok: true, body: { a: 1 } })
    expect(buildBody('json', '{')).toEqual({ ok: false, error: 'json' })
    expect(buildBody('text', 'hi')).toEqual({ ok: true, body: 'hi' })
    expect(buildBody('bytes', 'aGk=\n')).toEqual({ ok: true, body: 'aGk=' })
    expect(buildBody('bytes', 'nope!')).toEqual({ ok: false, error: 'base64' })
    expect(buildBody('text', 'x'.repeat(256 * 1024 + 1))).toEqual({ ok: false, error: 'tooLarge' })
  })
  it('shows them back', () => {
    expect(showBody({ a: 1 })).toEqual({ text: '{\n  "a": 1\n}', kind: 'json' })
    expect(showBody('hi', 'text')).toEqual({ text: 'hi', kind: 'text' })
    expect(showBody('aGk=', 'bytes')).toEqual({ text: 'hi', kind: 'bytesText' })
    expect(showBody('AAEC//4K', 'bytes')).toEqual({ text: 'AAEC//4K', kind: 'bytes' })
  })
})

describe('snippets', () => {
  it('use the queue name and consumer path', () => {
    expect(jsName('webhooks-out')).toBe('webhooksOut')
    expect(jsName('9lives')).toBe('q9lives')
    const s = queueSnippets('webhooks-out', '/hooks?x=1')
    expect(s.publish.find((x) => x.id === 'sdk')!.code).toContain("const webhooksOut = queue('webhooks-out')")
    expect(s.publish.find((x) => x.id === 'curl')!.code).toContain('$BERTH_CONFIG_URL/v1/queues/webhooks-out/messages')
    expect(s.consume.find((x) => x.id === 'node')!.code).toContain("app.post('/hooks', toNodeHandler(handler))")
    expect(s.pull.find((x) => x.id === 'curl')!.code).toContain('/v1/queues/webhooks-out/messages/ack')
    expect(alarmSnippets('/alarms').receive.find((x) => x.id === 'python')!.code).toContain('@app.post("/alarms")')
  })

  // The hand-rolled Python check must agree with the SDKs on sdk/testdata/signature-vectors.json.
  const vectors = fileURLToPath(new URL('../../../sdk/testdata/signature-vectors.json', import.meta.url))
  let python = ''
  try {
    execFileSync('python3', ['--version'])
    readFileSync(vectors)
    python = 'python3'
  } catch {
    // no python3 or no vectors here
  }
  it.skipIf(!python)('the Python verify() passes the shared signature vectors', () => {
    const code = queueSnippets('emails').consume.find((x) => x.id === 'python')!.code
    const verify = code.slice(code.indexOf('def verify'), code.indexOf('\n\n@app.post'))
    const prog = `import base64, hashlib, hmac, json, sys, time
${verify.replace('SECRET, t.encode()', 'secret, t.encode()').replace('def verify(header: str, body: bytes, tolerance: int = 300) -> bool:', 'def verify(header, body, secret, tolerance=300):')}

bad = []
for v in json.load(open(sys.argv[1])):
    time.time = lambda: v["now"]
    got = verify(v["header"], base64.b64decode(v["body_base64"]), v["secret"].encode())
    if got != v["valid"]:
        bad.append(v["name"])
print(json.dumps(bad))`
    const out = execFileSync(python, ['-c', prog, vectors], { encoding: 'utf8' })
    expect(JSON.parse(out)).toEqual([])
  })
})

// The official Cloudflare SDK (pinned in package.json) against Berth's Cloudflare Queues
// compatibility API. Only the base URL and the token differ from talking to Cloudflare.
//
// The Go test internal/queues/cfcompat TestOfficialCloudflareSDK starts a server on a real
// Valkey and runs this file with:
//   CF_BASE_URL  e.g. http://127.0.0.1:PORT/client/v4
//   CF_TOKEN     the bearer token
//   CF_ACCOUNT   the account id (a Berth project id, or anything)
//   CF_QUEUE     a pull queue, empty at the start
import test from 'node:test'
import assert from 'node:assert/strict'
import Cloudflare from 'cloudflare'

const { CF_BASE_URL, CF_TOKEN, CF_ACCOUNT, CF_QUEUE } = process.env
if (!CF_BASE_URL || !CF_TOKEN || !CF_ACCOUNT || !CF_QUEUE) {
  throw new Error('set CF_BASE_URL, CF_TOKEN, CF_ACCOUNT and CF_QUEUE')
}

const cf = new Cloudflare({ apiToken: CF_TOKEN, baseURL: CF_BASE_URL, maxRetries: 0 })
const account_id = CF_ACCOUNT
const b64 = (s) => Buffer.from(s, 'base64').toString('utf8')

test('push, bulkPush, pull and ack with the official SDK', async () => {
  // client.queues.messages.push: a JSON body (the default content type) and a text body.
  const pushed = await cf.queues.messages.push(CF_QUEUE, { account_id, body: { greeting: 'hello' } })
  assert.equal(typeof pushed, 'object')
  await cf.queues.messages.push(CF_QUEUE, { account_id, body: 'plain text', content_type: 'text' })

  // client.queues.messages.bulkPush, with one delayed message.
  await cf.queues.messages.bulkPush(CF_QUEUE, {
    account_id,
    messages: [
      { body: { n: 1 } },
      { body: 'two', content_type: 'text' },
      { body: { later: true }, delay_seconds: 600 },
    ],
  })

  // client.queues.messages.pull: json bodies come back base64, text as is.
  const pulled = await cf.queues.messages.pull(CF_QUEUE, { account_id, batch_size: 10, visibility_timeout_ms: 30_000 })
  assert.equal(pulled.messages.length, 4)
  assert.equal(pulled.message_backlog_count, 5)
  const [m0, m1, m2, m3] = pulled.messages
  assert.deepEqual(JSON.parse(b64(m0.body)), { greeting: 'hello' })
  assert.equal(m0.metadata['CF-Content-Type'], 'json')
  assert.equal(m1.body, 'plain text')
  assert.equal(m1.metadata['CF-Content-Type'], 'text')
  assert.deepEqual(JSON.parse(b64(m2.body)), { n: 1 })
  assert.equal(m3.body, 'two')
  for (const m of pulled.messages) {
    assert.equal(m.attempts, 1)
    assert.equal(typeof m.id, 'string')
    assert.equal(typeof m.lease_id, 'string')
    assert.ok(m.timestamp_ms > 1_700_000_000_000)
  }

  // client.queues.messages.ack: ack three, retry one at once, plus a lease that is not one.
  const acked = await cf.queues.messages.ack(CF_QUEUE, {
    account_id,
    acks: [{ lease_id: m0.lease_id }, { lease_id: m1.lease_id }, { lease_id: m2.lease_id }, { lease_id: 'not-a-lease' }],
    retries: [{ lease_id: m3.lease_id, delay_seconds: 0 }],
  })
  assert.equal(acked.ackCount, 3)
  assert.equal(acked.retryCount, 1)
  assert.deepEqual(Object.keys(acked.warnings), ['not-a-lease'])

  // The retried message is back for a second attempt with a new lease.
  const again = await cf.queues.messages.pull(CF_QUEUE, { account_id })
  assert.equal(again.messages.length, 1)
  assert.equal(again.messages[0].body, 'two')
  assert.equal(again.messages[0].attempts, 2)
  assert.notEqual(again.messages[0].lease_id, m3.lease_id)
  const done = await cf.queues.messages.ack(CF_QUEUE, { account_id, acks: [{ lease_id: again.messages[0].lease_id }] })
  assert.equal(done.ackCount, 1)
  assert.deepEqual(done.warnings, {})

  // Only the delayed message is left.
  const empty = await cf.queues.messages.pull(CF_QUEUE, { account_id })
  assert.equal(empty.messages.length, 0)
  assert.equal(empty.message_backlog_count, 1)
})

test('errors surface as the SDK error classes with Cloudflare codes', async () => {
  // v8 is refused (400 BadRequestError) with Cloudflare's metadata error code.
  await assert.rejects(
    cf.queues.messages.push(CF_QUEUE, { account_id, body: 'x', content_type: 'v8' }),
    (err) => {
      assert.ok(err instanceof Cloudflare.BadRequestError, String(err))
      assert.equal(err.status, 400)
      assert.equal(err.errors[0].code, 10203)
      assert.match(err.errors[0].message, /only available between Workers/)
      return true
    },
  )
  // An unknown queue is a 404 NotFoundError (QueueNotFound).
  await assert.rejects(cf.queues.messages.pull('no-such-queue', { account_id }), (err) => {
    assert.ok(err instanceof Cloudflare.NotFoundError, String(err))
    assert.equal(err.errors[0].code, 10104)
    return true
  })
  // A wrong token is refused (403 PermissionDeniedError, code 10000).
  const bad = new Cloudflare({ apiToken: 'wrong-token', baseURL: CF_BASE_URL, maxRetries: 0 })
  await assert.rejects(bad.queues.messages.push(CF_QUEUE, { account_id, body: 1 }), (err) => {
    assert.ok(err instanceof Cloudflare.PermissionDeniedError, String(err))
    assert.equal(err.errors[0].code, 10000)
    return true
  })
})

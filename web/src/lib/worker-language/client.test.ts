import { afterEach, expect, it, vi } from 'vitest'
import { WorkerLanguageClient, type LanguageWorker } from './client'
import type { LanguageRequest, LanguageResponse } from './protocol'

class FakeWorker implements LanguageWorker {
  requests: LanguageRequest[] = []
  onmessage: LanguageWorker['onmessage'] = null
  onerror: LanguageWorker['onerror'] = null
  onmessageerror: LanguageWorker['onmessageerror'] = null
  postMessage(request: LanguageRequest) { this.requests.push(request) }
  terminate = vi.fn()
  reply(data: LanguageResponse) { this.onmessage?.({ data } as MessageEvent<LanguageResponse>) }
}
afterEach(() => vi.useRealTimers())

it('discards stale responses after edits/removal and terminates all pending work on project disposal', async () => {
  const worker = new FakeWorker()
  const client = new WorkerLanguageClient(worker, vi.fn())
  client.update({ files: [{ path: 'functions/a.ts', content: 'const a = 1' }], dependencies: {} })
  worker.reply({ ready: true })
  const old = client.request('hover', 'functions/a.ts', 6)
  const oldRequest = worker.requests[0]!
  client.update({ files: [{ path: 'functions/a.ts', content: 'const a = "new"' }], dependencies: {} })
  const current = client.request('hover', 'functions/a.ts', 6)
  const currentRequest = worker.requests[1]!
  worker.reply({ id: oldRequest.id, revision: oldRequest.revision, result: { from: 6, to: 7, display: 'old', documentation: '' } })
  expect(await old).toBeNull()
  worker.reply({ id: currentRequest.id, revision: currentRequest.revision, result: { from: 6, to: 7, display: 'new', documentation: '' } })
  expect(await current).toMatchObject({ display: 'new' })
  const pending = client.request('diagnostics', 'functions/a.ts')
  client.update({ files: [], dependencies: {} })
  expect(await pending).toBeNull()
  expect(await client.request('diagnostics', 'functions/a.ts')).toBeNull()
  client.dispose()
  expect(worker.terminate).toHaveBeenCalledOnce()
})

it('fails closed on startup, analysis timeout and worker errors while resolving pending callers', async () => {
  vi.useFakeTimers()
  const worker = new FakeWorker()
  const status = vi.fn()
  const client = new WorkerLanguageClient(worker, status)
  client.update({ files: [{ path: 'functions/a.ts', content: '' }], dependencies: {} })
  worker.reply({ ready: true })
  const request = client.request('diagnostics', 'functions/a.ts')
  vi.advanceTimersByTime(8000)
  expect(await request).toBeNull()
  expect(status).toHaveBeenLastCalledWith('failed')
  expect(worker.terminate).toHaveBeenCalledOnce()
  const startupWorker = new FakeWorker()
  new WorkerLanguageClient(startupWorker, status, 10)
  vi.advanceTimersByTime(10)
  expect(startupWorker.terminate).toHaveBeenCalledOnce()
  const crashWorker = new FakeWorker()
  new WorkerLanguageClient(crashWorker, status)
  crashWorker.onerror?.({ preventDefault: vi.fn() } as unknown as ErrorEvent)
  expect(crashWorker.terminate).toHaveBeenCalledOnce()
})

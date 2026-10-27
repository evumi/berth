import { expect, it } from 'vitest'
import { workerResponseCode } from './response-code'

it('formats JSON responses and preserves exact non-JSON response bytes', () => {
  expect(workerResponseCode({ body: '{"message":"hello"}' })).toEqual({ code: '{\n  "message": "hello"\n}', language: 'json' })
  const body = '<h1>hello</h1>\n'
  expect(workerResponseCode({ body, headers: { 'Content-Type': 'text/html; charset=utf-8' } })).toEqual({ code: body, language: 'html' })
  expect(workerResponseCode({ body, headers: { 'content-type': 'application/octet-stream' } })).toEqual({ code: body, language: 'text' })
  expect(workerResponseCode({ body: '' })).toEqual({ code: '', language: 'text' })
})

it('selects only explicitly identified code languages for non-JSON responses', () => {
  for (const [mime, language] of [['text/css', 'css'], ['text/javascript', 'javascript'], ['application/javascript', 'javascript'], ['application/xml', 'xml'], ['image/svg+xml', 'xml']]) {
    expect(workerResponseCode({ body: 'code stays intact', headers: { 'content-type': mime! } })).toEqual({ code: 'code stays intact', language })
  }
})

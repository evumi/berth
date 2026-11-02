import { test, expect } from '@playwright/test'
import { readdirSync } from 'node:fs'

// Run against the Go packed-asset handler to exercise integrity-checked optional downloads.
test('production formatter loads same-origin verified modules without loading TypeScript analysis', async ({ page }) => {
  test.skip(!process.env.PW_PACKED_ASSETS, 'Requires the Go packed-asset preview')
  const worker = readdirSync('dist/client/assets').find(name => /^language\.worker-.*\.js$/.test(name))!
  const csp = "default-src 'self'; script-src 'self'; worker-src 'self'; connect-src 'self'"
  await page.route('**/__formatter-csp-test', route => route.fulfill({ contentType: 'text/html', headers: { 'content-security-policy': csp }, body: '<!doctype html><title>Production formatter</title>' }))
  const requests: string[] = []
  page.context().on('request', request => requests.push(request.url()))
  await page.goto('/__formatter-csp-test')
  const result = await page.evaluate(async path => {
    const worker = new Worker(path, { type: 'module', name: 'berth-format' })
    try {
      return await new Promise<{ files: { path: string; content: string }[] }>((resolve, reject) => {
        const timeout = setTimeout(() => reject(new Error('Formatter timeout')), 30_000)
        worker.onmessage = ({ data }) => { if ('file' in data) return; clearTimeout(timeout); if (data.error) reject(new Error('Formatting failed')); else resolve(data) }
        worker.onerror = error => { clearTimeout(timeout); reject(new Error(error.message)) }
        worker.postMessage({ id: 1, files: [
          { path: 'source.tsx', content: 'export const App=()=>{return <div><p>hello</p><p>world</p></div>}' },
          { path: 'numbers.json', content: '{"large":9007199254740993,"ok":true}' },
          { path: 'tsconfig.json', content: '{// keep\n"compilerOptions":{"strict":true,},}' },
          { path: 'style.css', content: 'main{color:red;margin:0}' },
          { path: 'style.scss', content: '$color:red;main{color:$color;}' },
          { path: 'index.html', content: '<main><p>hello</p><p>world</p></main>' },
          { path: 'readme.md', content: '#    Heading\n\n-   first\n-   second\n' },
          { path: 'config.yaml', content: 'items: [one,two,three]\n' },
          { path: 'invalid.json', content: '{broken' },
        ] })
      })
    } finally { worker.terminate() }
  }, `/assets/${worker}`)
  const files = Object.fromEntries(result.files.map(file => [file.path, file.content]))
  expect(files['source.tsx']).toContain('\n')
  expect(files['numbers.json']).toContain('9007199254740993')
  expect(files['tsconfig.json']).toContain('// keep')
  expect(files['style.css']).toContain('  color: red;')
  expect(files['style.scss']).toContain('$color: red;')
  expect(files['index.html']).toContain('\n')
  expect(files['readme.md']).toContain('# Heading')
  expect(files['config.yaml']).toContain('[one, two, three]')
  expect(files['invalid.json']).toBe('{broken')
  expect(requests.every(url => new URL(url).origin === new URL(page.url()).origin)).toBe(true)
  expect(requests.some(url => url.includes('/assets/vendor/prettier-3.9.10/plugins/postcss.mjs'))).toBe(true)
  expect(requests.some(url => /\/assets\/(?:worker-types|service)-/.test(url))).toBe(false)
  // Check actual Go response headers and identity/gzip equivalence independently of browser cache.
  const response = await page.request.get('/assets/vendor/prettier-3.9.10/standalone.mjs')
  expect(response.ok()).toBe(true)
  expect(response.headers()['cache-control']).toContain('immutable')
  expect(response.headers()['etag']).toMatch(/^"[a-f0-9]{64}"$/)
  const identity = await page.request.get(`/assets/${worker}`, { headers: { 'accept-encoding': 'identity' } })
  const gzip = await page.request.get(`/assets/${worker}`, { headers: { 'accept-encoding': 'gzip' } })
  expect(gzip.headers()['content-encoding']).toBe('gzip')
  expect(await gzip.text()).toBe(await identity.text())
})

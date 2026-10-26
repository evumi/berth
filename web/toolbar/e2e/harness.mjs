// Development harness for the toolbar (TOOLBAR_SERVER=harness): serves app.html with the script
// tag the edge proxy injects, the built assets and a sample /_berth/toolbar.json. The default
// test run goes through the real edge instead (internal/agent/edge/demo).
import { createServer } from 'node:http'
import { readFileSync } from 'node:fs'
import { URL } from 'node:url'

const port = Number(process.env.PORT || 5181)
const assets = new URL('../../../internal/agent/edge/assets/', import.meta.url)
const tag = '<script src="/_berth/toolbar.js" defer data-berth-toolbar></script>'

const sample = {
  host: '127.0.0.1',
  env: { name: 'pr-42', kind: 'preview' },
  service: 'web',
  branch: 'feat/checkout-redesign',
  commit: { sha: 'e7a1b2c9d4f5a6b7c8d9e0f1a2b3c4d5e6f7a8b9', message: 'Redesign the checkout summary and add Apple Pay\n\nLonger body.' },
  pr: { number: 42, url: 'https://github.com/harbor/shop/pull/42' },
  status: 'live',
  protected: true,
  links: {
    open: 'https://berth.example.com/o/harbor/services/svc_web?env=env_pr42',
    logs: 'https://berth.example.com/o/harbor/services/svc_web/logs?env=env_pr42',
    share: 'https://berth.example.com/o/harbor/projects/prj_shop?env=env_pr42&share=1',
    pr: 'https://github.com/harbor/shop/pull/42',
  },
  logout: '/_berth/logout',
}

createServer((req, res) => {
  const u = new URL(req.url, 'http://x')
  const send = (code, type, body) => {
    res.writeHead(code, { 'Content-Type': type, 'Cache-Control': 'no-store' })
    res.end(body)
  }
  switch (u.pathname) {
    case '/_berth/toolbar.js':
      return send(200, 'text/javascript; charset=utf-8', readFileSync(new URL('toolbar.js', assets)))
    case '/_berth/toolbar.css':
      return send(200, 'text/css; charset=utf-8', readFileSync(new URL('toolbar.css', assets)))
    case '/_berth/toolbar.json':
      return send(200, 'application/json', JSON.stringify(sample))
    case '/_berth/logout':
      if (req.method === 'POST') {
        res.writeHead(303, { Location: '/_berth/logout?done=1', 'Cache-Control': 'no-store' })
        return res.end()
      }
      return send(200, 'text/plain', u.searchParams.get('done') ? 'signed out' : 'sign out?')
    case '/': {
      const html = readFileSync(new URL('./app.html', import.meta.url), 'utf8').replace('</body>', `${tag}</body>`)
      return send(200, 'text/html; charset=utf-8', html)
    }
  }
  send(404, 'text/plain', 'not found')
}).listen(port, '127.0.0.1', () => console.log(`toolbar harness on http://127.0.0.1:${port}`))

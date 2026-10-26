import { defineConfig } from '@playwright/test'
import { existsSync } from 'node:fs'
import { fileURLToPath, URL } from 'node:url'

// Toolbar visual and behaviour tests. The page is served through the real edge proxy
// (internal/agent/edge/demo: a sample app behind the edge, with HTML injection and a fixed
// toolbar.json); TOOLBAR_SERVER=harness uses the node harness instead (toolbar development
// before the edge existed). Build the toolbar first: `pnpm build:toolbar`.
const PORT = Number(process.env.TOOLBAR_PORT || 5187)
const repo = fileURLToPath(new URL('..', import.meta.url))
const useEdge = process.env.TOOLBAR_SERVER !== 'harness' && existsSync(`${repo}/internal/agent/edge/demo`)

export default defineConfig({
  testDir: 'toolbar/e2e',
  timeout: 60_000,
  workers: 2,
  reporter: 'list',
  use: {
    baseURL: `http://127.0.0.1:${PORT}`,
    locale: 'zh-CN',
    timezoneId: 'Asia/Shanghai',
  },
  webServer: useEdge
    ? {
        // Built once, then run with the freshly built assets from disk and our sample app page.
        command:
          `GOTOOLCHAIN=auto go build -o web/node_modules/.cache/berth-edgedemo ./internal/agent/edge/demo && ` +
          `web/node_modules/.cache/berth-edgedemo -addr 127.0.0.1:${PORT} -page web/toolbar/e2e/app.html -assets internal/agent/edge/assets`,
        cwd: repo,
        url: `http://127.0.0.1:${PORT}/`,
        reuseExistingServer: false,
        timeout: 180_000,
      }
    : {
        command: `node toolbar/e2e/harness.mjs`,
        env: { PORT: String(PORT) },
        url: `http://127.0.0.1:${PORT}/`,
        reuseExistingServer: false,
        timeout: 30_000,
      },
})

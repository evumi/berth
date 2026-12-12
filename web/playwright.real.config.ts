import { defineConfig } from '@playwright/test'

// End-to-end run against the REAL panel API (internal/panel/api over SQLite) via the devserver
// command, which serves the built SPA from dist/client. Build first: `pnpm e2e:real` does both.
// Every run starts from an empty temp database. No orchestrator is attached, so deploys answer
// 503 `unavailable`, which the suite checks the UI explains.
// PW_REAL_PORT moves it when several checkouts run the suite at once.
const PORT = Number(process.env.PW_REAL_PORT) || 17000
// PW_STATIC=1 runs the real static publishing flow with a simulated ingress.
const staticSites = process.env.PW_STATIC === '1'
const SEED_USER = { email: 'bob@example.com', password: 'bob-password-123' }

export default defineConfig({
  testDir: 'e2e-real',
  ...(staticSites ? { testMatch: 'static-sites.spec.ts' } : { testIgnore: 'static-sites.spec.ts' }),
  timeout: 90_000,
  workers: 1,
  fullyParallel: false,
  reporter: 'list',
  use: {
    baseURL: `http://127.0.0.1:${PORT}`,
    channel: process.env.PW_CHANNEL,
    locale: 'en-US',
    timezoneId: 'UTC',
    viewport: { width: 1440, height: 900 },
  },
  webServer: {
    command: `go run -tags devserver ./internal/panel/api/devserver --addr 127.0.0.1:${PORT} --web-dir web/dist/client --base-domain berth.example.com --seed-user ${SEED_USER.email}:${SEED_USER.password} --dev-fixtures --fake-github${staticSites ? ' --static-fixtures' : ''}`,
    cwd: '..',
    env: { GOTOOLCHAIN: 'auto' },
    url: `http://127.0.0.1:${PORT}/api/v1/setup`,
    reuseExistingServer: false,
    timeout: 240_000,
    stdout: 'pipe',
    stderr: 'pipe',
  },
})

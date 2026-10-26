import { defineConfig } from '@playwright/test'

// End-to-end run against the REAL panel API (internal/panel/api over SQLite) via the devserver
// command, which serves the built SPA from dist/client. Build first: `pnpm e2e:real` does both.
// Every run starts from an empty temp database. No orchestrator is attached, so deploys answer
// 503 `unavailable`, which the suite checks the UI explains.
// PW_REAL_PORT moves it when several checkouts run the suite at once.
const PORT = Number(process.env.PW_REAL_PORT) || 17000
const SEED_USER = { email: 'bob@example.com', password: 'bob-password-123' }

export default defineConfig({
  testDir: 'e2e-real',
  timeout: 90_000,
  workers: 1,
  fullyParallel: false,
  reporter: 'list',
  use: {
    baseURL: `http://127.0.0.1:${PORT}`,
    locale: 'en-US',
    timezoneId: 'UTC',
    viewport: { width: 1440, height: 900 },
  },
  webServer: {
    command: `go run -tags devserver ./internal/panel/api/devserver --addr 127.0.0.1:${PORT} --web-dir web/dist/client --base-domain berth.example.com --seed-user ${SEED_USER.email}:${SEED_USER.password} --dev-fixtures --fake-github`,
    cwd: '..',
    env: { GOTOOLCHAIN: 'auto' },
    url: `http://127.0.0.1:${PORT}/api/v1/setup`,
    reuseExistingServer: false,
    timeout: 240_000,
    stdout: 'pipe',
    stderr: 'pipe',
  },
})

import { defineConfig } from '@playwright/test'

// Screenshot run against the mock backend (VITE_MOCK=1). `pnpm screenshots` starts and stops
// its own dev server on 5174 so it never collides with a running `pnpm dev`.
// PW_PORT moves it when several checkouts run the suite at once.
const PORT = Number(process.env.PW_PORT) || 5174
// A preview_start-managed server can be tested without Playwright starting another process.
const BASE_URL = process.env.PW_BASE_URL

export default defineConfig({
  testDir: 'e2e',
  timeout: 60_000,
  // Every test gets its own browser context and so its own mock backend; spread files' tests too.
  fullyParallel: true,
  workers: 2,
  // CI runners compile routes on first visit, slower than a warm laptop.
  expect: { timeout: process.env.CI ? 15_000 : 5_000 },
  // Vite may re-optimize dependencies on a cold start and reload the first page once.
  retries: process.env.CI ? 2 : 1,
  reporter: 'list',
  use: {
    channel: process.env.PW_CHANNEL,
    baseURL: BASE_URL || `http://127.0.0.1:${PORT}`,
    locale: 'zh-CN',
    timezoneId: 'Asia/Shanghai',
    // CI uploads test-results/; a trace shows which action a timed-out test was stuck on.
    trace: 'retain-on-failure',
  },
  webServer: BASE_URL ? undefined : {
    command: `pnpm exec vite dev --port ${PORT} --strictPort --host 127.0.0.1`,
    env: { VITE_MOCK: '1' },
    url: `http://127.0.0.1:${PORT}`,
    reuseExistingServer: false,
    timeout: 120_000,
  },
})

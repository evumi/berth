import { defineConfig } from '@playwright/test'

// Screenshot run against the mock backend (VITE_MOCK=1). `pnpm screenshots` starts and stops
// its own dev server on 5174 so it never collides with a running `pnpm dev`.
// PW_PORT moves it when several checkouts run the suite at once.
const PORT = Number(process.env.PW_PORT) || 5174

export default defineConfig({
  testDir: 'e2e',
  timeout: 60_000,
  workers: 2,
  // Vite may re-optimize dependencies on a cold start and reload the first page once.
  retries: 1,
  reporter: 'list',
  use: {
    channel: process.env.PW_CHANNEL,
    baseURL: `http://127.0.0.1:${PORT}`,
    locale: 'zh-CN',
    timezoneId: 'Asia/Shanghai',
  },
  webServer: {
    command: `pnpm exec vite dev --port ${PORT} --strictPort --host 127.0.0.1`,
    env: { VITE_MOCK: '1' },
    url: `http://127.0.0.1:${PORT}`,
    reuseExistingServer: false,
    timeout: 120_000,
  },
})

import { defineConfig } from 'vitest/config'
import { fileURLToPath, URL } from 'node:url'

// Unit tests for plain modules (no browser, no TanStack Start plugin). Screens are covered by
// the Playwright suites in e2e/ (mock backend) and e2e-real/ (real API).
export default defineConfig({
  resolve: {
    alias: { '@': fileURLToPath(new URL('./src', import.meta.url)) },
  },
  test: {
    include: ['src/**/*.test.ts'],
    environment: 'node',
  },
})

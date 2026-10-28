import { test, expect } from '@playwright/test'
import { en } from '../src/i18n/en'
import { zh } from '../src/i18n/zh'

for (const [lang, t] of [['zh', zh], ['en', en]] as const) test(`setup errors explain each field: ${lang}`, async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  await page.addInitScript(lang => localStorage.setItem('berth_lang', lang), lang)
  await page.goto('/setup?mock=fresh')
  await page.getByRole('button', { name: t.auth.setupSubmit }).click()
  await expect(page.getByText(t.auth.nameRequired, { exact: true })).toBeVisible()
  await expect(page.getByText(t.auth.emailInvalid, { exact: true })).toBeVisible()
  await expect(page.getByText(t.auth.orgRequired, { exact: true })).toBeVisible()
  await expect(page.getByText(t.errors.invalid, { exact: true })).toHaveCount(0)
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
})

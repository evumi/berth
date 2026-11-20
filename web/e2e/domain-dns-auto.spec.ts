import { expect, test } from '@playwright/test'
import { zh } from '../src/i18n/zh'
import { en } from '../src/i18n/en'

const url = (extra = '') => `/o/org_harbor/services/svc_web/domains?mock=in${extra}`
const rowOf = (page: import('@playwright/test').Page, host: string) =>
  page.locator('li').filter({ has: page.getByRole('link', { name: host, exact: true }) })

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'zh'))
})

test('created: shows the provider and keeps the manual records collapsed', async ({ page }) => {
  await page.goto(url())
  const row = rowOf(page, 'shop.harbor.dev')
  await expect(row.getByText(zh.domains.autoDNS.created('Cloudflare 主账号', 1), { exact: true })).toBeVisible()
  await expect(row.getByRole('table', { name: zh.domains.dnsRecordsLabel('shop.harbor.dev') })).toBeHidden()
  await row.getByText(zh.domains.dnsTitle, { exact: true }).click()
  await expect(row.getByRole('table', { name: zh.domains.dnsRecordsLabel('shop.harbor.dev') })).toBeVisible()
})

test('no permission: callout with the Cloudflare fix and a retry that stays failing', async ({ page }) => {
  await page.goto(url())
  const row = rowOf(page, 'www.harbor-shop.cn')
  await expect(row.getByText(zh.domains.autoDNS.noEdit('Cloudflare 主账号', 'harbor-shop.cn'), { exact: true })).toBeVisible()
  await expect(row.getByText(zh.domains.autoDNS.fixEdit.cloudflare('harbor-shop.cn'), { exact: false })).toBeVisible()
  // The manual records stay open so they can still be added by hand.
  await expect(row.getByRole('table', { name: zh.domains.dnsRecordsLabel('www.harbor-shop.cn') })).toBeVisible()
  await row.getByRole('button', { name: zh.domains.autoDNS.retry }).click()
  await expect(row.getByText(zh.domains.autoDNS.noEdit('Cloudflare 主账号', 'harbor-shop.cn'), { exact: true })).toBeVisible()
})

test('switching off shows the off line and turning it on again recreates the records', async ({ page }) => {
  await page.goto(url())
  const row = rowOf(page, 'shop.harbor.dev')
  const sw = row.getByRole('switch', { name: `${zh.domains.autoDNS.on}: shop.harbor.dev` })
  await sw.click()
  await expect(row.getByText(zh.domains.autoDNS.off, { exact: true })).toBeVisible()
  await sw.click()
  await expect(row.getByText(zh.domains.autoDNS.created('Cloudflare 主账号', 1), { exact: true })).toBeVisible()
})

test('viewers see the status but no switch or retry', async ({ page }) => {
  await page.goto(url('&role=viewer'))
  const row = rowOf(page, 'www.harbor-shop.cn')
  await expect(row.getByText(zh.domains.autoDNS.noEdit('Cloudflare 主账号', 'harbor-shop.cn'), { exact: true })).toBeVisible()
  await expect(row.getByRole('switch')).toHaveCount(0)
  await expect(row.getByRole('button', { name: zh.domains.autoDNS.retry })).toHaveCount(0)
})

test('mobile, English, dark: the permission fix fits at 390px', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  await page.emulateMedia({ colorScheme: 'dark' })
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto(url())
  const row = rowOf(page, 'www.harbor-shop.cn')
  await expect(row.getByText(en.domains.autoDNS.noEdit('Cloudflare 主账号', 'harbor-shop.cn'), { exact: true })).toBeVisible()
  await expect(row.getByText(en.domains.autoDNS.fixEdit.cloudflare('harbor-shop.cn'), { exact: false })).toBeVisible()
  await expect(row.getByRole('button', { name: en.domains.autoDNS.retry })).toBeVisible()
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth)
  expect(overflow).toBe(false)
})

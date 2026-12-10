import { test, expect } from '@playwright/test'
import path from 'node:path'

const url = '/o/org_harbor/services/svc_web/analytics?tab=evumi'
const shotDir = process.env.ANALYTICS_SHOT_DIR

test('analytics report renders clean surface hero chart and proportional breakdown cards', async ({ page }) => {
  // Freeze wall-clock time so Today always spans multiple hourly buckets deterministically in CI.
  await page.clock.setFixedTime(new Date('2026-12-10T14:30:00Z'))
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.addInitScript(() => {
    localStorage.setItem('berth_lang', 'zh')
    localStorage.setItem('berth_theme', 'light')
    localStorage.setItem('berth.analytics.manual.org_harbor.svc_web', '1')
  })
  await page.goto(url)

  await expect(page.getByRole('heading', { name: 'shop.example.com' })).toBeVisible()
  await expect(page.getByText('3,820')).toBeVisible()
  await expect(page.getByText('7,640')).toBeVisible()
  await expect(page.getByText('36%')).toBeVisible()
  await expect(page.getByText('2m 5s')).toBeVisible()

  const hero = page.getByRole('region', { name: '访问趋势', exact: true })
  await expect(hero.locator('svg path').first()).toBeVisible()
  await expect(hero.locator('svg text', { hasText: /^\d{2}:00$/ }).first()).toBeVisible()

  const pages = page.getByRole('region', { name: '页面', exact: true })
  await expect(pages.getByText('/', { exact: true })).toBeVisible()
  await expect(page.getByRole('region', { name: '国家 / 地区', exact: true }).getByText('United States', { exact: true })).toBeVisible()
  await expect(page.getByRole('region', { name: '浏览器', exact: true }).getByText('Chrome', { exact: true })).toBeVisible()

  // Default range is "Today".
  await expect(page.getByRole('radio', { name: '今天', exact: true })).toHaveAttribute('aria-checked', 'true')
  if (shotDir) {
    await page.screenshot({ path: path.join(shotDir, 'analytics-desktop-light.png'), fullPage: true })
  }

  // Switch range: keepPreviousData retains rendered data with no skeleton flash.
  await page.getByRole('radio', { name: '24 小时', exact: true }).click()
  await expect(page.getByRole('radio', { name: '24 小时', exact: true })).toHaveAttribute('aria-checked', 'true')
  await expect(hero.locator('svg path').first()).toBeVisible()
  await expect(hero.locator('svg text', { hasText: /^\d{2}:00$/ }).first()).toBeVisible()

  await page.getByRole('radio', { name: '7 天', exact: true }).click()
  await expect(page.getByText('正在刷新报表')).toHaveCount(0)
  await expect(hero.locator('svg path').first()).toBeVisible()
  await expect(hero.locator('svg text', { hasText: /^12\/\d+$/ }).first()).toBeVisible()

  // Click KPI header cell to switch chart series to Pageviews.
  await hero.getByRole('button', { name: /浏览量/ }).click()
  await expect(hero.getByRole('button', { name: /浏览量/ })).toHaveAttribute('aria-pressed', 'true')

  // Switch breakdown dimension tabs inside Pages and Acquisition cards.
  await pages.getByRole('tab', { name: '入口页', exact: true }).click()
  await expect(pages.getByText('1,490', { exact: true })).toBeVisible()

  const acq = page.getByRole('region', { name: '流量来源', exact: true })
  await expect(acq.getByText('Organic Search', { exact: true })).toBeVisible()
  await acq.getByRole('tab', { name: '来源', exact: true }).click()
  await expect(acq.getByText('google.com', { exact: true })).toBeVisible()
})

test('analytics report fits dark theme and 390px mobile without horizontal overflow', async ({ page }) => {
  await page.clock.setFixedTime(new Date('2026-12-10T14:30:00Z'))
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.addInitScript(() => {
    localStorage.setItem('berth_lang', 'zh')
    localStorage.setItem('berth_theme', 'dark')
    localStorage.setItem('berth.analytics.manual.org_harbor.svc_web', '1')
  })
  await page.goto(url)
  await expect(page.locator('html')).toHaveAttribute('data-theme', 'dark')
  await expect(page.getByText('3,820')).toBeVisible()
  await expect(page.getByRole('radio', { name: '今天', exact: true })).toHaveAttribute('aria-checked', 'true')
  await expect(page.getByRole('region', { name: '访问趋势', exact: true }).locator('svg path').first()).toBeVisible()
  await expect(page.getByRole('region', { name: '页面', exact: true }).getByText('/', { exact: true })).toBeVisible()
  await expect(page.getByRole('region', { name: '流量来源', exact: true }).getByText('Organic Search', { exact: true })).toBeVisible()
  await expect(page.getByRole('region', { name: '国家 / 地区', exact: true }).getByText('United States', { exact: true })).toBeVisible()
  await expect(page.getByRole('region', { name: '浏览器', exact: true }).getByText('Chrome', { exact: true })).toBeVisible()

  if (shotDir) {
    await page.screenshot({ path: path.join(shotDir, 'analytics-desktop-dark.png'), fullPage: true })
  }

  await page.setViewportSize({ width: 390, height: 844 })
  await expect(page.getByText('3,820')).toBeVisible()
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390)

  if (shotDir) {
    await page.screenshot({ path: path.join(shotDir, 'analytics-mobile-dark.png'), fullPage: true })
  }
})

test('analytics report renders a single-bucket first-hour Today point cleanly with two hourly ticks', async ({ page }) => {
  await page.clock.setFixedTime(new Date('2026-12-10T00:05:00Z'))
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.addInitScript(() => {
    localStorage.setItem('berth_lang', 'en')
    localStorage.setItem('berth_theme', 'light')
    localStorage.setItem('berth.analytics.manual.org_harbor.svc_web', '1')
  })
  await page.goto(url)
  const hero = page.getByRole('region', { name: 'Traffic', exact: true })
  await expect(hero.locator('svg circle').first()).toBeVisible()
  await expect(hero.locator('svg text', { hasText: '00:00' })).toBeVisible()
  await expect(hero.locator('svg text', { hasText: '01:00' })).toBeVisible()
  // English midnight header uses 00:00 (h23), never 24:00.
  await expect(hero.getByText(/Dec 10, 00:00/)).toBeVisible()
  await expect(hero.getByText(/24:00/)).toHaveCount(0)
})

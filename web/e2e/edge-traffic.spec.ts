import { test, expect } from '@playwright/test'
import path from 'node:path'

const url = '/o/org_harbor/services/svc_web/analytics'
const shotDir = process.env.EDGE_TRAFFIC_SHOT_DIR

test('edge traffic renders default Edge tab, switches ranges, manages 404 redirects, and switches to Evumi', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.addInitScript(() => {
    localStorage.setItem('berth_lang', 'zh')
    localStorage.setItem('berth_theme', 'light')
    localStorage.setItem('berth.analytics.manual.org_harbor.svc_web', '1')
  })
  await page.goto(url)

  // Sub-tabs: Edge (active by default) | Evumi
  const edgeTab = page.getByRole('tab', { name: 'Edge', exact: true })
  const evumiTab = page.getByRole('tab', { name: 'Evumi', exact: true })
  await expect(edgeTab).toHaveAttribute('aria-selected', 'true')
  await expect(evumiTab).toHaveAttribute('aria-selected', 'false')

  // Default range is "今天"
  await expect(page.getByRole('radio', { name: '今天', exact: true })).toHaveAttribute('aria-checked', 'true')

  // 5-KPI strip + 3-lane sparklines + status ribbon + 2x2 breakdowns
  const summary = page.getByRole('region', { name: '流量概览', exact: true })
  await expect(summary.getByText('请求数')).toBeVisible()
  await expect(summary.getByText('页面访问')).toBeVisible()
  await expect(summary.getByText('独立访客')).toBeVisible()
  await expect(summary.getByText('出口带宽')).toBeVisible()
  await expect(summary.getByText('异常响应')).toBeVisible()

  const chart = page.getByRole('region', { name: '请求与异常趋势', exact: true })
  await expect(chart.locator('svg path').first()).toBeVisible()
  await expect(page.getByRole('img', { name: '状态码分布' })).toBeVisible()

  await expect(page.getByRole('heading', { name: '热门页面' })).toBeVisible()
  await expect(page.getByRole('heading', { name: /失效链接/ })).toBeVisible()
  await expect(page.getByRole('heading', { name: '来源域名' })).toBeVisible()
  await expect(page.getByRole('heading', { name: '状态码明细' })).toBeVisible()

  // Quarantined probes visible in collapsible section, NOT inside Broken Links card
  const brokenCard = page.getByRole('heading', { name: /失效链接/ }).locator('..').locator('..')
  await expect(brokenCard.getByText('/old-pricing', { exact: true })).toBeVisible()
  await expect(brokenCard.getByText('/.env', { exact: true })).toHaveCount(0)
  await expect(page.getByText('/.env', { exact: true })).toBeVisible()

  // Expand static assets accordion
  await page.getByRole('button', { name: /静态资源/ }).click()
  await expect(page.getByText('/assets/index-D9f2a1.js')).toBeVisible()

  if (shotDir) {
    await page.screenshot({ path: path.join(shotDir, 'edge-traffic-live-desktop-light.png'), fullPage: true })
  }

  // Range switching works smoothly
  await page.getByRole('radio', { name: '7 天', exact: true }).click()
  await expect(page.getByRole('radio', { name: '7 天', exact: true })).toHaveAttribute('aria-checked', 'true')
  await expect(chart.getByText(/每 6 小时聚合/)).toBeVisible()

  await page.getByRole('radio', { name: '30 天', exact: true }).click()
  await expect(chart.getByText(/按天聚合/)).toBeVisible()

  // One-click Add Redirect on /old-pricing 404 row
  const brokenRow = brokenCard.locator('li', { hasText: '/old-pricing' }).first()
  await brokenRow.getByRole('button', { name: '添加重定向' }).click()
  const dialog = page.getByRole('dialog', { name: '添加边缘重定向' })
  await expect(dialog).toBeVisible()
  // Self-loop displays inline validation error inside dialog
  await dialog.getByLabel('目标地址').fill('/old-pricing')
  await dialog.getByRole('button', { name: '保存重定向' }).click()
  await expect(dialog.getByText(/loop/i)).toBeVisible()
  // Valid target succeeds
  await dialog.getByLabel('目标地址').fill('/pricing')
  await dialog.getByRole('button', { name: '保存重定向' }).click()
  await expect(dialog).toHaveCount(0)

  // Row immediately shows applied redirect badge
  await expect(brokenRow.getByRole('button', { name: '301 → /pricing' })).toBeVisible()

  // Edit / Remove redirect via the badge
  await brokenRow.getByRole('button', { name: '301 → /pricing' }).click()
  const editDialog = page.getByRole('dialog', { name: '编辑边缘重定向' })
  await editDialog.getByRole('button', { name: '删除' }).click()
  await expect(editDialog).toHaveCount(0)
  await expect(brokenRow.getByRole('button', { name: '添加重定向' })).toBeVisible()

  // Switch to Evumi sub-tab and back
  await evumiTab.click()
  await expect(evumiTab).toHaveAttribute('aria-selected', 'true')
  await expect(page.getByRole('heading', { name: 'shop.example.com' })).toBeVisible()
  await edgeTab.click()
  await expect(edgeTab).toHaveAttribute('aria-selected', 'true')
  await expect(summary.getByText('独立访客')).toBeVisible()
})

test('edge traffic fits dark theme and 390px mobile without horizontal overflow', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.addInitScript(() => {
    localStorage.setItem('berth_lang', 'zh')
    localStorage.setItem('berth_theme', 'dark')
  })
  await page.goto(url)
  await expect(page.locator('html')).toHaveAttribute('data-theme', 'dark')
  await expect(page.getByRole('tab', { name: 'Edge', exact: true })).toHaveAttribute('aria-selected', 'true')
  await expect(page.getByText('/old-pricing', { exact: true })).toBeVisible()

  if (shotDir) {
    await page.screenshot({ path: path.join(shotDir, 'edge-traffic-live-desktop-dark.png'), fullPage: true })
  }

  await page.setViewportSize({ width: 390, height: 844 })
  await expect(page.getByText('/old-pricing', { exact: true })).toBeVisible()
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390)

  // 30d range (large 6-digit lane totals) also fits 390px mobile without overflow
  await page.getByRole('radio', { name: '30 天', exact: true }).click()
  await expect(page.getByRole('radio', { name: '30 天', exact: true })).toHaveAttribute('aria-checked', 'true')
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390)

  if (shotDir) {
    await page.screenshot({ path: path.join(shotDir, 'edge-traffic-live-mobile-dark.png'), fullPage: true })
  }
})

test('edge traffic collapses ranges beyond 90d into the More dropdown and replaces its label on selection', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.addInitScript(() => {
    localStorage.setItem('berth_lang', 'zh')
    localStorage.setItem('berth_theme', 'light')
  })
  await page.goto(url)

  await expect(page.getByRole('radio', { name: '今天', exact: true })).toHaveAttribute('aria-checked', 'true')
  await expect(page.getByRole('radio', { name: '90 天', exact: true })).toBeVisible()
  await expect(page.getByRole('radio', { name: '180 天', exact: true })).toHaveCount(0)

  const moreTrigger = page.locator('[data-segmented-overflow]')
  await expect(moreTrigger).toHaveText('更多')
  await expect(moreTrigger).toHaveAttribute('data-active', 'false')

  // Open More dropdown: shows 180 天, 1 年, 3 年
  await moreTrigger.click()
  const menu180 = page.getByRole('menuitemradio', { name: '180 天', exact: true })
  const menu1y = page.getByRole('menuitemradio', { name: '1 年', exact: true })
  const menu3y = page.getByRole('menuitemradio', { name: '3 年', exact: true })
  await expect(menu180).toBeVisible()
  await expect(menu1y).toBeVisible()
  await expect(menu3y).toBeVisible()
  if (shotDir) {
    await page.screenshot({ path: path.join(shotDir, 'edge-traffic-more-open.png'), animations: 'disabled' })
  }

  // Selecting an item replaces "更多" with the selected range and activates the trigger
  await menu1y.click()
  await expect(moreTrigger).toHaveText('1 年')
  await expect(moreTrigger).toHaveAttribute('data-active', 'true')
  await expect(page.getByRole('radio', { name: '今天', exact: true })).toHaveAttribute('aria-checked', 'false')
  if (shotDir) {
    await page.screenshot({ path: path.join(shotDir, 'edge-traffic-more-selected.png'), animations: 'disabled' })
  }

  // Re-opening shows the active item checked and allows switching to 3 年
  await moreTrigger.click()
  await expect(page.getByRole('menuitemradio', { name: '1 年', exact: true })).toHaveAttribute('aria-checked', 'true')
  if (shotDir) {
    await page.screenshot({ path: path.join(shotDir, 'edge-traffic-more-reopen.png'), animations: 'disabled' })
  }
  await page.getByRole('menuitemradio', { name: '3 年', exact: true }).click()
  await expect(moreTrigger).toHaveText('3 年')
  await expect(moreTrigger).toHaveAttribute('data-active', 'true')

  // Selecting an inline option restores the trigger label back to "更多"
  await page.getByRole('radio', { name: '30 天', exact: true }).click()
  await expect(page.getByRole('radio', { name: '30 天', exact: true })).toHaveAttribute('aria-checked', 'true')
  await expect(moreTrigger).toHaveText('更多')
  await expect(moreTrigger).toHaveAttribute('data-active', 'false')
})

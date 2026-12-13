import { test, expect } from '@playwright/test'
import { selectOption } from './select'

const url = '/o/org_harbor/services/svc_web/metrics'
test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'zh'))
})

test('HTTP overview shows QPS, status counts and changes range', async ({ page }) => {
  await page.goto(url)
  const section = page.getByRole('region', { name: 'HTTP 请求', exact: true })
  await expect(section.getByText('最近窗口 QPS')).toBeVisible()
  await expect(section.getByRole('row').filter({ hasText: '200' })).toBeVisible()
  await expect(section.getByRole('row').filter({ hasText: '500' })).toBeVisible()
  await page.getByRole('radio', { name: '7 天', exact: true }).click()
  await expect(section.getByText('15 分钟聚合 · 采集缺口不计为零')).toBeVisible()
  await page.screenshot({ path: 'screenshots/http-metrics-desktop.png', fullPage: true })
  await selectOption(page.getByRole('combobox', { name: '环境', exact: true }), 'env_shop_pr42')
  await expect(page.getByText('暂无 HTTP 指标数据')).toBeVisible()
  await expect(page.getByText('最近窗口 QPS')).toHaveCount(0)
})

test('missing samples are not displayed as zero QPS', async ({ page }) => {
  await page.goto(`${url}?httpmetrics=empty`)
  await expect(page.getByText('暂无 HTTP 指标数据')).toBeVisible()
  await expect(page.getByText('最近窗口 QPS')).toHaveCount(0)
})

test('sampling gaps are explained with the missing times', async ({ page }) => {
  await page.goto(`${url}?httpmetrics=gap`)
  const section = page.getByRole('region', { name: 'HTTP 请求', exact: true })
  await section.getByText('检测到 1 处采集缺口 · 展开查看时间').click()
  await expect(section.getByText('断线表示这些时间段未收到节点指标上报，不等于服务中断，也不按零请求计算。')).toBeVisible()
  await expect(section.locator('details li')).toHaveCount(1)
  await page.screenshot({ path: 'screenshots/http-metrics-gaps-20261102.png', fullPage: true })
})

test('range changes retain charts during slow requests without leaking across environments', async ({ page }) => {
  await page.goto(`${url}?metricdelay=slow`)
  const section = page.getByRole('region', { name: 'HTTP 请求', exact: true })
  await expect(section.getByText('最近窗口 QPS')).toBeVisible()
  await expect(page.locator('.animate-skeleton')).toHaveCount(0)
  await page.getByRole('radio', { name: '24 小时', exact: true }).click()
  await expect(section.getByRole('status')).toHaveText('正在更新，暂显示上一时间范围的数据…')
  await expect(section.getByText('最近窗口 QPS')).toBeVisible()
  await expect(page.locator('.animate-skeleton')).toHaveCount(0)
  await expect(section.getByText('5 分钟聚合 · 采集缺口不计为零')).toBeVisible()
  await expect(section.getByRole('status')).toHaveCount(0)
  await selectOption(page.getByRole('combobox', { name: '环境', exact: true }), 'env_shop_pr42')
  await expect(section.getByText('最近窗口 QPS')).toHaveCount(0)
  await expect(page.getByText('暂无 HTTP 指标数据')).toBeVisible()
})

test('stale samples keep history and hide current QPS', async ({ page }) => {
  await page.goto(`${url}?httpmetrics=stale`)
  await expect(page.getByText('指标已过期，当前展示历史数据。')).toBeVisible()
  const card = page.getByText('最近窗口 QPS').locator('..')
  await expect(card).toContainText('—')
  await expect(page.getByRole('row').filter({ hasText: '404' })).toBeVisible()
})

test('HTTP metrics fit mobile and show failures explicitly', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  await page.goto(url)
  await expect(page.getByText('最近窗口 QPS')).toBeVisible()
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390)
  await page.screenshot({ path: 'screenshots/http-metrics-mobile.png', fullPage: true })
  await page.goto(`${url}?httpmetrics=error`)
  await expect(page.getByRole('alert').filter({ hasText: 'HTTP 监控数据加载失败。' })).toBeVisible({ timeout: 15_000 })
  await expect(page.getByRole('button', { name: '重试', exact: true })).toBeVisible()
})

for (const [name, path] of [
  ['database with external TCP access', '/o/org_harbor/services/svc_pg/metrics'],
  ['internal background worker', '/o/org_harbor/services/svc_worker/metrics'],
  ['private service with retained domains', `${url}?httpaccess=private`],
  ['environment without an HTTP domain', `${url}?env=env_shop_pr45`],
]) {
  test(`${name} keeps resource monitoring without HTTP statistics`, async ({ page }) => {
    await page.goto(path!)
    await expect(page.getByText('CPU', { exact: true }).or(page.getByRole('heading', { name: '还没有数据', exact: true }))).toBeVisible()
    await expect(page.getByRole('region', { name: 'HTTP 请求', exact: true })).toHaveCount(0)
    await expect(page.getByText('最近窗口 QPS')).toHaveCount(0)
    await expect(page.getByText('暂无 HTTP 指标数据')).toHaveCount(0)
  })
}

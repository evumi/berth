import { test, expect, type Page } from '@playwright/test'
import { zh } from '../src/i18n/zh'
import { en } from '../src/i18n/en'

const ORG = '/o/org_harbor'
async function prep(page: Page, lang: 'zh' | 'en', theme: 'light' | 'dark') {
  await page.addInitScript(([l, th]) => { localStorage.setItem('berth_lang', l); localStorage.setItem('berth_theme', th) }, [lang, theme] as const)
}
async function noOverflow(page: Page) {
  await page.evaluate(() => document.fonts.ready)
  expect(await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)).toBeLessThanOrEqual(0)
}

for (const width of [1440, 360]) for (const lang of ['zh', 'en'] as const) for (const theme of ['light', 'dark'] as const) {
  test(`capacity ${width}px ${lang} ${theme}: server defaults and node states`, async ({ page }, testInfo) => {
    const t = lang === 'zh' ? zh : en
    await page.setViewportSize({ width, height: 900 })
    await prep(page, lang, theme)
    await page.goto(`${ORG}/settings?capacity=single`)
    const usage = page.getByTestId('quota-usage')
    await expect(usage).toBeVisible()
    await expect(usage.getByRole('meter', { name: t.quota.cpuRequests, exact: true })).toHaveAttribute('aria-valuemax', '1800')
    await expect(usage.getByRole('meter', { name: t.quota.memoryRequests, exact: true })).toHaveAttribute('aria-valuemax', '3133')
    await expect(page.getByTestId('cluster-capacity')).toContainText('3.4 GiB')
    await expect(page.getByTestId('cluster-capacity')).toContainText('2 CPU')
    await expect(page.getByTestId('cluster-capacity')).toContainText('1.8 CPU')
    await expect(page.getByLabel(t.orgSettings.maxMemory)).toHaveValue('0')
    await noOverflow(page)
    if (width === 360) await page.screenshot({ path: testInfo.outputPath('settings.png'), fullPage: true })

    await page.goto(`${ORG}/nodes?tab=overview&capacity=mixed`)
    await expect(page.getByTestId('cluster-capacity')).toContainText(t.resources.eligible(2))
    await expect(page.getByTestId('cluster-capacity')).toContainText('5 CPU')
    await expect(page.getByTestId('cluster-capacity')).toContainText(t.resources.unknownNodes(1))
    const one = page.getByTestId('node-resources-node_tokyo1')
    await one.locator('summary').focus()
    await page.keyboard.press('Enter')
    await expect(one).toHaveAttribute('open', '')
    await expect(one).toContainText(t.resources.reported)
    const offline = page.getByTestId('node-resources-node_offline')
    await offline.locator('summary').click()
    await expect(offline).toContainText('8 GiB')
    await expect(offline.getByRole('row', { name: new RegExp(t.resources.available.replace(/[()]/g, '\\$&')) })).toContainText('0 CPU')
    const pending = page.getByTestId('node-resources-node_pending')
    await pending.locator('summary').click()
    await expect(pending.getByRole('row', { name: new RegExp(t.resources.hardware) })).toContainText(t.resources.unknown)
    await expect(page.getByTestId('node-resources-node_ingress')).toContainText(t.resources.reasons.not_worker)
    await expect(page.getByTestId('node-resources-node_excluded')).toContainText(t.resources.reasons.excluded)
    await noOverflow(page)
    if (width === 360) await page.screenshot({ path: testInfo.outputPath('nodes.png'), fullPage: true })
  })
}

test('custom backend defaults and explicit quotas stay separate from capacity', async ({ page }) => {
  await prep(page, 'en', 'light')
  await page.goto(`${ORG}/settings?capacity=custom`)
  await expect(page.getByRole('meter', { name: 'CPU limits', exact: true })).toHaveAttribute('aria-valuemax', '2750')
  await expect(page.getByRole('meter', { name: 'Memory reservations', exact: true })).toHaveAttribute('aria-valuemax', '6144')
  await expect(page.getByText(en.resources.overCapacity, { exact: true })).toBeVisible()
  await page.getByLabel(en.orgSettings.maxCpu, { exact: true }).fill('9000')
  await page.getByRole('button', { name: en.common.save, exact: true }).click()
  await expect(page.getByRole('meter', { name: 'CPU limits', exact: true })).toHaveAttribute('aria-valuemax', '9000')
  await expect(page.getByTestId('cluster-capacity')).toContainText('1.8 CPU')
  await expect(page.getByLabel(en.orgSettings.maxCpu, { exact: true })).toHaveValue('9000')
  // A newly reporting worker appears on the regular query refresh, without a page reload.
  await page.evaluate(async () => {
    const fixtures = await import(/* @vite-ignore */ '/src/mock/fixtures.ts' as string)
    fixtures.nodes.push({ ...fixtures.nodes[0], id: 'node_joined', name: 'new-worker', cpu_milli: 3000, memory_mb: 3379 })
  })
  await expect(page.getByTestId('cluster-capacity')).toContainText('5 CPU', { timeout: 20_000 })
  await expect(page.getByRole('meter', { name: 'CPU limits', exact: true })).toHaveAttribute('aria-valuemax', '9000')
  await expect(page.getByLabel(en.orgSettings.maxCpu, { exact: true })).toHaveValue('9000')
})

test('no workers is a real zero budget, not a fixed fallback', async ({ page }) => {
  await prep(page, 'en', 'dark')
  await page.goto(`${ORG}/settings?capacity=none`)
  await expect(page.getByTestId('quota-usage')).toBeVisible()
  await expect(page.getByTestId('quota-usage')).toContainText('of 0 CPU')
  await expect(page.getByTestId('quota-usage')).toContainText('of 0 MiB')
  await expect(page.getByTestId('cluster-capacity')).toContainText('0 schedulable workers')
})

test('a viewer sees team quotas and safe totals without requesting admin node details', async ({ page }) => {
  await prep(page, 'en', 'light')
  await page.goto(`${ORG}/settings?capacity=single&admin=0&role=viewer`)
  await expect(page.getByTestId('quota-usage')).toBeVisible()
  await expect(page.getByRole('link', { name: en.resources.viewNodes })).toHaveCount(0)
  await expect(page.getByLabel(en.orgSettings.maxCpu, { exact: true })).toHaveCount(0)
  await expect(page.getByText(en.resources.adminOnly)).toBeVisible()
  await expect(page.getByTestId('memory-use')).toBeVisible()
  await expect(page.getByTestId('measured-memory')).toHaveCount(0)
  const gets = await page.evaluate(() => (window as unknown as { __berthMock: { gets: string[] } }).__berthMock.gets)
  expect(gets.some((url) => /^\/nodes(?:\/|$)/.test(url))).toBe(false)
})


test('CPU reservations are editable independently from hard limits', async ({ page }, testInfo) => {
  await prep(page, 'zh', 'dark')
  await page.setViewportSize({ width: 360, height: 900 })
  await page.goto(`${ORG}/services/svc_worker/settings?tab=resources`)
  await expect(page.getByLabel(zh.wizard.cpuRequest, { exact: true })).toHaveValue('0')
  const limit = page.getByLabel(zh.wizard.cpu, { exact: true })
  const request = page.getByLabel(zh.wizard.cpuRequest, { exact: true })
  await limit.fill('1')
  await request.fill('1001')
  expect(await request.evaluate((e: HTMLInputElement) => e.validity.rangeOverflow)).toBe(true)
  await request.fill('250')
  await page.getByRole('button', { name: zh.common.save, exact: true }).click()
  await expect.poll(async () => page.evaluate(() => {
    const rs = (window as unknown as { __berthMock: { requests: { method: string; path: string; body: any }[] } }).__berthMock.requests
    return rs.filter((r) => r.method === 'PATCH' && r.path.endsWith('/services/svc_worker')).at(-1)?.body.resources
  })).toMatchObject({ cpu_milli: 1000, cpu_request_milli: 250 })
  await expect(request).toHaveValue('250')
  await noOverflow(page)
  await page.screenshot({ path: testInfo.outputPath('cpu-reservation-settings.png'), fullPage: true })
})


test('new service sends a separate CPU reservation', async ({ page }) => {
  await prep(page, 'zh', 'light')
  await page.goto(`${ORG}/projects/prj_shop/new?gh=none`)
  await page.getByLabel('仓库地址').fill('https://github.com/harbor/cpu-request-test')
  await page.getByRole('button', { name: '下一步' }).click()
  await page.getByRole('button', { name: '下一步' }).click()
  await page.getByRole('button', { name: /高级设置/ }).click()
  await page.getByLabel(zh.wizard.cpu, { exact: true }).fill('0.5')
  await page.getByLabel(zh.wizard.cpuRequest, { exact: true }).fill('50')
  await page.getByRole('button', { name: '只创建，先不部署' }).click()
  await expect.poll(async () => page.evaluate(() => {
    const rs = (window as unknown as { __berthMock: { requests: { method: string; path: string; body: any }[] } }).__berthMock.requests
    return rs.filter((r) => r.method === 'POST' && r.path.endsWith('/projects/prj_shop/services')).at(-1)?.body.resources
  })).toMatchObject({ cpu_milli: 500, cpu_request_milli: 50 })
})


test('memory reservation and priority are saved separately from the limit', async ({ page }) => {
  await prep(page, 'zh', 'light')
  await page.goto(`${ORG}/services/svc_worker/settings?tab=resources`)
  const request = page.getByLabel(zh.wizard.memoryRequest, { exact: true })
  await expect(request).toHaveValue('0')
  await page.getByLabel(zh.wizard.memory, { exact: true }).fill('1024')
  await request.fill('1025')
  expect(await request.evaluate((e: HTMLInputElement) => e.validity.rangeOverflow)).toBe(true)
  await request.fill('255') // the server wants at least a quarter of the limit
  expect(await request.evaluate((e: HTMLInputElement) => e.validity.rangeUnderflow)).toBe(true)
  await request.fill('0')
  expect(await request.evaluate((e: HTMLInputElement) => e.validity.valid)).toBe(true)
  await request.fill('512')
  await page.getByLabel(zh.wizard.memoryPriority, { exact: true }).click()
  await page.getByRole('option', { name: zh.wizard.memoryPriorities.high, exact: true }).click()
  await page.getByRole('button', { name: zh.common.save, exact: true }).click()
  await expect.poll(async () => page.evaluate(() => {
    const rs = (window as unknown as { __berthMock: { requests: { method: string; path: string; body: any }[] } }).__berthMock.requests
    return rs.filter((r) => r.method === 'PATCH' && r.path.endsWith('/services/svc_worker')).at(-1)?.body.resources
  })).toMatchObject({ memory_mb: 1024, memory_request_mb: 512, memory_priority: 'high' })
})

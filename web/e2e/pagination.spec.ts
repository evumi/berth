import { expect, test, type Page } from '@playwright/test'
import { en } from '../src/i18n/en'

const ORG = '/o/org_harbor'
const KV = `${ORG}/projects/prj_shop/kv`
const nav = (page: Page) => page.getByRole('navigation', { name: en.common.pagination.label })
const next = (page: Page) => nav(page).getByRole('button', { name: en.common.pagination.next, exact: true })
// Capability data is scoped to production or the shared preview scope, not to each environment.
const previewScope = (page: Page) => page.getByRole('radiogroup', { name: 'Capability resource scope' }).getByRole('radio', { name: 'Preview', exact: true })
const previous = (page: Page) => nav(page).getByRole('button', { name: en.common.pagination.previous, exact: true })

// Override only the list API in the existing mock app, including delayed and empty cursor batches.
async function mockKv(page: Page, mode: 'normal' | 'empty-scan' | 'delete' = 'normal') {
  await page.goto(KV)
  await expect(nav(page)).toBeVisible()
  await page.evaluate(async (mode) => {
    const { api, ApiError } = await import(/* @vite-ignore */ '/src/lib/api.ts' as string)
    const state = { fail: false, hold: false, deleted: false, calls: [] as any[], release: () => {} }
    Object.assign(window, { paginationTest: state })
    api.kvKeys = async (org: string, project: string, env: string, opts: any) => {
      state.calls.push({ org, project, env, ...opts })
      if (opts.cursor && state.hold) await new Promise<void>((resolve) => { state.release = resolve })
      if (opts.cursor && state.fail) throw new ApiError(503, 'unavailable', 'unavailable')
      const item = (key: string) => ({ key, type: 'string', size: 32, ttl_seconds: -1 })
      if (env !== 'env_shop_prod') return { items: [item('preview-key')], next: '' }
      if (opts.prefix) return { items: [item(`${opts.prefix}match`)], next: '' }
      if (!opts.cursor) return { items: Array.from({ length: 50 }, (_, i) => item(`first-${i}`)), next: 'second' }
      if (mode === 'empty-scan' && opts.cursor === 'second') return { items: [], next: 'third' }
      if (mode === 'delete') return { items: state.deleted ? [] : [item('last-key')], next: '' }
      if (opts.cursor === 'terminal') return { items: [], next: '' }
      return { items: [item('second-key')], next: 'terminal' }
    }
    api.kvDelete = async () => { state.deleted = true }
    await (window as any).__berthQueryClient.resetQueries({ queryKey: ['org', 'org_harbor', 'project', 'prj_shop', 'kv'] })
  }, mode)
  await expect(page.getByText('first-0', { exact: true })).toBeVisible()
}

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => {
    localStorage.setItem('berth_lang', 'en')
    localStorage.setItem('berth_theme', 'light')
  })
})

test('KV renders one fixed-size page and supports cached previous, prefix and environment resets', async ({ page }) => {
  await mockKv(page)
  const rows = page.getByTestId('kv-keys').locator('tbody tr')
  await expect(rows).toHaveCount(50)
  await expect(previous(page)).toBeDisabled()
  await next(page).click()
  await expect(nav(page)).toContainText('Page 2')
  await expect(rows).toHaveCount(1)
  await expect(page.getByText('first-0', { exact: true })).toHaveCount(0)
  await previous(page).click()
  await expect(rows).toHaveCount(50)
  await next(page).click()
  await page.getByRole('textbox', { name: en.kv.search }).fill('filtered:')
  await expect(page.getByText('filtered:match', { exact: true })).toBeVisible()
  await expect(nav(page)).toContainText('Page 1')
  await expect(previous(page)).toBeDisabled()
  await expect(next(page)).toBeDisabled()
  await page.getByRole('textbox', { name: en.kv.search }).fill('')
  await expect(rows).toHaveCount(50)
  await next(page).click()
  await previewScope(page).click()
  await expect(page.getByText('preview-key', { exact: true })).toBeVisible()
  await expect(nav(page)).toContainText('Page 1')
  await expect(previous(page)).toBeDisabled()
  const calls = await page.evaluate(() => (window as any).paginationTest.calls)
  expect(calls.every((c: any) => c.limit === 50 && c.org === 'org_harbor' && c.project === 'prj_shop')).toBeTruthy()
  expect(calls.filter((c: any) => c.prefix || c.env === 'env_shop_pr42').every((c: any) => !c.cursor)).toBeTruthy()
})

test('KV oversized SCAN batches render at most 50 rows without dropping keys', async ({ page }) => {
  await mockKv(page)
  await page.evaluate(async () => {
    const { api } = await import(/* @vite-ignore */ '/src/lib/api.ts' as string)
    api.kvKeys = async () => ({ items: Array.from({ length: 123 }, (_, i) => ({ key: `oversized-${i}`, type: 'string', size: 32, ttl_seconds: -1 })), next: '' })
    await (window as any).__berthQueryClient.resetQueries({ queryKey: ['org', 'org_harbor', 'project', 'prj_shop', 'kv'] })
  })
  const rows = page.getByTestId('kv-keys').locator('tbody tr')
  await expect(rows).toHaveCount(50)
  await next(page).click()
  await expect(page.getByText('oversized-50', { exact: true })).toBeVisible()
  await expect(rows).toHaveCount(50)
  await next(page).click()
  await expect(page.getByText('oversized-122', { exact: true })).toBeVisible()
  await expect(rows).toHaveCount(23)
  await expect(next(page)).toBeDisabled()
  await previous(page).click()
  await expect(rows).toHaveCount(50)
})

test('KV empty scan batch retains navigation and empty terminal page falls back', async ({ page }) => {
  await mockKv(page, 'empty-scan')
  await next(page).click()
  await expect(nav(page)).toContainText('Page 2')
  await expect(page.getByText(en.common.pagination.emptyPage)).toBeVisible()
  await expect(next(page)).toBeEnabled()
  await previous(page).click()
  await expect(page.getByText('first-0', { exact: true })).toBeVisible()
  await next(page).click()
  await next(page).click()
  await expect(page.getByText('second-key', { exact: true })).toBeVisible()
  await expect(nav(page)).toContainText('Page 3')
  await next(page).click()
  await expect(next(page)).toBeDisabled()
  await expect(nav(page)).toContainText('Page 3')
  await expect(page.getByText('second-key', { exact: true })).toBeVisible()
})

test('KV page error retains rows and previous navigation; retry loads the requested page', async ({ page }) => {
  await mockKv(page)
  await page.evaluate(() => { (window as any).paginationTest.fail = true })
  await next(page).click()
  await expect(page.getByRole('button', { name: en.common.retry, exact: true })).toBeVisible()
  await expect(page.getByText('first-0', { exact: true })).toBeVisible()
  await expect(nav(page)).toContainText('Page 1')
  await page.evaluate(() => { (window as any).paginationTest.fail = false })
  await page.getByRole('button', { name: en.common.retry, exact: true }).click()
  await expect(page.getByText('second-key', { exact: true })).toBeVisible()
  await expect(nav(page)).toContainText('Page 2')
})

test('KV late next-page response cannot change a new prefix or environment', async ({ page }) => {
  await mockKv(page)
  await page.evaluate(() => { (window as any).paginationTest.hold = true })
  await next(page).click()
  await expect(next(page)).toBeDisabled()
  await expect(previous(page)).toBeDisabled()
  await page.getByRole('textbox', { name: en.kv.search }).fill('fresh:')
  await expect(page.getByText('fresh:match', { exact: true })).toBeVisible()
  await page.evaluate(() => { (window as any).paginationTest.release() })
  await expect(nav(page)).toContainText('Page 1')
  await expect(page.getByText('fresh:match', { exact: true })).toBeVisible()
  await expect(page.getByText('second-key', { exact: true })).toHaveCount(0)
  await previewScope(page).click()
  await expect(page.getByText('preview-key', { exact: true })).toBeVisible()
  await expect(nav(page)).toContainText('Page 1')
})

test('deleting the final KV item returns to the preceding page', async ({ page }) => {
  await mockKv(page, 'delete')
  await next(page).click()
  await expect(page.getByText('last-key', { exact: true })).toBeVisible()
  await page.getByRole('button', { name: 'Delete last-key', exact: true }).click()
  await page.getByRole('dialog').getByRole('button', { name: en.common.delete, exact: true }).click()
  await expect(nav(page)).toContainText('Page 1')
  await expect(page.getByText('first-0', { exact: true })).toBeVisible()
  await expect(next(page)).toBeDisabled()
})

test('audit uses opaque cursor pages, keeps rows on error and handles a full final page', async ({ page }) => {
  await page.goto(`${ORG}/audit`)
  await expect(nav(page)).toBeVisible()
  await page.evaluate(async () => {
    const { api, ApiError } = await import(/* @vite-ignore */ '/src/lib/api.ts' as string)
    const state = { fail: false, calls: [] as any[] }
    Object.assign(window, { auditPagination: state })
    api.audit = async (org: string, before?: string) => {
      state.calls.push({ org, before })
      if (state.fail && before) throw new ApiError(503, 'unavailable', 'unavailable')
      const offset = before === 'opaque:page-two' ? 50 : 0
      return before === 'opaque:end' ? { items: [], next: '' } : {
        items: Array.from({ length: 50 }, (_, i) => ({ id: `entry-${offset + i}`, org_id: org, actor_id: 'usr_owner', action: 'project.create', target: `target-${offset + i}`, at: '2026-10-28T00:00:00Z' })),
        next: offset ? 'opaque:end' : 'opaque:page-two',
      }
    }
    await (window as any).__berthQueryClient.resetQueries({ queryKey: ['org', 'org_harbor', 'audit'] })
  })
  await expect(page.locator('tbody tr')).toHaveCount(50)
  await page.evaluate(() => { (window as any).auditPagination.fail = true })
  await next(page).click()
  await expect(page.getByRole('button', { name: en.common.retry, exact: true })).toBeVisible()
  await expect(page.locator('tbody tr')).toHaveCount(50)
  await page.evaluate(() => { (window as any).auditPagination.fail = false })
  await page.getByRole('button', { name: en.common.retry, exact: true }).click()
  await expect(nav(page)).toContainText('Page 2')
  await expect(page.locator('tbody tr')).toHaveCount(50)
  await expect(page.getByText('target-0', { exact: true })).toHaveCount(0)
  await previous(page).click()
  await expect(nav(page)).toContainText('Page 1')
  await next(page).click()
  await next(page).click()
  await expect(next(page)).toBeDisabled()
  await expect(nav(page)).toContainText('Page 2')
  await expect(page.locator('tbody tr')).toHaveCount(50)
  expect(await page.evaluate(() => (window as any).auditPagination.calls.at(-1))).toEqual({ org: 'org_harbor', before: 'opaque:end' })
})

for (const theme of ['light', 'dark']) {
  for (const width of [390, 1440]) {
    test(`pagination layout ${theme} ${width}`, async ({ page }, testInfo) => {
      await page.setViewportSize({ width, height: 900 })
      await page.addInitScript((theme) => localStorage.setItem('berth_theme', theme), theme)
      for (const [name, path] of [['kv', KV], ['audit', `${ORG}/audit`]] as const) {
        await page.goto(path)
        await expect(nav(page)).toBeVisible()
        await nav(page).scrollIntoViewIfNeeded()
        expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBeTruthy()
        await page.screenshot({ path: testInfo.outputPath(`${name}-${theme}-${width}.png`) })
      }
    })
  }
}

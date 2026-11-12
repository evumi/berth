import { test, expect, type Page } from '@playwright/test'
import { zh } from '../src/i18n/zh'
import { systemStorageEn as EN, systemStorageZh as S } from '../src/i18n/system-storage'

const PAGE = '/o/org_harbor/settings/system?section=storage&mock=in'
const ORPHAN = 'berth-org_retired-svc_postgres-env_old-data'
type Request = { method: string; path: string; body: any }
async function requests(page: Page): Promise<Request[]> {
  return page.evaluate(() => (window as unknown as { __berthMock: { requests: Request[] } }).__berthMock.requests)
}
async function fit(page: Page) {
  expect(await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)).toBeLessThanOrEqual(0)
}
async function serviceOrder(page: Page) {
  return page.getByTestId('storage-services').locator('tbody tr td:first-child p, tbody tr td:first-child a').allInnerTexts()
}

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => { localStorage.setItem('berth_theme', 'light'); localStorage.setItem('berth_lang', 'zh') })
})

test('storage shows per-node usage and a sortable per-service table', async ({ page }) => {
  await page.goto(PAGE)
  await expect(page.getByRole('link', { name: S.title, exact: true })).toHaveAttribute('aria-current', 'page')
  const nodes = page.getByTestId('storage-node')
  await expect(nodes).toHaveCount(3)
  await expect(nodes.first()).toContainText(S.kinds.build_cache)
  await expect(nodes.first().getByRole('img')).toHaveAccessibleName(S.used('142 GB', '200 GB'))
  await expect(nodes.nth(1)).toContainText(S.status.agent_too_old)
  await expect(page.getByText(ORPHAN)).toBeVisible()
  // Biggest first; the other organization's row has no names.
  expect((await serviceOrder(page))[0]).toBe('postgres')
  await expect(page.getByTestId('storage-services')).toContainText(S.hiddenOrg)
  await expect(page.getByTestId('storage-services')).toContainText(S.deleted)
  await page.getByRole('button', { name: S.sortBy(S.images) }).click()
  expect((await serviceOrder(page))[0]).toBe('web')
  await page.getByRole('button', { name: S.sortBy(S.service) }).click()
  expect((await serviceOrder(page))[0]).toBe('api')
})

test('service cleanup previews the bytes and sends only that service', async ({ page }) => {
  await page.goto(PAGE)
  await page.getByRole('button', { name: S.cleanupService('web') }).click()
  const dialog = page.getByRole('dialog')
  await expect(dialog).toContainText(S.cleanupScopeService('web'))
  await expect(dialog.getByText(S.steps.build_cache, { exact: true })).toHaveCount(0)
  await expect(dialog.getByTestId('storage-preview')).toHaveText(S.willFree('4.2 GB'))
  expect((await requests(page)).filter((r) => r.path === '/platform/storage/cleanup/preview').map((r) => r.body)).toEqual([
    { images: true, build_cache: false, logs: true, temp_dirs: false, org_id: 'org_harbor', service_id: 'svc_web' },
  ])
  expect((await requests(page)).filter((r) => r.path === '/platform/storage/cleanup')).toHaveLength(0)
  await dialog.getByRole('button', { name: S.confirm('4.2 GB') }).click()
  // The service spans every node; the two that cannot clean up are listed before closing.
  await expect(dialog.getByTestId('storage-cleanup-result')).toContainText(S.freed('4.2 GB'))
  await dialog.getByRole('button', { name: S.close }).click()
  await expect(dialog).toHaveCount(0)
  const sent = (await requests(page)).filter((r) => r.path === '/platform/storage/cleanup').at(-1)!
  expect(sent.body).toEqual({ images: true, build_cache: false, logs: true, temp_dirs: false, org_id: 'org_harbor', service_id: 'svc_web' })
})

test('node cleanup recomputes the preview when steps change', async ({ page }) => {
  await page.goto(PAGE)
  await page.getByRole('button', { name: S.cleanupNode }).click()
  const dialog = page.getByRole('dialog')
  await expect(dialog.getByTestId('storage-preview')).toHaveText(S.willFree('36 GB'))
  await dialog.getByRole('checkbox').nth(1).uncheck() // build cache
  await expect(dialog.getByTestId('storage-preview')).toHaveText(S.willFree('15 GB'))
  await dialog.getByRole('button', { name: S.confirm('15 GB') }).click()
  await expect(dialog).toHaveCount(0)
  expect((await requests(page)).filter((r) => r.path === '/platform/storage/cleanup').at(-1)!.body).toEqual({ images: true, build_cache: false, logs: true, temp_dirs: true, node_id: 'node_tokyo1' })
})

test('deleting an orphaned volume warns and needs its exact name', async ({ page }) => {
  await page.goto(PAGE)
  await page.getByRole('button', { name: zh.common.delete }).click()
  const dialog = page.getByRole('dialog')
  await expect(dialog).toContainText(S.deleteWarning)
  await expect(dialog).toContainText(S.deleteChecks)
  await expect(dialog.getByTestId('storage-volume-preview')).toHaveText(S.deleteSize('5.0 GB'))
  const confirm = dialog.getByRole('button', { name: S.deleteVolume })
  await expect(confirm).toBeDisabled()
  await dialog.getByLabel(zh.common.typeToConfirm(ORPHAN)).fill(ORPHAN.slice(0, -1))
  await expect(confirm).toBeDisabled()
  await dialog.getByLabel(zh.common.typeToConfirm(ORPHAN)).fill(ORPHAN)
  await confirm.click()
  await expect(dialog).toHaveCount(0)
  expect((await requests(page)).find((r) => r.method === 'DELETE')!.body).toEqual({ confirm: ORPHAN })
  await expect(page.getByText(ORPHAN)).toHaveCount(0)
})

test('storage fits a phone in dark mode and in English', async ({ page }) => {
  await page.addInitScript(() => { localStorage.setItem('berth_theme', 'dark'); localStorage.setItem('berth_lang', 'en') })
  await page.setViewportSize({ width: 375, height: 812 })
  await page.goto(PAGE)
  await expect(page.getByTestId('storage-node').first()).toContainText(EN.kinds.images_in_use)
  await expect(page.locator('html')).toHaveAttribute('data-theme', 'dark')
  await fit(page)
  await page.getByRole('button', { name: EN.cleanupAll }).click()
  await expect(page.getByRole('dialog').getByTestId('storage-preview')).toBeVisible()
  await fit(page)
})

test('a failed refresh shows the last numbers with its error and stops polling', async ({ page }) => {
  await page.goto(PAGE + '&storage=stale')
  const node = page.getByTestId('storage-node').first()
  await expect(node).toContainText(S.refreshFailed)
  await expect(node).toContainText('storage report request failed')
  await expect(node).toContainText(S.kinds.build_cache)
  await expect(node).not.toContainText(S.refreshing)
  const gets = () => page.evaluate(() => (window as unknown as { __berthMock: { gets: string[] } }).__berthMock.gets.filter((p) => p === '/platform/storage').length)
  const before = await gets()
  await page.waitForTimeout(3_500)
  expect(await gets()).toBe(before)
})

test('storage is for platform admins only', async ({ page }) => {
  await page.goto('/o/org_harbor/settings/system?section=storage&mock=in&admin=0')
  await expect(page.getByText('只有平台管理员可以管理系统设置。')).toBeVisible()
  await expect(page.getByTestId('storage-node')).toHaveCount(0)
})

test('unused images whose layers are all shared can still be cleaned up', async ({ page }) => {
  await page.goto(PAGE)
  await page.getByRole('button', { name: S.cleanupService('svc_old1') }).click()
  const dialog = page.getByRole('dialog')
  await dialog.getByRole('checkbox').nth(1).uncheck() // logs
  await expect(dialog.getByTestId('storage-preview')).toHaveText(S.willFree(S.sharedLayers))
  await expect(dialog.getByRole('button', { name: S.confirm(S.sharedLayers) })).toBeEnabled()
})

test('a cleanup with failed nodes shows them before closing', async ({ page }) => {
  await page.goto(PAGE)
  await page.getByRole('button', { name: S.cleanupAll }).click()
  const dialog = page.getByRole('dialog')
  await expect(dialog.getByTestId('storage-preview')).toHaveText(S.willFree('36 GB'))
  await dialog.getByRole('button', { name: S.confirm('36 GB') }).click()
  const result = dialog.getByTestId('storage-cleanup-result')
  await expect(result).toContainText(S.partial)
  await expect(result).toContainText(S.status.agent_too_old)
  await expect(result).toContainText(S.status.offline)
  await dialog.getByRole('button', { name: S.close }).click()
  await expect(dialog).toHaveCount(0)
})

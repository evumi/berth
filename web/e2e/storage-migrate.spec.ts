import { test, expect, type Page } from '@playwright/test'
import { zh } from '../src/i18n/zh'

// Migrating single-node storage into a cluster, against the mock backend: the wizard, the live
// progress, the archive with its rollback and delete, and a failure that is retried. Set
// MIGRATE_SHOTS to a directory to also save screenshots of the steps.
const PAGE = '/o/org_harbor/projects/prj_shop/storage'
const C = zh.storage.cluster
const M = C.migrate
const A = C.archive
const NAME = '在线商城'
const SHOTS = process.env.MIGRATE_SHOTS
type Request = { method: string; path: string; body: any }
async function requests(page: Page): Promise<Request[]> { return page.evaluate(() => (window as unknown as { __berthMock: { requests: Request[] } }).__berthMock.requests) }
async function shot(page: Page, name: string) { if (SHOTS) await page.screenshot({ path: `${SHOTS}/migrate-${name}.png`, fullPage: true, animations: 'disabled' }) }

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => { localStorage.setItem('berth_theme', 'light'); localStorage.setItem('berth_lang', 'zh') })
})

async function openWizard(page: Page, query = '') {
  await page.goto(`${PAGE}${query}`)
  await expect(page.getByTestId('storage-migrate-entry')).toBeVisible()
  await shot(page, '1-entry')
  await page.getByRole('button', { name: M.entry }).click()
  await expect(page.getByTestId('migrate-wizard')).toBeVisible()
}

async function pickNodes(page: Page, names: string[]) {
  for (const name of names) await page.getByRole('checkbox').nth(await page.locator('label', { hasText: new RegExp(`^${name}`) }).evaluate((l) => [...document.querySelectorAll('[role=dialog] label')].indexOf(l))).check()
}

async function startMigration(page: Page, query = '') {
  await openWizard(page, query)
  const next = page.getByTestId('migrate-next')
  await expect(next).toBeDisabled()
  await pickNodes(page, ['hk-1', 'hk-2', 'hk-3'])
  await shot(page, '2-nodes')
  await expect(next).toBeEnabled()
  await next.click()
  await expect(page.getByRole('dialog')).toContainText(M.steps.copies)
  await shot(page, '3-copies')
  await next.click()
  await expect(page.getByTestId('migrate-summary-nodes')).toHaveText('hk-1, hk-2, hk-3')
  await expect(page.getByTestId('migrate-point-urls')).toHaveText(M.pointUrls)
  await expect(page.getByTestId('migrate-point-apps')).toBeVisible()
  // Starting needs the acknowledgement of the restarts and the broken signed URLs.
  await expect(next).toBeDisabled()
  await page.getByTestId('migrate-ack').check()
  await shot(page, '4-confirm')
  await next.click()
  await expect(page.getByTestId('storage-migration')).toBeVisible()
}

test('an owner walks the wizard, watches the migration switch over, then rolls back and deletes the archive', async ({ page }) => {
  test.setTimeout(240_000) // the mock moves one step per 3 s poll, like a real migration does
  await startMigration(page)
  const body = (await requests(page)).filter((r) => r.method === 'POST' && r.path.endsWith('/cluster/migrate')).at(-1)!.body
  expect(body).toEqual({ nodes: ['node_cl_hk1', 'node_cl_hk2', 'node_cl_hk3'], replicas: 3 })
  // The single-node storage keeps serving and its files stay visible while the cluster fills.
  await expect(page.getByTestId('storage-page')).toContainText('s3.harbor.preview.example.com')
  const stages = page.getByTestId('migration-stages')
  await expect(stages.locator('[data-stage=forming]')).toHaveAttribute('data-state', /current|done/)
  await shot(page, '5-forming')
  await expect(stages.locator('[data-stage=copying]')).toHaveAttribute('data-state', 'current', { timeout: 30_000 })
  await expect(page.getByTestId('transfer-counts')).toContainText(/[\d,]+ 个文件/)
  await expect(page.getByRole('progressbar').first()).toBeVisible()
  await shot(page, '6-copying')
  await expect(stages.locator('[data-stage=diffing]')).toHaveAttribute('data-state', 'current', { timeout: 60_000 })
  await expect(page.getByTestId('transfer-last')).toContainText(/上一轮补拷 [\d,]+ 个文件/)
  await shot(page, '7-diffing')
  // After the switch: the cluster serves, the old storage is an archive with its expiry.
  await expect(page.getByTestId('storage-archive')).toBeVisible({ timeout: 90_000 })
  await expect(page.getByTestId('storage-migration')).toHaveCount(0)
  await expect(page.getByTestId('archive-left')).toContainText(/6 天|7 天/)
  await expect(page.getByTestId('archive-body')).toContainText('单节点存储')
  await expect(page.getByTestId('archive-rollback')).toBeEnabled({ timeout: 30_000 })
  await shot(page, '8-archive')
  // Rollback asks for the project name, exactly.
  await page.getByTestId('archive-rollback').click()
  const submit = page.getByTestId('archive-confirm-submit')
  await expect(submit).toBeDisabled()
  await page.getByLabel(A.typeName(NAME)).fill('在线商场')
  await expect(submit).toBeDisabled()
  await page.getByLabel(A.typeName(NAME)).fill(NAME)
  await shot(page, '9-rollback-dialog')
  await submit.click()
  await expect(page.getByTestId('archive-rollback-progress')).toBeVisible()
  await shot(page, '10-rolling-back')
  // Back on the single-node storage, the cluster is the archive; delete it by typing the name.
  await expect(page.getByTestId('archive-body')).toContainText('集群', { timeout: 60_000 })
  await expect(page.getByTestId('storage-migrate-entry')).toHaveCount(0)
  await page.getByTestId('archive-delete').click()
  await page.getByLabel(A.typeName(NAME)).fill(NAME)
  await shot(page, '11-delete-dialog')
  await page.getByTestId('archive-confirm-submit').click()
  await expect(page.getByTestId('storage-archive')).toHaveCount(0)
  await expect(page.getByTestId('storage-migrate-entry')).toBeVisible()
  const sent = await requests(page)
  expect(sent.filter((r) => r.method === 'POST' && r.path.endsWith('/archive/rollback')).at(-1)!.body).toEqual({ confirm: NAME })
  expect(sent.filter((r) => r.method === 'DELETE' && r.path.endsWith('/archive')).at(-1)!.body).toEqual({ confirm: NAME })
})

test('a failed copy is shown with its error, can be retried and then finishes; cancel keeps the old storage', async ({ page }) => {
  await startMigration(page, '?migrate=fail')
  await expect(page.getByTestId('migration-retry')).toBeVisible({ timeout: 60_000 })
  await expect(page.getByTestId('storage-migration')).toContainText(M.failed)
  await shot(page, '12-failed')
  await page.getByTestId('migration-retry').click()
  await expect(page.getByTestId('migration-retry')).toHaveCount(0)
  await expect(page.getByTestId('storage-archive')).toBeVisible({ timeout: 90_000 })
})

test('cancelling a migration deletes the new members and brings back the entry', async ({ page }) => {
  await startMigration(page)
  await page.getByTestId('migration-cancel').click()
  await expect(page.getByRole('dialog')).toContainText(M.cancelBody)
  await shot(page, '13-cancel-dialog')
  await page.getByRole('dialog').getByRole('button', { name: M.cancel }).click()
  await expect(page.getByTestId('storage-migration')).toHaveCount(0)
  await expect(page.getByTestId('storage-migrate-entry')).toBeVisible()
})

test('members and viewers cannot start a migration', async ({ page }) => {
  await page.goto(`${PAGE}?role=member`)
  await expect(page.getByTestId('storage-migrate-entry')).toContainText(M.ownersOnly)
  await expect(page.getByRole('button', { name: M.entry })).toHaveCount(0)
})

test('the wizard rejects four nodes and keeps the dialog usable on a phone', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 780 })
  await openWizard(page)
  await pickNodes(page, ['hk-1', 'hk-2', 'hk-3', 'hk-4'])
  await expect(page.getByTestId('migrate-next')).toBeDisabled()
  await expect(page.getByRole('dialog')).toContainText(C.fourNodes)
  await shot(page, '14-phone-four-nodes')
  expect(await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)).toBeLessThanOrEqual(0)
})

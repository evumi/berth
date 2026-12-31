import { test, expect, type Page } from '@playwright/test'
import { zh } from '../src/i18n/zh'

// The mesh card, its set-up and its upgrade against the mock backend (src/mock/mesh.ts).
const m = zh.mesh
const open = (page: Page, path: string, mesh: string) => page.goto(`/o/org_harbor/${path}${path.includes('?') ? '&' : '?'}mock=in&admin=1&mesh=${mesh}`)

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'zh'))
})

test('the first extra machine without a private network goes through the set-up', async ({ page }) => {
  await open(page, 'nodes', 'disabled')
  await page.getByRole('button', { name: zh.nodes.add }).first().click()
  await page.getByTestId('add-node-question').getByText(m.add.no, { exact: true }).click()
  await page.getByRole('button', { name: m.add.next }).click()
  await expect(page.getByLabel(m.setup.domain)).toHaveValue('mesh.example.com')
  await page.getByTestId('mesh-setup-start').click()
  await expect(page.getByTestId('mesh-dns')).toContainText('203.0.113.10')
  await expect(page.getByTestId('mesh-setup-cancel')).toBeVisible()
  // The panel goes away and comes back; the page says so and goes on by itself.
  await expect(page.getByRole('dialog').getByText(m.restarting)).toBeVisible({ timeout: 20_000 })
  await expect(page.getByTestId('mesh-setup-cancel')).toHaveCount(0)
  await expect(page.getByText(m.setup.done)).toBeVisible({ timeout: 20_000 })
  await page.getByRole('dialog').getByRole('button', { name: zh.nodes.add }).click()
  // The mesh is there now: straight to the command.
  await expect(page.getByTestId('add-node-question')).toHaveCount(0)
  await expect(page.locator('#add-node-private-ip')).toHaveCount(0)
})

test('a machine on the private network gets its address into the command', async ({ page }) => {
  await open(page, 'nodes', 'disabled')
  await page.getByRole('button', { name: zh.nodes.add }).first().click()
  await page.getByRole('button', { name: m.add.next }).click()
  const generate = page.getByRole('dialog').getByRole('button', { name: /生成/ })
  await page.locator('#add-node-private-ip').fill('203.0.113.20')
  await expect(generate).toBeDisabled()
  await page.locator('#add-node-private-ip').fill('10.10.0.11')
  await generate.click()
  await expect(page.getByRole('dialog')).toContainText('--backend-ip 10.10.0.11')
})

test('upgrade: the impact is confirmed, and the old version stays available', async ({ page }) => {
  await open(page, 'updates', 'upgrade')
  await page.getByTestId('mesh-upgrade-start').click()
  await expect(page.getByTestId('mesh-impact')).toContainText('home-nas')
  await page.getByRole('dialog').getByRole('button', { name: m.updates.confirm, exact: true }).click()
  await expect(page.getByTestId('mesh-progress')).toBeVisible()
  await expect(page.getByTestId('mesh-upgrade-start')).toHaveCount(0)
  await expect(page.getByTestId('mesh-rollback')).toBeVisible({ timeout: 30_000 })
})

test('issues about one node are shown at that node only', async ({ page }) => {
  await open(page, 'nodes', 'conflict')
  await expect(page.getByText(m.issues.version_conflict!.title)).toBeVisible()
  await expect(page.getByTestId('mesh-alert')).toHaveCount(0)
  await open(page, 'nodes', 'down')
  await expect(page.getByTestId('mesh-alert')).toHaveCount(1)
  // It leads to the mesh tab, which has the card and says it there.
  await page.getByTestId('mesh-alert').getByRole('link').click()
  await expect(page.getByTestId('nodes-tabs').locator('[aria-current="page"]')).toHaveText(zh.nodes.tabs.mesh)
  await expect(page.getByTestId('mesh-card')).toBeVisible()
  await expect(page.getByTestId('mesh-alert')).toHaveCount(0)
})

test('a cancelled set-up is over once it was taken back, and is no failure', async ({ page }) => {
  await open(page, 'nodes?tab=mesh', 'disabled')
  await page.getByTestId('mesh-setup').click()
  await page.getByTestId('mesh-setup-start').click()
  await page.getByTestId('mesh-setup-cancel').click()
  await expect(page.getByTestId('mesh-setup-cancel')).toBeDisabled()
  await expect(page.getByTestId('mesh-setup-cancel')).toHaveText(m.setup.cancelling)
  await expect(page.getByText(m.setup.cancelled, { exact: true })).toHaveCount(0)
  await expect(page.getByText(m.setup.cancelled, { exact: true })).toBeVisible({ timeout: 10_000 })
  await expect(page.getByTestId('mesh-setup-start')).toBeVisible()
  await expect(page.getByTestId('mesh-outcome')).toHaveCount(0)
})

test('further machines on a private network need their address too', async ({ page }) => {
  await open(page, 'nodes', 'private')
  await page.getByRole('button', { name: zh.nodes.add }).first().click()
  await expect(page.getByTestId('add-node-question')).toHaveCount(0)
  await expect(page.locator('#add-node-private-ip')).toBeVisible()
  // The set-up is not for this platform: the card says why instead of offering it.
  await open(page, 'nodes?tab=mesh', 'private')
  await expect(page.getByTestId('mesh-card')).toContainText(m.reasons.private_network!)
  await expect(page.getByTestId('mesh-setup')).toHaveCount(0)
})

test('renewal by Berth can be resumed after another tool wrote the certificate', async ({ page }) => {
  await open(page, 'nodes?tab=mesh', 'overwritten')
  await page.getByTestId('mesh-certificate').click()
  await page.getByRole('dialog').getByRole('button', { name: m.cert.resume }).click()
  await expect(page.getByTestId('mesh-progress')).toBeVisible()
  await expect(page.getByTestId('mesh-issues')).toHaveCount(0, { timeout: 20_000 })
})

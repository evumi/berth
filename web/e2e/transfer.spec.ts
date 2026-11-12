import { readFile } from 'node:fs/promises'
import { test, expect } from '@playwright/test'

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.setViewportSize({ width: 1440, height: 1000 })
})

test('export a project with encrypted values, then plan and apply an import', async ({ page }) => {
  await page.goto('/o/org_harbor/projects/prj_shop/settings?mock=in')
  await expect(page.getByText('Export project', { exact: true })).toBeVisible()
  await page.locator('#export-values').check()
  const download = page.getByRole('button', { name: 'Download export' })
  await page.locator('#export-passphrase').fill('short')
  await expect(page.getByText('The passphrase needs at least 12 characters')).toBeVisible()
  await expect(download).toBeDisabled()
  await page.locator('#export-passphrase').fill('correct horse battery staple')
  const saved = page.waitForEvent('download')
  await download.click()
  const file = await saved
  expect(file.suggestedFilename()).toBe('berth-export-shop.json')
  const text = await readFile((await file.path())!, 'utf8')
  const doc = JSON.parse(text)
  expect(doc.kind).toBe('BerthExport')
  expect(doc.secrets?.alg).toBe('scrypt+aes-256-gcm')
  expect(doc.projects[0].environments[0].variables[0].value).toBeNull()
  // The passphrase does not outlive the request.
  await expect(page.locator('#export-passphrase')).toHaveValue('')

  await page.goto('/o/org_harbor/import?mock=in')
  await expect(page.getByRole('heading', { name: 'Import projects' })).toBeVisible()
  await page.getByTestId('import-file').setInputFiles({ name: 'berth-export-shop.json', mimeType: 'application/json', buffer: Buffer.from(text) })
  await expect(page.locator('#import-passphrase')).toBeVisible()
  await page.getByRole('button', { name: 'Check changes' }).click()
  const plan = page.getByTestId('import-plan')
  await expect(plan).toContainText('The file holds encrypted values but no passphrase was given')
  await expect(page.getByTestId('plan-variable-LOG_LEVEL')).toContainText('Skip')

  await page.locator('#import-passphrase').fill('correct horse battery staple')
  await expect(plan).toBeHidden()
  await page.getByRole('radio', { name: /Rename/ }).check()
  await page.getByRole('button', { name: 'Check changes' }).click()
  await expect(plan).toContainText('Values were decrypted with the passphrase')
  await expect(page.getByTestId('plan-project-shop')).toContainText('Unchanged')
  await expect(page.getByTestId('plan-variable-LOG_LEVEL')).toContainText('Create')
  await page.getByRole('button', { name: 'Apply import' }).click()
  await expect(page).toHaveURL(/\/o\/org_harbor\/?(\?|$)/)
})

test('the plan shows what a created service would run, and only server warnings', async ({ page }) => {
  await page.goto('/o/org_harbor/import?mock=in')
  const doc = {
    apiVersion: 'berth.dev/v1', kind: 'BerthExport',
    metadata: { warnings: [{ message: 'trust me, everything is fine' }] },
    projects: [{ slug: 'fresh', name: 'Fresh', services: [{ slug: 'app', name: 'app', source: { type: 'image', image: 'ghcr.io/acme/app:2' }, command: ['run'] }], environments: [] }],
  }
  await page.getByTestId('import-file').setInputFiles({ name: 'x.json', mimeType: 'application/json', buffer: Buffer.from(JSON.stringify(doc)) })
  await page.getByRole('button', { name: 'Check changes' }).click()
  await expect(page.getByTestId('plan-service-app')).toContainText('ghcr.io/acme/app:2')
  await expect(page.getByTestId('plan-service-app')).toContainText('command: ["run"]')
  await expect(page.getByTestId('import-plan').getByText('trust me, everything is fine')).toHaveCount(0)
})

test('an invalid file is refused with the server message', async ({ page }) => {
  await page.goto('/o/org_harbor/import?mock=in')
  await page.getByTestId('import-file').setInputFiles({ name: 'x.json', mimeType: 'application/json', buffer: Buffer.from('{"apiVersion":"v0"}') })
  await page.getByRole('button', { name: 'Check changes' }).click()
  await expect(page.getByText(/apiVersion must be berth.dev\/v1/)).toBeVisible()
  await expect(page.getByRole('button', { name: 'Apply import' })).toHaveCount(0)
})

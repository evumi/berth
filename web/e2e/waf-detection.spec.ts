import { test, expect } from '@playwright/test'
import { selectOption } from './select'

// Attack detection (docs/WAF.md "Attack detection"): the project firewall's Attack detection tab
// against the mock backend.
const URL = '/o/org_harbor/projects/prj_shop/settings/previews?section=waf&mock=in'

test.beforeEach(async ({ page }) => { await page.addInitScript(() => localStorage.setItem('berth_lang', 'en')) })

test('switches to enforce after a confirm, and releases a ban', async ({ page }) => {
  await page.goto(URL)
  await page.getByRole('radio', { name: 'Attack detection' }).click()
  await expect(page.getByText('Not protected: tokyo-2')).toBeVisible()

  const previews = page.getByRole('radiogroup', { name: 'Detection mode for Previews' })
  await expect(previews.getByRole('radio', { name: 'Observe' })).toBeChecked()
  await previews.getByRole('radio', { name: 'Enforce' }).click()
  await expect(page.getByRole('dialog')).toContainText('403 for 15 minutes')
  await page.getByRole('dialog').getByRole('button', { name: 'Cancel' }).click()
  await expect(previews.getByRole('radio', { name: 'Observe' })).toBeChecked()
  await previews.getByRole('radio', { name: 'Enforce' }).click()
  await page.getByRole('dialog').getByRole('button', { name: 'Enforce' }).click()
  await expect(previews.getByRole('radio', { name: 'Enforce' })).toBeChecked()

  const bans = page.getByTestId('waf-bans')
  await expect(bans.getByText('203.0.113.7')).toBeVisible()
  await expect(bans.getByText('Began in another project')).toBeVisible()
  await expect(bans.getByText('198.51.100.8')).toHaveCount(0)
  await bans.getByRole('button', { name: 'Release 203.0.113.7' }).click()
  await page.getByRole('dialog').getByRole('button', { name: 'Release', exact: true }).click()
  await expect(page.getByText('Ban released')).toBeVisible()
  await expect(bans.getByText('203.0.113.7')).toHaveCount(0)
  await expect(page.getByTestId('waf-detections').getByText(/Released/).first()).toBeVisible()
})

test('saves advanced settings, shows the API field error, and pages the detections', async ({ page }) => {
  await page.goto(URL)
  await page.getByRole('radio', { name: 'Attack detection' }).click()
  const production = page.getByRole('region', { name: 'Production' })
  await production.getByText('Advanced').click()
  await production.getByLabel('Allowed IPs').fill('not-an-ip')
  await production.getByRole('button', { name: 'Save' }).click()
  await expect(production.getByText('"not-an-ip" is not an IP address or CIDR range')).toBeVisible()
  await production.getByLabel('Allowed IPs').fill('198.51.100.0/24')
  await production.getByRole('button', { name: 'Save' }).click()
  await expect(page.getByText('Attack detection saved')).toBeVisible()

  const rows = page.getByTestId('waf-detections').getByRole('listitem')
  await expect(rows).toHaveCount(20)
  await page.getByRole('button', { name: 'Load more' }).click()
  await expect(rows).toHaveCount(25)
  await selectOption(page.getByLabel('Level'), 'limit')
  await expect(rows).toHaveCount(1)
  await expect(rows).toContainText('Rate limited')
})

test('viewers see but cannot change', async ({ page }) => {
  await page.goto(URL + '&role=viewer')
  await page.getByRole('radio', { name: 'Attack detection' }).click()
  await expect(page.getByTestId('waf-bans')).toBeVisible()
  await expect(page.getByRole('radiogroup', { name: 'Detection mode for Production' }).getByRole('radio', { name: 'Off' })).toBeDisabled()
  await expect(page.getByRole('button', { name: /^Release / })).toHaveCount(0)
})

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
  await page.getByRole('radio', { name: 'Recent detections' }).click()
  await page.getByTestId('waf-detections').getByText('203.0.113.7', { exact: true }).click()
  await expect(page.getByRole('dialog')).toContainText('Released')
  await expect(page.getByRole('dialog')).toContainText('Scanner paths')
})

test('saves advanced settings, shows the API field error, and pages the detections', async ({ page }) => {
  await page.goto(URL)
  await page.getByRole('radio', { name: 'Attack detection' }).click()
  await page.getByRole('button', { name: 'Detection settings for Production' }).click()
  const dialog = page.getByRole('dialog')
  await dialog.getByLabel('Ban at').fill('0')
  await dialog.getByRole('radio', { name: 'Exceptions' }).click()
  await dialog.getByLabel('Allowed IPs').fill('not-an-ip')
  // An error in a group that is not shown brings that group back.
  await dialog.getByRole('button', { name: 'Save' }).click()
  await expect(dialog.getByLabel('Ban at')).toBeFocused()
  await dialog.getByLabel('Ban at').fill('100')
  await dialog.getByRole('button', { name: 'Save' }).click()
  await expect(dialog.getByText('"not-an-ip" is not an IP address or CIDR range')).toBeVisible()
  await dialog.getByLabel('Allowed IPs').fill('198.51.100.0/24')
  await dialog.getByRole('button', { name: 'Save' }).click()
  await expect(page.getByText('Attack detection saved')).toBeVisible()
  await expect(dialog).toHaveCount(0)

  await page.getByRole('radio', { name: 'Recent detections' }).click()
  const rows = page.getByTestId('waf-detections').locator('tbody tr')
  await expect(rows).toHaveCount(5)
  await expect(rows.first()).toContainText('203.0.113.7')
  await page.getByRole('button', { name: 'Next' }).click()
  await expect(rows.first()).toContainText('198.51.100.201')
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

test('makes an app event key, shows it once, and deletes it', async ({ page }) => {
  await page.goto(URL)
  await page.getByRole('radio', { name: 'Attack detection' }).click()
  const open = () => page.getByRole('button', { name: 'Detection settings for Production' }).click()
  const dialog = page.getByRole('dialog', { name: 'Detection settings for Production' })
  await open()
  await dialog.getByRole('radio', { name: 'App events' }).click()
  await dialog.getByRole('button', { name: 'New key' }).click()
  await expect(dialog.getByText(/^wek_\w+\.[0-9a-f]{64}$/)).toBeVisible()
  await dialog.getByRole('button', { name: 'New key' }).click()
  await expect(dialog.getByRole('button', { name: 'New key' })).toBeDisabled()
  await dialog.getByRole('checkbox', { name: 'Failed sign-in' }).uncheck()
  await dialog.getByRole('button', { name: 'Save' }).click()
  await expect(dialog).toHaveCount(0)
  await open()
  await dialog.getByRole('radio', { name: 'App events' }).click()
  await expect(dialog.getByRole('checkbox', { name: 'Failed sign-in' })).not.toBeChecked()
  await expect(dialog.getByText(/\.[0-9a-f]{64}$/)).toHaveCount(0)
  await dialog.getByRole('button', { name: /^Delete key wek_/ }).first().click()
  await page.getByRole('button', { name: 'Delete key', exact: true }).click()
  await expect(dialog.getByRole('button', { name: /^Delete key wek_/ })).toHaveCount(1)
})

test('fits one laptop screen', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.goto(URL)
  await page.getByRole('radio', { name: 'Attack detection' }).click()
  // The update notice is the mock's; it is gone for good once closed.
  await page.getByRole('button', { name: 'Don’t show this version again' }).click()
  for (const view of ['Active bans', 'Recent detections']) {
    await page.getByRole('radio', { name: view }).click()
    const list = page.getByTestId(view === 'Active bans' ? 'waf-bans' : 'waf-detections')
    await expect(list).toBeVisible()
    expect((await list.boundingBox())!.y + (await list.boundingBox())!.height).toBeLessThanOrEqual(900)
  }
})

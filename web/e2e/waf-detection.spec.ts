import { test, expect, type Page } from '@playwright/test'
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

const openTab = async (page: Page, query = '') => {
  await page.goto(URL + query)
  await page.getByRole('radio', { name: 'Attack detection' }).click()
}

test('blocks an address, warns, refuses, and lifts', async ({ page }) => {
  await openTab(page)
  const list = page.getByTestId('waf-bans')
  await expect(list).toContainText('Manual · production')
  await expect(list).toContainText('Automatic · ')

  await page.getByRole('button', { name: 'Block IP' }).click()
  const dialog = page.getByRole('dialog', { name: 'Block an IP' })
  const address = dialog.getByLabel('Address or range')
  await address.fill('10.0.0.1')
  await dialog.getByRole('button', { name: 'Block', exact: true }).click()
  await expect(dialog.getByText('Enter a public IP or a CIDR range')).toBeVisible()

  // A refusal offers no way on; editing the address clears it.
  await address.fill('198.51.100.250')
  await dialog.getByRole('button', { name: 'Block', exact: true }).click()
  await expect(dialog).toContainText('Berth’s own servers')
  await expect(dialog.getByRole('button', { name: 'Block', exact: true })).toBeDisabled()

  await address.fill('198.51.100.0/22')
  await dialog.getByRole('button', { name: 'Block', exact: true }).click()
  await expect(dialog).toContainText('This cannot be blocked')
  await address.fill('2001:db8::/40')
  await dialog.getByRole('button', { name: 'Block', exact: true }).click()
  await expect(dialog).toContainText('wide range')
  await address.fill('198.51.100.77')
  await dialog.getByRole('button', { name: 'Block', exact: true }).click()
  await expect(dialog).toContainText('your own address')
  await dialog.getByRole('button', { name: 'Block anyway' }).click()
  await expect(page.getByText('198.51.100.77 blocked')).toBeVisible()
  await expect(list).toContainText('198.51.100.77')

  await list.getByRole('button', { name: 'Release 198.51.100.77' }).click()
  await page.getByRole('dialog').getByRole('button', { name: 'Release', exact: true }).click()
  await expect(list.getByText('198.51.100.77')).toHaveCount(0)
  await page.getByRole('button', { name: 'Show ended manual blocks' }).click()
  await expect(page.getByTestId('waf-ended')).toContainText('198.51.100.77')
})

test('offers the /64 of an IPv6 address', async ({ page }) => {
  await openTab(page)
  await page.getByRole('button', { name: 'Block IP' }).click()
  const dialog = page.getByRole('dialog')
  await dialog.getByLabel('Address or range').fill('2001:db8:5:6::7')
  await dialog.getByRole('button', { name: 'Block the whole /64 instead' }).click()
  await expect(dialog.getByLabel('Address or range')).toHaveValue('2001:db8:5:6::/64')
})

test('prefills the block dialog from a detection', async ({ page }) => {
  await openTab(page)
  await page.getByRole('radio', { name: 'Recent detections' }).click()
  await page.getByTestId('waf-detections').getByText('203.0.113.81', { exact: true }).click()
  await page.getByRole('dialog').getByRole('button', { name: 'Block this IP' }).click()
  const dialog = page.getByRole('dialog', { name: 'Block an IP' })
  await expect(dialog.getByLabel('Address or range')).toHaveValue('203.0.113.81')
  await expect(dialog.getByLabel('Reason')).toHaveValue(/401\/403/)
  await expect(dialog.getByLabel('Scope')).toContainText('Environment')
})

test('members cannot block permanently or lift an organization block', async ({ page }) => {
  await openTab(page, '&role=member')
  await expect(page.getByTestId('waf-bans').getByRole('button', { name: 'Release 2001:db8:77::/64' })).toBeDisabled()
  await page.getByRole('button', { name: 'Block IP' }).click()
  await expect(page.getByRole('dialog')).toContainText('need an organization owner')
})

test('viewers get no block actions', async ({ page }) => {
  await openTab(page, '&role=viewer')
  await expect(page.getByTestId('waf-bans')).toContainText('Manual')
  await expect(page.getByRole('button', { name: 'Block IP' })).toHaveCount(0)
})

test('lists and adds platform blocks', async ({ page }) => {
  await page.goto('/o/org_harbor/plugins?plugin=waf&mock=in')
  await page.getByRole('radio', { name: 'Blocked IPs' }).click()
  const list = page.getByTestId('waf-platform-blocks')
  await expect(list).toContainText('198.51.100.140')
  await page.getByRole('button', { name: 'Block IP' }).click()
  const dialog = page.getByRole('dialog', { name: 'Block an IP' })
  await expect(dialog).toContainText('every domain of every organization')
  await expect(dialog.getByLabel('Scope')).toHaveCount(0)
  await dialog.getByLabel('Address or range').fill('203.0.113.99')
  await dialog.getByRole('button', { name: 'Block', exact: true }).click()
  await expect(list).toContainText('203.0.113.99')
})

test('shows scan groups as a note, and the 24-hour window in words', async ({ page }) => {
  await openTab(page)
  await page.getByRole('radio', { name: 'Recent detections' }).click()
  const groups = page.getByTestId('waf-groups')
  await expect(groups).toContainText('6 probing secret files')
  await expect(groups).toContainText('nobody was blocked')
  await page.getByRole('button', { name: 'Detection settings for Production' }).click()
  const dialog = page.getByRole('dialog')
  await expect(dialog.getByLabel('Addresses that make a group')).toHaveValue('5')
  await expect(dialog.getByLabel('Third on')).toHaveValue('1440')
  await dialog.getByRole('radio', { name: 'Signals' }).click()
  await expect(dialog.getByLabel('Internal URL')).toHaveValue('12')
})

test('sets what the firewall does with internal URLs, and names its rules', async ({ page }) => {
  await page.goto(URL)
  const select = page.getByLabel('Internal URLs (SSRF)').first()
  await expect(select).toContainText('Record')
  // Blocking needs the environment in block mode.
  await selectOption(page.getByLabel('Mode', { exact: true }).first(), 'log')
  await select.click()
  await expect(page.getByRole('option', { name: 'Block', exact: true })).toHaveAttribute('data-disabled', '')
  await page.keyboard.press('Escape')
  await expect(page.getByText('Recognizing a URL does not prevent SSRF').first()).toBeVisible()
  await page.getByRole('radio', { name: /^Events/ }).click()
  await expect(page.getByRole('button', { name: /999911 ?Cloud metadata address/ }).first()).toBeVisible()
})

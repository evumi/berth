import { test, expect } from '@playwright/test'

// Custom WAF rules and presets (docs/WAF.md "Custom rules and presets"): the Rules tab of the
// project firewall page against the mock backend.
const URL = '/o/org_harbor/projects/prj_shop/settings/previews?section=waf&waf=live&mock=in'

test.beforeEach(async ({ page }) => { await page.addInitScript(() => localStorage.setItem('berth_lang', 'en')) })

test('adds a preset with parameters, then edits and deletes a rule', async ({ page }) => {
  await page.goto(URL)
  await page.getByRole('radio', { name: /^Rules/ }).click()
  await expect(page.getByText('970001')).toBeVisible()
  await expect(page.getByText('Preset updated')).toBeVisible()

  await page.getByRole('radio', { name: /^Presets/ }).click()
  await page.getByRole('option', { name: /IP denylist/ }).click()
  await page.getByRole('button', { name: 'Add rule', exact: true }).click()
  await expect(page.getByText('This is required.')).toBeVisible()
  await page.getByLabel('Addresses or ranges to block').fill('198.51.100.0/24\n2001:db8::/32')
  await page.getByRole('button', { name: 'Add rule', exact: true }).click()
  await expect(page.getByText('1 rule added')).toBeVisible()
  await expect(page.getByText('970005')).toBeVisible()
  await expect(page.getByText('Client IP is one of 198.51.100.0/24, 2001:db8::/32')).toBeVisible()

  await page.getByRole('button', { name: 'Edit IP denylist' }).click()
  await page.getByLabel('Name').fill('Office scanners')
  await page.getByLabel('Values').fill('198.51.100.0/24\nnot-an-ip')
  await page.getByRole('button', { name: 'Save rule' }).click()
  await expect(page.getByText('Not a valid address or range.')).toBeVisible()
  await page.getByLabel('Values').fill('198.51.100.0/24')
  await page.getByRole('button', { name: 'Save rule' }).click()
  await expect(page.getByText('Rule saved')).toBeVisible()
  await expect(page.getByText('Office scanners')).toBeVisible()

  await page.getByRole('button', { name: 'Delete Office scanners' }).click()
  await page.getByRole('dialog').getByRole('button', { name: 'Delete' }).click()
  await expect(page.getByText('Rule deleted')).toBeVisible()
  await expect(page.getByText('Office scanners')).toHaveCount(0)
})

test('add recommended skips what exists; the API compatibility preset flips the Protection switch', async ({ page }) => {
  await page.goto(URL)
  await page.getByRole('radio', { name: /^Rules/ }).click()
  await page.getByRole('radio', { name: /^Presets/ }).click()
  await page.getByRole('button', { name: 'Add recommended (4)' }).click()
  await page.getByRole('dialog').getByRole('button', { name: 'Add', exact: true }).click()
  await expect(page.getByText('Recommended presets added · 3 rules added')).toBeVisible()
  await expect(page.getByRole('button', { name: 'Recommended presets added' })).toBeDisabled()
  await page.getByRole('radio', { name: /^Protection/ }).click()
  await expect(page.locator('#waf-api-compat')).toHaveAttribute('aria-checked', 'true')
})

test('unavailable presets say why, and viewers cannot change rules', async ({ page }) => {
  await page.goto(URL + '&geo=failed')
  await page.getByRole('radio', { name: /^Rules/ }).click()
  await page.getByRole('radio', { name: /^Presets/ }).click()
  await page.getByRole('option', { name: /Login rate limit/ }).click()
  await expect(page.getByText('Rate limiting isn’t available yet.')).toBeVisible()
  await expect(page.getByRole('button', { name: 'Add rule', exact: true })).toBeDisabled()
  await page.getByRole('option', { name: /Block countries/ }).click()
  await expect(page.getByText(/No country database is on the ingress nodes yet/)).toBeVisible()

  await page.goto(URL + '&role=viewer')
  await page.getByRole('radio', { name: /^Rules/ }).click()
  await expect(page.getByText('970002')).toBeVisible()
  await expect(page.getByRole('button', { name: 'Add rule' })).toHaveCount(0)
  await expect(page.getByRole('button', { name: /^Edit / })).toHaveCount(0)
  await expect(page.getByRole('switch', { name: /Enable WordPress probes/ })).toBeDisabled()
})

test('an event links to the rule that matched', async ({ page }) => {
  await page.goto(URL)
  await page.getByRole('radio', { name: /^Events/ }).click()
  await page.getByRole('button', { name: /970001/ }).click()
  await expect(page.getByRole('radio', { name: /^Rules/ })).toBeChecked()
  await expect(page.locator('#waf-rule-970001')).toBeInViewport()
})

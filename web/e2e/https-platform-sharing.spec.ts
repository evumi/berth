import { test, expect, type Page } from '@playwright/test'

// Platform settings → Providers: sharing a provider with organizations (PUT shared_org_ids,
// picked from GET /platform/orgs as a checklist rather than typed as free-text org ids) and the
// automatic *.db.<base> database certificate switch (DNS-PROVIDERS-AND-DB-TLS.md §3.2, §4.2).
const platformProviders = '/o/org_harbor/settings/platform?mock=in&section=providers'

// Mock fixtures (src/mock/fixtures.ts): org_harbor "港湾科技" (slug harbor), org_side "Side
// Projects" (slug side).
function orgRow(page: Page, name: string) {
  return page.getByTestId('shared-org-picker').getByRole('listitem').filter({ hasText: name })
}

test('sharing a provider with organizations: saved, round-trips on edit, unchecking revokes', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto(platformProviders)
  await page.getByRole('button', { name: 'Add provider' }).click()
  await page.locator('#dns-name').fill('Shared Cloudflare')
  await page.locator('#dns-token').fill('shared-token')
  await orgRow(page, '港湾科技').locator('input[type="checkbox"]').check()
  await orgRow(page, 'Side Projects').locator('input[type="checkbox"]').check()
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  const row = page.getByTestId('https-providers').getByRole('listitem').filter({ hasText: 'Shared Cloudflare' })
  await expect(row).toContainText('港湾科技')
  await expect(row).toContainText('Side Projects')

  // Reopening the edit dialog shows the saved shares as checked (not asking the admin to
  // retype organization ids).
  await row.getByRole('button', { name: 'Edit' }).click()
  await expect(orgRow(page, '港湾科技').locator('input[type="checkbox"]')).toBeChecked()
  await expect(orgRow(page, 'Side Projects').locator('input[type="checkbox"]')).toBeChecked()

  // Unchecking one organization and saving revokes only that share.
  await orgRow(page, 'Side Projects').locator('input[type="checkbox"]').uncheck()
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  await expect(row).toContainText('港湾科技')
  await expect(row).not.toContainText('Side Projects')

  // Unchecking every organization leaves the provider itself in place, unshared.
  await row.getByRole('button', { name: 'Edit' }).click()
  await expect(orgRow(page, '港湾科技').locator('input[type="checkbox"]')).toBeChecked()
  await orgRow(page, '港湾科技').locator('input[type="checkbox"]').uncheck()
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  await expect(row).toContainText('Not shared with any organization')
})

test('a platform provider shared with org_harbor is immediately usable there, without a reload', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto(platformProviders)
  await page.getByRole('button', { name: 'Add provider' }).click()
  await page.locator('#dns-name').fill('Immediate Share')
  await page.locator('#dns-token').fill('immediate-token')
  await orgRow(page, '港湾科技').locator('input[type="checkbox"]').check()
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  await expect(page.getByTestId('https-providers')).toContainText('Immediate Share')
  // The query cache is shared across routes mounted in this app shell; no navigation needed.
  const seen = await page.evaluate(async () => {
    const path = '/src/lib/api.ts'
    const { api } = await import(/* @vite-ignore */ path)
    const org = await api.orgHTTPS('org_harbor')
    return org.providers.some((p: { name: string; source?: string; shared?: boolean }) => p.name === 'Immediate Share' && p.source === 'platform' && p.shared === true)
  })
  expect(seen).toBe(true)
})

for (const [status, label] of [['issued', 'Issued'], ['off', 'Off']] as const) {
  test(`database certificate switch shows "${label}" and the *.db.<base> explanation`, async ({ page }) => {
    await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
    const suffix = status === 'off' ? '' : `&dbcert=${status}`
    await page.goto(platformProviders + suffix)
    const card = page.getByTestId('https-db-certificate')
    await expect(card).toContainText('*.db.preview.berth.example.com')
    await expect(card.getByText(label, { exact: true })).toBeVisible()
    const toggle = card.getByRole('switch')
    await expect(toggle).toHaveAttribute('aria-checked', status === 'off' ? 'false' : 'true')
  })
}

test('toggling the database certificate switch updates its status live', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto(platformProviders)
  const card = page.getByTestId('https-db-certificate')
  const toggle = card.getByRole('switch')
  await expect(toggle).toHaveAttribute('aria-checked', 'false')
  await toggle.click()
  await expect(card.getByText('Issued', { exact: true })).toBeVisible()
  await toggle.click()
  await expect(card.getByText('Off', { exact: true })).toBeVisible()
})

test('project owner without platform admin cannot see providers or the database certificate switch', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto(platformProviders + '&admin=0')
  await expect(page.getByRole('button', { name: 'Add provider' })).toHaveCount(0)
  await expect(page.getByTestId('https-db-certificate')).toHaveCount(0)
})

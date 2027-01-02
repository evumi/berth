import { test, expect } from '@playwright/test'
import { selectOption } from './select'

// API routes, event sources and inspection time (docs/WAF.md) against the mock backend.
const URL = '/o/org_harbor/projects/prj_shop/settings/previews?section=waf&mock=in'

test.beforeEach(async ({ page }) => { await page.addInitScript(() => localStorage.setItem('berth_lang', 'en')) })

test('makes a route from the log, tries it, saves and switches it off', async ({ page }) => {
  await page.goto(URL)
  await page.getByRole('radio', { name: /^API routes/ }).click()
  await expect(page.getByTestId('waf-api-routes').getByText('/api/orders')).toBeVisible()
  await page.getByRole('radio', { name: /^Seen in the log/ }).click()
  const dav = page.getByTestId('waf-observed').getByRole('listitem').filter({ hasText: 'PROPFIND' })
  await expect(dav).toBeVisible()
  await expect(dav.getByRole('button', { name: 'Make a route' })).toHaveCount(0)
  await page.getByTestId('waf-observed').getByRole('listitem').filter({ hasText: '/api/track' }).getByRole('button', { name: 'Make a route' }).click()

  const dialog = page.getByRole('dialog')
  await expect(dialog.getByLabel('Path', { exact: true })).toHaveValue('/api/track')
  await expect(dialog.getByRole('switch', { name: 'Inspect the body as JSON' })).toBeChecked()
  await dialog.getByRole('button', { name: 'Check', exact: true }).click()
  await expect(dialog.getByTestId('waf-route-preview')).toContainText('Allowed by this route. The body is inspected as JSON.')
  await dialog.getByLabel('Content type', { exact: true }).fill('application/x-ndjson')
  await dialog.getByRole('button', { name: 'Check', exact: true }).click()
  await expect(dialog.getByTestId('waf-route-preview')).toContainText('The content type is not allowed.')
  await dialog.getByRole('button', { name: 'Save' }).click()
  await expect(page.getByText('Route saved').first()).toBeVisible()
  await expect(page.getByTestId('waf-observed').getByRole('listitem').filter({ hasText: '/api/track' })).toContainText('Already allowed')

  await page.getByRole('radio', { name: /^Routes/ }).click()
  const on = page.getByRole('switch', { name: 'Enable /api/track' })
  await expect(on).toBeChecked()
  await on.click()
  await expect(on).not.toBeChecked()

  await page.getByRole('button', { name: 'Delete /api/track' }).click()
  await page.getByRole('dialog').getByRole('button', { name: 'Delete' }).click()
  await expect(page.getByRole('switch', { name: 'Enable /api/track' })).toHaveCount(0)
})

test('events say what kind of hit they were and whose address it is', async ({ page }) => {
  await page.goto(URL)
  await page.getByRole('radio', { name: /^Events/ }).click()
  await expect(page.getByText('Protocol mismatch, not an attack').first()).toBeVisible()
  await expect(page.getByText('Cloudflare Workers shared exit, not a visitor')).toBeVisible()
  await expect(page.getByText('The proxy itself, not a visitor')).toBeVisible()
  await expect(page.getByText('1 event · 30 requests')).toBeVisible()
  await page.getByRole('listitem').filter({ hasText: 'req_3b7d0e44' }).getByRole('button', { name: 'Details' }).click()
  const dialog = page.getByRole('dialog')
  await expect(dialog).toContainText('Verified by your gateway')
  await expect(dialog).toContainText('4bf92f3577b34da6a3ce929d0e0e4736')
  await expect(dialog.getByRole('button', { name: 'Copy Trace ID' })).toBeVisible()
})

test('shows inspection time with its reasons, and an empty hour', async ({ page }) => {
  await page.goto(URL)
  await page.getByRole('button', { name: /More/ }).click()
  await page.getByRole('menuitemradio', { name: 'Inspection time' }).click()
  await expect(page.getByTestId('waf-health-silent')).toContainText('too old')
  await page.getByTestId('waf-health').getByRole('button', { name: 'web · production' }).click()
  const dialog = page.getByRole('dialog')
  await expect(dialog).toContainText('Timed out while rules ran')
  await expect(dialog).toContainText('Client left first (not a timeout)')
  await expect(dialog).toContainText('> 64 KiB')

  await page.goto(URL + '&waf-health=empty')
  await page.getByRole('button', { name: /More/ }).click()
  await page.getByRole('menuitemradio', { name: 'Inspection time' }).click()
  await expect(page.getByText('No requests were inspected in this time.')).toBeVisible()
})

test('creates a gateway key shown once', async ({ page }) => {
  await page.goto(URL)
  await page.getByRole('button', { name: /More/ }).click()
  await page.getByRole('menuitemradio', { name: 'Gateway keys' }).click()
  // Deleted previews are not offered.
  await page.getByRole('combobox', { name: 'Environment' }).click()
  await expect(page.getByRole('option', { name: 'production' })).toBeVisible()
  await expect(page.getByRole('option', { name: 'pr-31' })).toHaveCount(0)
  await page.keyboard.press('Escape')
  await page.getByRole('button', { name: 'New key' }).click()
  await expect(page.getByText('Shown only once.')).toBeVisible()
  await selectOption(page.getByRole('combobox', { name: 'Service' }), { label: 'api' })
  await page.getByRole('button', { name: 'New key' }).click()
  await expect(page.getByText('Shown only once.')).toHaveCount(2)
  await page.getByRole('button', { name: /^Delete key wgk_/ }).first().click()
  await page.getByRole('dialog').getByRole('button', { name: 'Delete key' }).click()
  await expect(page.getByText('Shown only once.')).toHaveCount(1)
  await expect(page.getByRole('button', { name: /^Delete key wgk_/ })).toHaveCount(1)
  await page.getByRole('button', { name: /^Delete key wgk_/ }).click()
  await page.getByRole('dialog').getByRole('button', { name: 'Delete key' }).click()
  await expect(page.getByText('No gateway keys yet.')).toBeVisible()
})

test('keeps app event keys on screen across the groups of the dialog', async ({ page }) => {
  await page.goto(URL)
  await page.getByRole('radio', { name: 'Attack detection' }).click()
  await page.getByRole('button', { name: 'Detection settings for Production' }).click()
  const dialog = page.getByRole('dialog')
  await dialog.getByRole('radio', { name: 'App events' }).click()
  await dialog.getByRole('button', { name: 'New key' }).click()
  await expect(dialog.locator('code')).toHaveCount(1)
  await dialog.getByRole('radio', { name: 'Signals' }).click()
  await dialog.getByRole('radio', { name: 'App events' }).click()
  await dialog.getByRole('button', { name: 'New key' }).click()
  await expect(dialog.locator('code')).toHaveCount(2)
})

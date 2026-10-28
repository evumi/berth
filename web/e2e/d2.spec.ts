import { test, expect } from '@playwright/test'
import { zh } from '../src/i18n/zh'

// The project D2 page against the mock backend: off until turned on, then the console.

const ORG = '/o/org_harbor'
const D2 = `${ORG}/projects/prj_shop/d2`

test.use({ viewport: { width: 1440, height: 900 } })

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => {
    localStorage.setItem('berth_theme', 'light')
    localStorage.setItem('berth_lang', 'zh')
  })
})

test('D2 is off until turned on, then shows the console', async ({ page }) => {
  await page.goto(D2)
  const empty = page.getByTestId('capability-empty')
  await expect(empty).toBeVisible({ timeout: 15_000 })
  await empty.getByRole('button', { name: zh.capPage.d2.enable }).click()
  await expect(page.getByTestId('d2-status')).toHaveText(zh.d2.status.ready, { timeout: 15_000 })
})

const enable = async (page: import('@playwright/test').Page, url = D2) => {
  await page.goto(url)
  await page.getByTestId('capability-empty').getByRole('button', { name: zh.capPage.d2.enable }).click()
  await expect(page.getByTestId('d2-status')).toHaveText(zh.d2.status.ready, { timeout: 15_000 })
}

test('binds and unbinds a service, never a database', async ({ page }) => {
  await enable(page)
  await page.getByTestId('d2-overview').getByRole('button', { name: zh.d2.services.add }).click()
  const dialog = page.getByRole('dialog')
  const select = dialog.getByRole('combobox', { name: zh.d2.services.select })
  await expect(select).toBeVisible()
  await select.click()
  const listbox = page.getByRole('listbox')
  await expect(listbox.getByRole('option', { name: 'web', exact: true })).toBeVisible()
  const options = await listbox.getByRole('option').allTextContents()
  expect(options.some((o) => /postgres|mysql|redis/i.test(o))).toBe(false)
  await listbox.getByRole('option', { name: 'web', exact: true }).click()
  await dialog.getByRole('button', { name: zh.d2.services.confirm, exact: true }).click()
  const bindings = page.getByTestId('d2-bindings')
  await expect(bindings).toContainText('web')
  await expect(page.getByTestId('d2-env-keys')).toContainText('LIBSQL_URL')
  await expect(page.getByTestId('d2-env-keys')).toContainText('LIBSQL_AUTH_TOKEN')

  await bindings.getByRole('button', { name: zh.d2.services.remove }).first().click()
  await page.getByRole('dialog').getByRole('button', { name: zh.d2.services.remove, exact: true }).click()
  await expect(bindings).toHaveCount(0)
})

test('query and docs tabs', async ({ page }) => {
  await enable(page)
  await page.getByRole('tab', { name: zh.d2.views.query }).click()
  await expect(page).toHaveURL(/view=query/)
  await expect(page.getByText('posts', { exact: true }).first()).toBeVisible()
  await page.getByRole('tab', { name: zh.capabilityViews.documentation }).click()
  const docs = page.getByTestId('d2-docs')
  await expect(page.getByTestId('d2-snippet')).toContainText("@evumi/berth/documents/libsql")
  await docs.getByRole('radio', { name: 'Python' }).click()
  await expect(page.getByTestId('d2-install')).toContainText('pip install libsql')
  await expect(page.getByTestId('d2-snippet')).toContainText('libsql.connect')
  await docs.getByRole('radio', { name: 'Go' }).click()
  await expect(page.getByTestId('d2-snippet')).toContainText('libsql-client-go')
})

test('turning D2 off from the ⋯ menu asks first', async ({ page }) => {
  await enable(page)
  await page.getByRole('button', { name: zh.d2.moreActions }).click()
  await page.getByRole('menuitem', { name: zh.d2.disable }).click()
  const confirm = page.getByRole('dialog')
  await expect(confirm).toContainText(zh.d2.disableBody)
  await confirm.getByRole('button', { name: zh.d2.disable, exact: true }).click()
  await expect(page.getByTestId('capability-empty')).toBeVisible({ timeout: 15_000 })
})

test('viewers see D2 read-only', async ({ page }) => {
  await page.goto(`${D2}?role=viewer`)
  await expect(page.getByTestId('capability-empty')).toBeVisible({ timeout: 15_000 })
  await expect(page.getByTestId('capability-empty').getByRole('button', { name: zh.capPage.d2.enable })).toHaveCount(0)
})

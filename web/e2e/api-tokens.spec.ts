import { selectOption } from './select'
import { test, expect, type Page } from '@playwright/test'
import { zh } from '../src/i18n/zh'

// Project API tokens (Cloudflare Queues REST compatibility) and the Queues page's Cloudflare
// snippet, against the mock backend. No screenshots.

const ORG = '/o/org_harbor'
const SETTINGS = `${ORG}/projects/prj_shop/settings/api-tokens`
const T = zh.apiTokens

test.use({ viewport: { width: 1440, height: 900 } })

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => {
    localStorage.setItem('berth_theme', 'light')
    localStorage.setItem('berth_lang', 'zh')
  })
})

type MockReq = { method: string; path: string; body: any }
async function lastRequest(page: Page, method: string, path: RegExp): Promise<MockReq> {
  let found: MockReq | undefined
  await expect
    .poll(async () => {
      const reqs = await page.evaluate(() => (window as unknown as { __berthMock: { requests: MockReq[] } }).__berthMock.requests)
      found = reqs.filter((r) => r.method === method && path.test(r.path)).at(-1)
      return !!found
    })
    .toBe(true)
  return found!
}

const rows = (page: Page) => page.getByTestId('api-tokens').locator('tbody tr')
const row = (page: Page, name: string) => rows(page).filter({ hasText: name })

test('create a token: the secret is shown once, then listed by prefix and revoked', async ({ page, context }) => {
  await context.grantPermissions(['clipboard-read', 'clipboard-write'])
  await page.goto(SETTINGS)
  // Deep links open the settings disclosure from the active URL; wait for it before
  // looking for a child link (slow CI runners otherwise race the 180 ms expansion).
  await expect(page.locator('aside.app-sidebar').getByRole('button', { name: zh.nav.settings, exact: true }))
    .toHaveAttribute('aria-expanded', 'true', { timeout: 15_000 })
  await expect(page.getByRole('link', { name: zh.projectSettings.nav.apiTokens }))
    .toHaveAttribute('aria-current', 'page', { timeout: 15_000 })
  await expect(row(page, 'billing-worker')).toContainText(T.permShort['queues:consume'])
  await expect(row(page, 'billing-worker')).toContainText('bat_k3f9q2mz')
  await expect(row(page, 'import-script')).toContainText(T.state.expired)

  await page.getByRole('button', { name: T.create }).first().click()
  const dlg = page.getByRole('dialog')
  // Client-side checks first.
  await dlg.getByRole('button', { name: T.create }).click()
  await expect(dlg.getByRole('alert')).toHaveText(T.nameError)
  await dlg.getByLabel(T.name).fill('ci-producer')
  await dlg.getByLabel(T.perm['queues:send']).uncheck()
  await dlg.getByRole('button', { name: T.create }).click()
  await expect(dlg.getByRole('alert')).toHaveText(T.permissionsError)
  await dlg.getByLabel(T.perm['queues:send']).check()
  await dlg.getByLabel(T.perm['queues:consume']).check()
  await selectOption(dlg.getByLabel(T.expiry), '30')
  await dlg.getByRole('button', { name: T.create }).click()

  const req = await lastRequest(page, 'POST', /\/projects\/prj_shop\/api-tokens$/)
  expect(req.body).toEqual({ name: 'ci-producer', environment_id: 'env_shop_prod', permissions: ['queues:send', 'queues:consume'], expires_in_days: 30 })
  const secret = dlg.getByTestId('api-token-secret').getByRole('textbox')
  await expect(secret).toHaveValue(/^bat_[a-z2-7]{40}$/)
  const value = await secret.inputValue()
  await dlg.getByTestId('api-token-secret').getByRole('button', { name: zh.common.copy }).click()
  await expect.poll(() => page.evaluate(() => navigator.clipboard.readText())).toBe(value)
  await dlg.getByRole('button', { name: T.done }).click()
  await expect(dlg).toBeHidden()

  // Listed by its prefix; the full secret is nowhere on the page any more.
  await expect(row(page, 'ci-producer')).toContainText(value.slice(0, 12))
  await expect(row(page, 'ci-producer')).toContainText(T.neverUsed)
  await expect(page.getByText(value)).toHaveCount(0)

  await row(page, 'ci-producer').getByRole('button', { name: `${T.revoke} ci-producer` }).click()
  await page.getByRole('dialog').getByRole('button', { name: T.revoke, exact: true }).click()
  await lastRequest(page, 'DELETE', /\/api-tokens\/tok_/)
  await expect(row(page, 'ci-producer')).toHaveCount(0)
})

test('viewers see the tokens read-only', async ({ page }) => {
  await page.goto(`${SETTINGS}?role=viewer`)
  await expect(row(page, 'billing-worker')).toBeVisible()
  await expect(page.getByRole('button', { name: T.create })).toHaveCount(0)
  await expect(page.getByRole('button', { name: new RegExp(T.revoke) })).toHaveCount(0)
})

test('the Queues page shows the Cloudflare SDK / REST snippet with the project id', async ({ page }) => {
  await page.goto(`${ORG}/projects/prj_shop/queues`)
  await page.getByRole('tab', { name: zh.capabilityViews.documentation, exact: true }).click()
  const card = page.getByTestId('queue-cf-usage')
  await expect(card).toContainText(zh.queues.cf.title)
  await expect(page.getByTestId('queue-cf-account')).toHaveText('prj_shop')
  const snippet = page.getByTestId('queue-cf-snippet')
  await expect(snippet).toContainText("from 'cloudflare'")
  await expect(snippet).toContainText("const account_id = 'prj_shop'")
  await expect(snippet).toContainText("const QUEUE = 'emails'")
  await expect(snippet).toContainText('/client/v4')
  await card.getByRole('radio', { name: 'curl' }).click()
  await expect(snippet).toContainText('/client/v4/accounts/prj_shop/queues/emails')
  await card.getByRole('link', { name: zh.queues.cf.tokens }).click()
  await expect(page).toHaveURL(/\/settings\/api-tokens$/)
})

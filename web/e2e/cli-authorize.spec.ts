import { expect, test, type Page } from '@playwright/test'

const consent = '/cli/authorize?request=req_browser'
const tab = (page: Page, name: string) => page.getByRole('tab', { name: new RegExp(`^${name}`) })
const extra = (page: Page, name: string) => page.getByTestId('cli-quick-extras').locator('label').filter({ has: page.getByText(name, { exact: true }) }).getByRole('checkbox')
const customize = (page: Page) => page.getByRole('button', { name: 'Customize access' }).click()
const scope = (page: Page, name: string) => page.getByRole('tabpanel').locator('label').filter({ has: page.getByText(name, { exact: true }) }).getByRole('checkbox')

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => { localStorage.setItem('berth_lang', 'en'); localStorage.setItem('berth_theme', 'light') })
})

test('compact consent keeps selections across accessible tabs and exposes all selected high-risk requirements', async ({ page }) => {
  await page.setViewportSize({ width: 1280, height: 900 })
  await page.goto(consent)
  await expect(page.getByRole('heading', { name: 'Authorize Berth CLI' })).toBeVisible()
  await customize(page)
  await expect(tab(page, 'Organizations')).toHaveAttribute('aria-selected', 'true')
  await expect(page.getByRole('button', { name: 'Authorize', exact: true })).toBeInViewport()
  await page.screenshot({ path: 'screenshots/cli-authorize-desktop.png', fullPage: true })
  await tab(page, 'Organizations').focus()
  await page.keyboard.press('ArrowRight')
  await expect(tab(page, 'Permissions')).toHaveAttribute('aria-selected', 'true')
  await expect.poll(() => tab(page, 'Permissions').evaluate((el) => getComputedStyle(el).boxShadow)).not.toBe('none')
  await tab(page, 'High-risk').click()
  await expect(tab(page, 'High-risk')).toHaveCSS('outline-style', 'none')
  await expect.poll(() => tab(page, 'High-risk').evaluate((el) => getComputedStyle(el).boxShadow)).not.toContain('inset')
  await tab(page, 'Permissions').click()
  const group = page.getByRole('tabpanel').locator('details').filter({ has: page.locator('summary').filter({ hasText: 'Projects & services' }) })
  await expect(group).not.toHaveAttribute('open', '')
  await group.locator('summary').click()
  await scope(page, 'Change projects').uncheck()
  await tab(page, 'High-risk').click()
  await scope(page, 'Container terminal').check()
  const review = page.getByRole('complementary', { name: 'Review access' })
  await expect(review.getByText('Container terminal', { exact: true })).toBeVisible()
  await expect(review.getByLabel('Confirm password')).toBeVisible()
  await expect(review.getByRole('button', { name: 'Authorize with 1 high-risk' })).toBeDisabled()
  await tab(page, 'Organizations').click()
  await expect(review.getByLabel('Confirm password')).toBeVisible()
  await review.getByLabel('Confirm password').fill('password')
  await expect(review.getByRole('button', { name: 'Authorize with 1 high-risk' })).toBeEnabled()
  await tab(page, 'Permissions').click()
  await group.locator('summary').click()
  await expect(scope(page, 'Change projects')).not.toBeChecked()
  await expect(review.getByText('Container terminal', { exact: true })).toBeVisible()
})

test('requested nondefault permissions are named, left out, and granted only when checked', async ({ page }) => {
  await page.goto('/cli/authorize')
  await expect(page.getByLabel('Device code')).toBeVisible()
  // Change only this test's request response; the real scope catalog and selection logic stay intact.
  await page.evaluate(async () => {
    const path = '/src/lib/api.ts'
    const { api } = await import(path)
    const lookup = api.cliDevice
    api.cliDevice = async (code: string) => {
      const view = await lookup(code)
      return { ...view, request: { ...view.request, scopes: ['account:read', 'org:admin', 'projects:delete', 'terminal'] } }
    }
  })
  await page.getByLabel('Device code').fill('BCDF-GHJK')
  await page.getByRole('button', { name: 'Continue', exact: true }).click()
  await page.getByRole('button', { name: 'Codes match, continue' }).click()
  // The one-click review offers the extras as named, unchecked boxes; the high-risk one needs Customize.
  const quick = page.getByTestId('cli-quick-review')
  const extras = page.getByTestId('cli-quick-extras')
  await expect(extras.getByRole('checkbox')).toHaveCount(2)
  for (const name of ['Manage organizations', 'Delete projects']) await expect(extra(page, name)).not.toBeChecked()
  await expect(quick.getByText(/also asked for Container terminal/)).toBeVisible()
  await customize(page)
  await expect(tab(page, 'Organizations')).toHaveAttribute('aria-selected', 'true')
  const review = page.getByRole('complementary', { name: 'Review access' })
  const checked = page.getByTestId('cli-extra-checked'), unchecked = page.getByTestId('cli-extra-unchecked')
  await expect(checked).toHaveCount(0)
  await expect(unchecked).toContainText('Manage organizations')
  await expect(unchecked).toContainText('Delete projects')
  await tab(page, 'Permissions').click()
  await page.getByRole('tabpanel').locator('summary').filter({ hasText: 'Projects & services' }).click()
  await expect(scope(page, 'Delete projects')).not.toBeChecked()
  await scope(page, 'Delete projects').check()
  await page.getByRole('tabpanel').locator('summary').filter({ hasText: 'Account & organizations' }).click()
  await expect(scope(page, 'Manage organizations')).not.toBeChecked()
  await scope(page, 'Manage organizations').check()
  await expect(review.getByText('Additional CLI permissions selected', { exact: true })).toBeVisible()
  await expect(checked.getByText('Manage organizations', { exact: true })).toBeVisible()
  await expect(checked.getByText('Delete projects', { exact: true })).toBeVisible()
  await expect(unchecked).toHaveCount(0)
  await expect(review.getByText('Container terminal', { exact: true })).toHaveCount(0)
  await scope(page, 'Delete projects').uncheck()
  await expect(checked.getByText('Delete projects', { exact: true })).toHaveCount(0)
  await expect(unchecked).toContainText('Delete projects')
  await scope(page, 'Manage organizations').uncheck()
  await expect(checked).toHaveCount(0)
  expect(await page.evaluate(() => (window as any).__berthMock.requests.filter((r: { method: string }) => r.method === 'POST'))).toHaveLength(0)
})

test('device approval keeps password validation and expired requests retain recovery', async ({ page }) => {
  await page.goto('/cli/authorize?code=BCDF-GHJK')
  await expect(page.getByRole('heading', { name: 'Check the code in your terminal' })).toBeVisible()
  await page.getByRole('button', { name: 'Codes match, continue' }).click()
  await customize(page)
  await tab(page, 'High-risk').click()
  await scope(page, 'Container terminal').check()
  await page.getByLabel('Confirm password').fill('wrong-password')
  await page.getByRole('button', { name: 'Authorize with 1 high-risk' }).click()
  await expect(page.getByText('Wrong password.', { exact: true })).toBeVisible()
  await page.getByLabel('Confirm password').fill('password')
  await page.getByRole('button', { name: 'Authorize with 1 high-risk' }).click()
  await expect(page.getByRole('heading', { name: 'Berth CLI authorized' })).toBeVisible()
  await page.goto('/cli/authorize?request=missing_request')
  await expect(page.getByRole('heading', { name: 'Request expired' })).toBeVisible()
  await expect(page.locator('pre')).toContainText('berth auth login')
})

test('login returns to the original browser request and mobile tabs do not overflow', async ({ page }) => {
  await page.setViewportSize({ width: 375, height: 812 })
  await page.addInitScript(() => { if (!sessionStorage.getItem('berth_mock')) sessionStorage.setItem('berth_mock', 'loggedout') })
  await page.goto(consent)
  await expect(page).toHaveURL(/\/login\?next=/)
  expect(new URL(page.url()).searchParams.get('next')).toBe(consent)
  await page.locator('#email').fill('lin@example.com')
  await page.locator('#password').fill('password')
  await page.getByRole('button', { name: 'Sign in', exact: true }).click()
  await expect(page).toHaveURL(/\/cli\/authorize\?request=req_browser$/)
  await expect(page.getByRole('heading', { name: 'Authorize Berth CLI' })).toBeVisible()
  // The quick review scrolls on a phone (origin, extras, notes); its Authorize must be reachable.
  await page.getByRole('button', { name: 'Authorize', exact: true }).scrollIntoViewIfNeeded()
  await expect(page.getByRole('button', { name: 'Authorize', exact: true })).toBeInViewport()
  await page.screenshot({ path: 'screenshots/cli-authorize-quick-mobile.png', fullPage: true })
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true)
  await customize(page)
  for (const name of ['Organizations', 'Permissions', 'High-risk', 'Organizations']) {
    await tab(page, name).click()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true)
  }
  await expect(page.getByRole('button', { name: 'Authorize', exact: true })).toBeInViewport()
  await page.screenshot({ path: 'screenshots/cli-authorize-mobile.png', fullPage: true })
})

test('the Berth CLI in the browser authorizes with one click in every org, with no approver to pick', async ({ page }) => {
  await page.goto(consent)
  const review = page.getByTestId('cli-quick-review')
  await expect(review.getByRole('heading', { name: 'Authorize Berth CLI' })).toBeVisible()
  await expect(page.getByRole('tab')).toHaveCount(0)
  // The only checkbox is the requested extra, and it starts unchecked.
  await expect(page.getByRole('checkbox')).toHaveCount(1)
  await expect(extra(page, 'Manage API tokens')).not.toBeChecked()
  await expect(review.getByText(/Only you approve this; no one else needs to\./)).toBeVisible()
  for (const org of ['港湾科技', 'Side Projects']) await expect(review.getByRole('listitem').filter({ hasText: org })).toContainText('Owner')
  // req_browser also asks for the terminal: left out, and the page says how to add it.
  await expect(review.getByText(/also asked for Container terminal/)).toBeVisible()
  await expect(review.getByText(/No high-risk permissions/)).toBeVisible()
  await expect(page.getByTestId('cli-quick-origin')).toContainText('203.0.113.24')
  await page.screenshot({ path: 'screenshots/cli-authorize-quick.png', fullPage: true })
  // Approving navigates back to the CLI (a full page load here), so keep the body in sessionStorage.
  await page.evaluate(async () => {
    const path = '/src/lib/api.ts'
    const { api } = await import(path)
    const approve = api.approveCli
    api.approveCli = (id: string, body: unknown) => {
      sessionStorage.setItem('approved_body', JSON.stringify(body))
      return approve(id, body)
    }
  })
  await review.getByRole('button', { name: 'Authorize', exact: true }).click()
  await expect(page).toHaveURL(/\/o\/org_harbor\/account/)
  const body = JSON.parse((await page.evaluate(() => sessionStorage.getItem('approved_body'))) ?? 'null')
  expect(body.orgs).toEqual(['org_harbor', 'org_side'])
  expect(body.scopes).not.toContain('api_tokens:write')
  expect(body.scopes).toContain('deploy')
  expect(body.scopes).not.toContain('terminal')
  expect(body).not.toHaveProperty('password')
  expect(body).not.toHaveProperty('high_risk_ttl')
})

test('device sign-in confirms the code, then one click for one org; third-party apps still open the full editor', async ({ page }) => {
  await page.goto('/cli/authorize?code=BCDF-GHJK')
  await page.getByRole('button', { name: 'Codes match, continue' }).click()
  const quick = page.getByTestId('cli-quick-review')
  // A device code may have been phished: one org by default, and the origin is shown.
  await expect(quick.getByRole('listitem')).toHaveCount(1)
  await expect(quick.getByText(/1 other organization you belong to is not included/)).toBeVisible()
  await expect(page.getByTestId('cli-quick-origin')).toContainText('203.0.113.24')
  await expect(page.getByTestId('cli-quick-origin')).toContainText('berth/0.4.0')
  await quick.getByRole('button', { name: 'Authorize', exact: true }).click()
  await expect(page.getByRole('heading', { name: 'Berth CLI authorized' })).toBeVisible()
  await page.goto('/cli/authorize?request=req_mcp')
  await expect(page.getByTestId('cli-quick-review')).toHaveCount(0)
  await expect(tab(page, 'Organizations')).toHaveAttribute('aria-selected', 'true')
})

test('a requested extra is granted from the one-click review only after it is ticked', async ({ page }) => {
  await page.goto('/cli/authorize')
  await page.evaluate(async () => {
    const path = '/src/lib/api.ts'
    const { api } = await import(path)
    const lookup = api.cliDevice
    api.cliDevice = async (code: string) => {
      const view = await lookup(code)
      return { ...view, request: { ...view.request, scopes: ['account:read', 'org:admin', 'projects:delete'] } }
    }
    const approve = api.approveCli
    api.approveCli = (id: string, body: unknown) => {
      sessionStorage.setItem('approved_body', JSON.stringify(body))
      return approve(id, body)
    }
  })
  await page.getByLabel('Device code').fill('BCDF-GHJK')
  await page.getByRole('button', { name: 'Continue', exact: true }).click()
  await page.getByRole('button', { name: 'Codes match, continue' }).click()
  await expect(extra(page, 'Manage organizations')).not.toBeChecked()
  await expect(extra(page, 'Delete projects')).not.toBeChecked()
  await extra(page, 'Manage organizations').check()
  await page.getByTestId('cli-quick-review').getByRole('button', { name: 'Authorize', exact: true }).click()
  await expect(page.getByRole('heading', { name: 'Berth CLI authorized' })).toBeVisible()
  const body = JSON.parse((await page.evaluate(() => sessionStorage.getItem('approved_body'))) ?? 'null')
  expect(body.scopes).toContain('org:admin')
  expect(body.scopes).not.toContain('projects:delete')
  expect(body.scopes).toContain('deploy')
  expect(body.orgs).toEqual(['org_harbor'])
})

// Requests and grants for one test; installed before the request loads by navigating in-app.
async function relogin(page: Page, target: string) {
  await page.goto('/cli/authorize')
  await page.evaluate(async () => {
    const path = '/src/lib/api.ts'
    const { api } = await import(path)
    const scopes = ['account:read', 'org:admin', 'api_tokens:write', 'terminal']
    const withScopes = (get: (x: string) => Promise<any>) => async (x: string) => {
      const view = await get(x)
      return { ...view, request: { ...view.request, scopes } }
    }
    api.cliDevice = withScopes(api.cliDevice)
    api.cliRequest = withScopes(api.cliRequest)
    const grants = api.cliGrants
    api.cliGrants = async () => {
      const list = await grants()
      const base = { ...list.items[0], device_name: 'lin-mbp', high_risk_expires_at: new Date(Date.now() + 86_400_000).toISOString() }
      return { ...list, items: [...list.items,
        { ...base, id: 'grt_mbp_old', scopes: ['account:read', 'api_tokens:write'], created_at: new Date(Date.now() - 86_400_000 * 9).toISOString() },
        { ...base, id: 'grt_mbp', scopes: ['account:read', 'org:admin', 'terminal'], created_at: new Date(Date.now() - 86_400_000).toISOString() }] }
    }
  })
  await page.evaluate((url) => { history.pushState({}, '', url); dispatchEvent(new PopStateEvent('popstate')) }, target)
}

test('a browser re-login names what this device has now apart from new requests, all unticked', async ({ page }) => {
  await relogin(page, '/cli/authorize?request=req_browser')
  const held = page.getByTestId('cli-quick-held'), fresh = page.getByTestId('cli-quick-extras')
  await expect(held.getByRole('heading', { name: 'You have these now' })).toBeVisible()
  // Only the newest matching grant counts: api_tokens:write from the older one stays a new request.
  await expect(held.getByRole('checkbox')).toHaveCount(1)
  await expect(held.locator('label').filter({ hasText: 'Manage organizations' }).getByRole('checkbox')).not.toBeChecked()
  await expect(fresh.getByRole('checkbox')).toHaveCount(1)
  await expect(fresh.locator('label').filter({ hasText: 'Manage API tokens' }).getByRole('checkbox')).not.toBeChecked()
  await expect(page.getByText(/also asked for Container terminal \(you have this now\)/)).toBeVisible()
})

test('a device-code re-login never marks anything as held', async ({ page }) => {
  await relogin(page, '/cli/authorize?code=BCDF-GHJK')
  await page.getByRole('button', { name: 'Codes match, continue' }).click()
  await expect(page.getByTestId('cli-quick-extras').getByRole('checkbox')).toHaveCount(2)
  await expect(page.getByTestId('cli-quick-held')).toHaveCount(0)
  await expect(page.getByText(/you have this now/)).toHaveCount(0)
})

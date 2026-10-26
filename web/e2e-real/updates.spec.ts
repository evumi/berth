import { test, expect } from '@playwright/test'

// The devserver has no update service: GET /updates is not served (503 or 404). The UI must
// stay calm: no banner, the Updates page explains, and nothing polls in a loop.
const OWNER = { name: 'Ada Admin', email: 'ada@example.com', password: 'ada-password-123', org: 'Acme Labs' }

test('updates: a panel without the update service', async ({ page }) => {
  const setup = await page.request.get('/api/v1/setup')
  if ((await setup.json()).needs_setup) {
    const r = await page.request.post('/api/v1/setup', {
      data: { email: OWNER.email, password: OWNER.password, name: OWNER.name, org_name: OWNER.org },
    })
    expect(r.ok()).toBe(true)
  } else {
    const r = await page.request.post('/api/v1/auth/login', { data: { email: OWNER.email, password: OWNER.password } })
    expect(r.ok()).toBe(true)
  }
  const me = await (await page.request.get('/api/v1/me')).json()
  expect(me.platform_admin).toBe(true)
  const org = me.orgs[0].org.id as string

  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  const updateCalls: number[] = []
  page.on('response', (r) => {
    if (new URL(r.url()).pathname === '/api/v1/updates') updateCalls.push(r.status())
  })
  await page.goto(`/o/${org}`)
  await expect(page.getByRole('heading', { name: 'Projects', exact: true })).toBeVisible()
  await expect(page.getByTestId('update-banner')).toHaveCount(0)
  await page.getByRole('link', { name: 'Updates', exact: true }).click()
  await expect(page).toHaveURL(/\/updates$/)
  await expect(page.getByText('Update checks are not enabled on this panel')).toBeVisible()
  await page.waitForTimeout(3000)
  // A couple of queries (shell + page share one cache entry), not a 2 s poll.
  expect(updateCalls.length).toBeLessThanOrEqual(3)
  expect(updateCalls.every((s) => s === 503 || s === 404)).toBe(true)
})

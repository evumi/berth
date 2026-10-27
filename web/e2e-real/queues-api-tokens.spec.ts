// Runs after panel.spec.ts (files run in name order on one devserver): that spec covers first-run setup.
import { test, expect, type Page } from '@playwright/test'

// Project API tokens for the Cloudflare Queues REST compatibility API against the real panel
// (see playwright.real.config.ts), and the Queues page's Cloudflare snippet. No screenshots.
// The devserver runs no agents, so /client/v4 on the panel has no queue backend: it must still
// answer in Cloudflare's envelope (and reject a revoked token).

const OWNER = { name: 'Ada Admin', email: 'ada@example.com', password: 'ada-password-123', org: 'Acme Labs' }

test.describe.configure({ mode: 'serial' })
test.use({ viewport: { width: 1440, height: 900 } })

let org = ''
let project = ''

async function csrf(page: Page) {
  return (await page.context().cookies()).find((c) => c.name === 'berth_csrf')?.value ?? ''
}

async function signIn(page: Page) {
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
  org = me.orgs[0].org.id as string
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
}

test.beforeEach(async ({ page }) => {
  await signIn(page)
  if (!project) {
    const r = await page.request.post(`/api/v1/orgs/${org}/projects`, {
      data: { name: `cf-compat-${Date.now().toString(36)}` },
      headers: { 'X-Berth-CSRF': await csrf(page) },
    })
    expect(r.status(), await r.text()).toBe(201)
    project = (await r.json()).project.id
  }
})

test('API tokens: create (shown once), list by prefix, use, revoke', async ({ page }) => {
  await page.goto(`/o/${org}/projects/${project}/settings`)
  await page.getByRole('link', { name: 'API tokens', exact: true }).click()
  await expect(page).toHaveURL(/\/settings\/api-tokens$/)
  await expect(page.getByText('No API tokens yet.')).toBeVisible()

  await page.getByRole('button', { name: 'New token' }).first().click()
  const dlg = page.getByRole('dialog')
  await dlg.getByLabel('Name').fill('e2e-worker')
  await dlg.getByLabel('Pull and acknowledge').check()
  await dlg.getByLabel('Expires').selectOption('30')
  const created = page.waitForResponse((r) => r.url().endsWith(`/projects/${project}/api-tokens`) && r.request().method() === 'POST')
  await dlg.getByRole('button', { name: 'New token' }).click()
  expect((await created).status()).toBe(201)
  const secret = await dlg.getByTestId('api-token-secret').getByRole('textbox').inputValue()
  expect(secret).toMatch(/^bat_/)
  await dlg.getByRole('button', { name: 'I saved it' }).click()

  const row = page.getByTestId('api-token-row').filter({ hasText: 'e2e-worker' })
  await expect(row).toContainText(secret.slice(0, 12))
  await expect(row).toContainText('Send')
  await expect(row).toContainText('Consume')
  await expect(row).toContainText('production')
  await expect(page.getByText(secret)).toHaveCount(0)
  // The list API never returns the secret.
  const listed = await (await page.request.get(`/api/v1/orgs/${org}/projects/${project}/api-tokens`)).text()
  expect(listed).not.toContain(secret)

  // The token reaches /client/v4: no queue backend here, but a Cloudflare-shaped answer.
  const call = (tok: string) =>
    page.request.post(`/client/v4/accounts/${project}/queues/emails/messages`, {
      headers: { Authorization: `Bearer ${tok}` },
      data: { body: { hello: 'world' } },
    })
  const used = await call(secret)
  const env = await used.json()
  expect(env.success).toBe(false)
  expect(Array.isArray(env.errors) && typeof env.errors[0].code === 'number').toBe(true)
  expect(used.status()).not.toBe(401)
  expect(used.status()).not.toBe(403)

  await row.getByRole('button', { name: 'Revoke e2e-worker' }).click()
  await page.getByRole('dialog').getByRole('button', { name: 'Revoke', exact: true }).click()
  await expect(row).toHaveCount(0)
  const after = await call(secret)
  expect([401, 403]).toContain(after.status())
  expect((await after.json()).success).toBe(false)
})

test('Queues page: the Cloudflare SDK / REST snippet carries the project id', async ({ page }) => {
  const on = await page.request.put(`/api/v1/orgs/${org}/projects/${project}/capabilities/queues`, {
    data: { enabled: true },
    headers: { 'X-Berth-CSRF': await csrf(page) },
  })
  test.skip(!on.ok(), `queues cannot be turned on in this devserver (${on.status()})`)

  // With a queue and a token, /client/v4 reaches the queue; the devserver's Valkey never
  // becomes ready (no agents), so the answer is Cloudflare's 503 "backend unavailable".
  const h = { 'X-Berth-CSRF': await csrf(page) }
  const envs = await (await page.request.get(`/api/v1/orgs/${org}/projects/${project}/environments`)).json()
  const prod = envs.items.find((e: { kind: string }) => e.kind === 'production').id as string
  const q = await page.request.post(`/api/v1/orgs/${org}/projects/${project}/environments/${prod}/queues`, {
    data: { name: 'jobs', mode: 'pull' },
    headers: h,
  })
  expect(q.status(), await q.text()).toBe(201)
  const tok = await page.request.post(`/api/v1/orgs/${org}/projects/${project}/api-tokens`, {
    data: { name: 'e2e-send', environment_id: prod, permissions: ['queues:send'], expires_in_days: 1 },
    headers: h,
  })
  expect(tok.status(), await tok.text()).toBe(201)
  const secret = (await tok.json()).secret as string
  const pushed = await page.request.post(`/client/v4/accounts/${project}/queues/jobs/messages`, {
    headers: { Authorization: `Bearer ${secret}` },
    data: { body: { hello: 'world' } },
  })
  expect(pushed.status()).toBe(503)
  expect((await pushed.json()).errors[0].code).toBe(15000)
  // A send-only token cannot pull (checked before the backend).
  const pulled = await page.request.post(`/client/v4/accounts/${project}/queues/jobs/messages/pull`, {
    headers: { Authorization: `Bearer ${secret}` },
    data: {},
  })
  expect(pulled.status()).toBe(403)
  expect((await pulled.json()).errors[0].code).toBe(10106)

  await page.goto(`/o/${org}/projects/${project}/queues`)
  const card = page.getByTestId('queue-cf-usage')
  await expect(card).toContainText('Use the Cloudflare SDK / REST API')
  await expect(page.getByTestId('queue-cf-account')).toHaveText(project)
  await expect(page.getByTestId('queue-cf-snippet')).toContainText(`const account_id = '${project}'`)
  await expect(page.getByTestId('queue-cf-snippet')).toContainText('/client/v4')
  await card.getByRole('link', { name: 'API tokens' }).click()
  await expect(page).toHaveURL(/\/settings\/api-tokens$/)
})

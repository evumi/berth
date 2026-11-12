import { test, expect, type Page } from '@playwright/test'
import { zh } from '../src/i18n/zh'
import { orgVariablesZh as v } from '../src/i18n/org-variables-text'

// Org variables: metadata-only lists, one audited reveal, and one action to redeploy what a
// change reaches (AGENTS.md rule 3; docs/API.md "Org variables").

const ORG = '/o/org_harbor'

test.use({ viewport: { width: 1440, height: 900 } })

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => {
    localStorage.setItem('berth_theme', 'light')
    localStorage.setItem('berth_lang', 'zh')
  })
})

type Req = { method: string; path: string; body: any }
const requests = (page: Page) => page.evaluate(() => (window as any).__berthMock.requests as Req[])

const leaks = (page: Page, needle: string) =>
  page.evaluate((needle) => {
    const qc = (window as any).__berthQueryClient
    const queries = qc.getQueryCache().getAll().map((q: any) => q.state.data ?? null)
    const mutations = qc.getMutationCache().getAll().map((m: any) => [m.state.variables ?? null, m.state.data ?? null])
    const store = (s: Storage) => Object.keys(s).map((k) => s.getItem(k))
    return JSON.stringify([queries, mutations, store(localStorage), store(sessionStorage)]).includes(needle)
  }, needle)

test('create an org variable, then redeploy the services it reaches in one action', async ({ page }) => {
  await page.goto(`${ORG}/settings/variables`)
  await expect(page.getByRole('heading', { name: v.title })).toBeVisible()
  await expect(page.getByTestId('org-variable-SENTRY_DSN')).toBeVisible()
  await expect(page.getByTestId('org-variable-STRIPE_SECRET_KEY')).toBeVisible()

  await page.getByRole('button', { name: v.add }).click()
  const dialog = page.getByRole('dialog')
  await dialog.getByRole('textbox', { name: v.key }).fill('SHARED_API_TOKEN')
  const secret = 'org-level-secret-for-e2e-0042'
  await dialog.getByRole('textbox', { name: v.value }).fill(secret)
  await dialog.getByRole('button', { name: zh.common.save, exact: true }).click()
  await expect(dialog).toHaveCount(0)

  const posted = (await requests(page)).filter((r) => r.method === 'POST' && r.path === '/orgs/org_harbor/org-variables')
  expect(posted.map((r) => r.body)).toEqual([{ key: 'SHARED_API_TOKEN', value: secret, build_time: false, production: true, previews: false, project_ids: [], service_ids: [] }])
  await expect(page.getByTestId('org-variable-SHARED_API_TOKEN')).toBeVisible()
  // The value is shown nowhere and kept in no cache or storage.
  await expect(page.getByText(secret)).toHaveCount(0)
  expect(await leaks(page, secret)).toBe(false)

  const region = page.getByRole('region', { name: v.affectedTitle })
  await expect(region).toBeVisible()
  const redeploy = region.getByRole('button', { name: /重新部署 \d+ 个服务/ })
  await redeploy.click()
  await expect(region).toHaveCount(0)
  const deploys = (await requests(page)).filter((r) => r.method === 'POST' && /\/services\/[^/]+\/deployments$/.test(r.path))
  expect(deploys.length).toBeGreaterThan(0)
  for (const d of deploys) expect(d.body).toMatchObject({ mode: 'redeploy' })
  // Production only by default: no preview environment is redeployed.
  expect(deploys.some((d) => /pr\d+/.test(d.body.environment_id))).toBe(false)
})

test('reveal is one explicit request and the service page lists inherited metadata', async ({ page }) => {
  await page.goto(`${ORG}/settings/variables`)
  const row = page.getByTestId('org-variable-SENTRY_DSN')
  await row.getByRole('button', { name: zh.variables.revealSaved('SENTRY_DSN') }).click()
  await expect(row.getByText('revealed-fixture-SENTRY_DSN')).toBeVisible()
  const reveals = (await requests(page)).filter((r) => r.method === 'POST' && /\/reveal$/.test(r.path)).map((r) => r.path)
  expect(reveals).toEqual(['/orgs/org_harbor/org-variables/ovr_sentry/reveal'])
  expect(await leaks(page, 'revealed-fixture-SENTRY_DSN')).toBe(false)

  await page.goto(`${ORG}/services/svc_web/variables`)
  const card = page.getByTestId('inherited-variables')
  await expect(card.getByText(v.inheritedTitle)).toBeVisible()
  await expect(card.getByText('SENTRY_DSN', { exact: true })).toBeVisible()
  await expect(card.getByText('STRIPE_SECRET_KEY', { exact: true })).toBeVisible()
  await expect(card.getByText(/revealed-fixture/)).toHaveCount(0)
})

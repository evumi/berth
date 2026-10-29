import { test, expect } from '@playwright/test'

// "Connect GitHub" end to end against the real API, with the devserver's fake GitHub
// (--fake-github, served under /__github): the browser really leaves for "GitHub", creates the
// app from the manifest, installs it, authorizes the user and comes back. Nothing reaches
// github.com. Runs after panel.spec.ts (file order), which sets the panel up.
const OWNER = { name: 'Ada Admin', email: 'ada@example.com', password: 'ada-password-123', org: 'Acme Labs' }
const OUT = 'screenshots/real'

test('github: create the app from the UI, connect an account, pick a repository', async ({ page }) => {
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
  const leaks: string[] = []
  page.on('response', async (r) => {
    if (!new URL(r.url()).pathname.startsWith('/api/v1/')) return
    const body = await r.text().catch(() => '')
    if (/PRIVATE KEY|fake-webhook-secret|fake-client-secret|ghu_fake/.test(body)) leaks.push(r.url())
  })

  // Git settings: no app yet, the admin creates it right there.
  await page.goto(`/o/${org}/settings/git`)
  const card = page.getByTestId('github-app-card')
  await expect(page.getByTestId('git-setup-steps')).toContainText('Create the platform App')
  await expect(card).not.toContainText('has no GitHub App configured')
  await card.getByLabel('App name').fill('berth-e2e')
  await card.getByTestId('github-create-submit').click()
  // "GitHub" asks to confirm the app.
  await expect(page.getByRole('heading', { name: 'Create GitHub App' })).toBeVisible()
  await expect(page.locator('body')).toContainText('/api/v1/github/webhook')
  await page.locator('#create-app').click()
  await expect(page).toHaveURL(new RegExp(`/o/${org}/settings/git$`))
  const appCard = page.getByTestId('github-app-card')
  await expect(page.getByText('GitHub App created', { exact: true })).toBeVisible()
  await expect(page.getByTestId('github-connect-empty')).toBeVisible()
  await page.getByText('Platform GitHub App configuration', { exact: true }).click()
  await expect(appCard.getByTestId('github-app-urls')).toContainText('/api/v1/github/oauth/callback')
  await page.screenshot({ path: `${OUT}/60-github-app-created.png`, fullPage: true })

  // Connect: install on the personal account, authorize, come back with repositories.
  await page.goto(`/o/${org}/settings/git`)
  await page.getByTestId('github-connect-empty').getByTestId('github-connect').click()
  await page.locator('#install-user').click()
  await expect(page.getByRole('heading', { name: /^Authorize/ })).toBeVisible()
  await page.locator('#authorize').click()
  await expect(page).toHaveURL(new RegExp(`/o/${org}/settings/git$`))
  await expect(page.getByTestId('github-card').getByText('GitHub is connected')).toBeVisible()
  await expect(page.getByTestId('github-installation')).toHaveCount(1)
  await expect(page.getByTestId('github-installation')).toContainText('octocat')
  await page.screenshot({ path: `${OUT}/61-github-connected.png`, fullPage: true })

  // The wizard lists the repositories.
  const projects = await (await page.request.get(`/api/v1/orgs/${org}/projects`)).json()
  let project = projects.items[0]?.id as string | undefined
  if (!project) {
    const csrf = (await page.context().cookies()).find((c) => c.name === 'berth_csrf')?.value ?? ''
    const created = await page.request.post(`/api/v1/orgs/${org}/projects`, { data: { name: 'git-flow' }, headers: { 'X-Berth-CSRF': csrf } })
    expect(created.status(), await created.text()).toBe(201)
    project = (await created.json()).project.id
  }
  await page.goto(`/o/${org}/projects/${project}/new`)
  const picker = page.getByRole('radiogroup', { name: 'Repositories' })
  await expect(picker).toBeVisible()
  await expect(picker.getByText('web', { exact: true })).toBeVisible()
  await expect(picker.getByText('docs', { exact: true })).toBeVisible()

  // A second connection from the wizard comes back to the wizard.
  await page.getByRole('button', { name: 'Install and connect another account' }).click()
  await page.locator('#install-org').click()
  await page.locator('#authorize').click()
  await expect(page).toHaveURL(new RegExp(`/o/${org}/projects/${project}/new$`))
  await expect(picker.getByText('octo-org/')).toHaveCount(3)

  // Unlink the organization, then disconnect the app: the settings ask to create it again.
  await page.goto(`/o/${org}/settings/git`)
  const rows = page.getByTestId('github-installation')
  await expect(rows).toHaveCount(2)
  await rows.filter({ hasText: 'octo-org' }).getByRole('button', { name: 'Disconnect' }).click()
  await page.getByRole('dialog').getByRole('button', { name: 'Disconnect' }).click()
  await expect(rows).toHaveCount(1)
  await page.goto(`/o/${org}/settings/git?section=app`)
  await page.getByTestId('github-app-disconnect').click()
  await page.getByRole('dialog').getByRole('button', { name: 'Disconnect GitHub App' }).click()
  await expect(page.getByTestId('github-app-card').getByTestId('github-create-app')).toBeVisible()
  expect(leaks).toEqual([])
})

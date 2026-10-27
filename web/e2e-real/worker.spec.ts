import { test, expect } from '@playwright/test'

// Real SQLite-backed handlers and production SPA; no orchestration or worker agent is started.
const OWNER = { name: 'Ada Admin', email: 'ada@example.com', password: 'ada-password-123', org: 'Acme Labs' }

test('Worker: real API create, source revisions, conflict recovery and deployment failure', async ({ page }) => {
  const setup = await page.request.get('/api/v1/setup')
  if ((await setup.json()).needs_setup) {
    const res = await page.request.post('/api/v1/setup', { data: { email: OWNER.email, password: OWNER.password, name: OWNER.name, org_name: OWNER.org } })
    expect(res.ok()).toBe(true)
  } else {
    const res = await page.request.post('/api/v1/auth/login', { data: { email: OWNER.email, password: OWNER.password } })
    expect(res.ok()).toBe(true)
  }
  const org = (await (await page.request.get('/api/v1/me')).json()).orgs[0].org.id as string
  await page.addInitScript(() => { if (!localStorage.getItem('berth_lang')) localStorage.setItem('berth_lang', 'en'); localStorage.setItem('berth_theme', 'light') })
  const errors: string[] = []
  page.on('pageerror', (error) => errors.push(error.message))
  page.on('console', (message) => { if (message.text().includes('CodeMirror plugin crashed')) errors.push(message.text()) })
  await page.goto(`/o/${org}`)
  await expect(page.getByRole('heading', { name: 'Projects', exact: true })).toBeVisible()
  const add = page.getByRole('button', { name: 'Add New…', exact: true })
  if (await add.count()) { await add.click(); await page.getByRole('menuitem', { name: 'New project', exact: true }).click() }
  else await page.getByRole('button', { name: 'New project', exact: true }).click()
  await page.getByRole('radio', { name: /Worker TypeScript/ }).check()
  await page.getByRole('textbox', { name: 'Project name', exact: true }).fill('Worker API browser')
  const created = page.waitForResponse((res) => res.url().endsWith('/worker') && res.request().method() === 'POST')
  await page.getByRole('button', { name: 'Create', exact: true }).click()
  expect((await created).status()).toBe(201)
  await expect(page).toHaveURL(/\/functions$/)
  const project = new URL(page.url()).pathname.split('/')[4]!
  const endpoint = `/api/v1/orgs/${org}/projects/${project}/worker`
  const initial = await (await page.request.get(endpoint)).json()
  expect(initial.service.source.type).toBe('worker')
  expect(initial.files.some((file: { path: string }) => file.path === 'lib/db.ts')).toBe(true)
  const preview = initial.service.environments.find((env: { kind: string; name: string }) => env.kind === 'preview' && env.name === 'preview')
  await expect(page.getByRole('combobox', { name: 'Environment', exact: true })).toHaveValue(preview.environment_id)
  const editor = page.getByTestId('worker-code-editor')
  await expect(editor).toContainText('ctx.query')
  await editor.click(); await page.keyboard.press('ControlOrMeta+a'); await page.keyboard.insertText('export function GET(ctx) { return { saved: true, name: ctx.query.get("name") } }')
  const saved = page.waitForResponse((res) => res.url().endsWith('/worker') && res.request().method() === 'PUT')
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  expect((await saved).status()).toBe(200)
  const current = await (await page.request.get(endpoint)).json()
  expect(current.revision).not.toBe(initial.revision)
  expect(current.files.find((file: { path: string }) => file.path === 'functions/index.ts').content).toContain('saved: true')
  const csrf = (await page.context().cookies()).find((cookie) => cookie.name === 'berth_csrf')!.value
  const external = { revision: current.revision, files: current.files.map((file: { path: string; content: string }) => file.path === 'functions/index.ts' ? { ...file, content: 'export const GET = () => ({ remote: true })' } : file), dependencies: current.dependencies, database: current.database }
  expect((await page.request.put(endpoint, { data: external, headers: { 'X-Berth-CSRF': csrf } })).status()).toBe(200)
  await editor.click(); await page.keyboard.press('ControlOrMeta+a'); await page.keyboard.insertText('export const GET = () => ({ unsaved: true })')
  const stale = page.waitForResponse((res) => res.url().endsWith('/worker') && res.request().method() === 'PUT')
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  expect((await stale).status()).toBe(409)
  await expect(editor).toContainText('unsaved: true')
  await page.getByRole('button', { name: 'Reload saved version', exact: true }).click()
  await page.getByRole('button', { name: 'Confirm', exact: true }).click()
  await expect(editor).toContainText('remote: true')
  await page.getByRole('tab', { name: 'Saved versions', exact: true }).click()
  await expect(page.getByRole('button', { name: 'Load into editor', exact: true })).toHaveCount(3)
  const deployment = page.waitForResponse((res) => res.url().endsWith('/worker/deploy'))
  await page.getByRole('button', { name: 'Publish preview', exact: true }).click()
  expect((await deployment).status()).toBe(503)
  await expect(page.getByRole('alert')).toBeVisible()
  await expect(editor).toContainText('remote: true')
  expect(errors).toEqual([])
  // Loading a historical snapshot is a draft until it is explicitly saved.
  await page.locator(`[data-worker-revision="${initial.revision}"]`).getByRole('button', { name: 'Load into editor', exact: true }).click()
  await expect(editor).toContainText('ctx.query')
  const restored = page.waitForResponse((res) => res.url().endsWith('/worker') && res.request().method() === 'PUT')
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  expect((await restored).status()).toBe(200)
  await page.reload()
  await expect(page.getByTestId('worker-code-editor')).toContainText('ctx.query')
  await expect(page.getByRole('combobox', { name: 'Environment', exact: true })).toHaveValue(preview.environment_id)
  await page.goto(`/o/${org}/services/${initial.service.id}/settings`)
  await expect(page.locator('#s-port')).toBeDisabled()
  await expect(page.locator('#s-replicas')).toBeDisabled()
  await expect(page.locator('#s-healthPath')).toBeDisabled()
  await expect(page.locator('#s-cpu')).toBeEnabled()
  await expect(page.getByText('Each environment runs one Bun instance that handles concurrent requests.', { exact: false })).toBeVisible()
  await page.goto(`/o/${org}/projects/${project}/functions`)
  await expect(page.getByTestId('worker-code-editor')).toContainText('ctx.query')
  await page.evaluate(() => localStorage.setItem('berth_lang', 'zh'))
  await page.reload()
  await expect(page.getByRole('heading', { name: '云函数', exact: true })).toBeVisible()
  await expect(page.getByRole('combobox', { name: '环境', exact: true })).toHaveValue(preview.environment_id)
  await expect(page.getByTestId('worker-code-editor')).toContainText('ctx.query')
  await page.screenshot({ path: process.env.WORKER_SCREENSHOT ?? 'screenshots/real/worker-workspace.png', fullPage: true })
})

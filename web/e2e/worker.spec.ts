import { test, expect, type Page } from '@playwright/test'

const browserErrors = new WeakMap<Page, string[]>()
const URL = '/o/org_harbor/projects/prj_shop/functions'
const editor = (page: Page) => page.getByTestId('worker-code-editor')
const writes = (page: Page) => page.evaluate(() => (window as any).__berthMock.requests as { method: string; path: string; body: any }[])
async function replaceCode(page: Page, content: string) {
  await editor(page).click()
  await page.keyboard.press('ControlOrMeta+a')
  await page.keyboard.insertText(content)
}
async function expectViewportWorkspace(page: Page) {
  expect(await page.evaluate(() => ({
    horizontal: document.documentElement.scrollWidth > window.innerWidth,
    vertical: document.documentElement.scrollHeight > window.innerHeight,
  }))).toEqual({ horizontal: false, vertical: false })
}
test.use({ viewport: { width: 1440, height: 1000 } })
test.beforeEach(async ({ page }) => {
  const errors: string[] = []; browserErrors.set(page, errors)
  page.on('pageerror', (error) => errors.push(error.message))
  page.on('console', (message) => { if (message.text().includes('CodeMirror plugin crashed')) errors.push(message.text()) })
  await page.addInitScript(() => { localStorage.setItem('berth_lang', 'en'); localStorage.setItem('berth_theme', 'light') })
})

test.afterEach(({ page }) => { expect(browserErrors.get(page)).toEqual([]) })

test('Worker service overview opens the fullscreen workspace while ordinary services keep deploy actions', async ({ page }) => {
  const serviceURL = '/o/org_harbor/services/svc_functions_prj_shop?worker=ready'
  await page.goto(serviceURL)
  await expect(page.getByRole('heading', { name: 'functions', exact: true })).toBeVisible()
  const openWorkspace = page.getByRole('link', { name: 'Open workspace', exact: true })
  await expect(openWorkspace).toHaveAttribute('href', URL)
  await openWorkspace.click()
  await expect(page).toHaveURL(new RegExp(`${URL}$`))
  await expect(editor(page)).toBeVisible()
  await expect(page.getByTestId('worker-toolbar')).toHaveCSS('height', '56px')
  await expectViewportWorkspace(page)

  await page.goBack()
  await page.getByRole('navigation', { name: 'functions', exact: true }).getByRole('link', { name: 'Functions', exact: true }).click()
  await expect(page).toHaveURL(new RegExp(`${URL}$`))
  await expect(editor(page)).toBeVisible()
  await expectViewportWorkspace(page)

  await page.goto('/o/org_harbor/services/svc_web?worker=ready')
  await expect(page.getByRole('heading', { name: 'web', exact: true })).toBeVisible()
  await expect(page.getByRole('link', { name: 'Open workspace', exact: true })).toHaveCount(0)
  await expect(page.getByRole('navigation', { name: 'web', exact: true }).getByRole('link', { name: 'Functions', exact: true })).toHaveCount(0)
  await expect(page.getByRole('button', { name: 'Redeploy', exact: true })).toBeVisible()

  await page.goto(`${serviceURL}&role=viewer`)
  await page.getByRole('link', { name: 'Open workspace', exact: true }).click()
  await expect(editor(page)).toHaveAttribute('contenteditable', 'false')
  await expectViewportWorkspace(page)
})

test('edits a real code editor, protects unsaved content, publishes and invokes the chosen environment', async ({ page }) => {
  await page.goto(`${URL}?worker=ready`)
  await expect(editor(page)).toBeVisible()
  await expect(editor(page)).toHaveAttribute('contenteditable', 'true')
  await replaceCode(page, "export function GET(ctx) { return { message: 'saved' } }\n")
  await page.getByRole('link', { name: 'Back to project', exact: true }).click()
  await expect(page.getByRole('dialog')).toContainText('Discard unsaved changes?')
  await page.getByRole('button', { name: 'Keep editing', exact: true }).click()
  await expect(editor(page)).toContainText("message: 'saved'")
  await editor(page).click()
  await page.keyboard.press('ControlOrMeta+s')
  await expect(page.getByRole('button', { name: 'Save', exact: true })).not.toHaveAttribute('aria-busy', 'true')
  await expect(page.getByRole('button', { name: 'Save', exact: true })).toBeDisabled()
  await page.getByRole('button', { name: 'Publish preview', exact: true }).click()
  await expect(page.getByRole('button', { name: 'Promote preview', exact: true })).toBeVisible()
  await page.getByRole('textbox', { name: 'Query Key 1', exact: true }).fill('q')
  await page.getByRole('textbox', { name: 'Query Value 1', exact: true }).fill('a & b')
  await page.getByRole('button', { name: 'Send request', exact: true }).click()
  await expect(page.locator('pre')).toContainText('/hello?q=a+%26+b')
  const requests = await writes(page)
  expect(requests.filter((r) => r.method === 'PUT' && r.path.endsWith('/worker'))).toHaveLength(1)
  const deploy = requests.find((r) => r.path.endsWith('/worker/deploy'))!
  const invoke = requests.find((r) => r.path.endsWith('/worker/invoke'))!
  expect(invoke.body.environment_id).toBe(deploy.body.environment_id)
  expect(deploy.body.revision).toHaveLength(64)
  // CodeMirror provides a documented escape from Tab indentation.
  await editor(page).focus()
  await page.keyboard.press('Escape')
  await page.keyboard.press('Tab')
  await expect(editor(page)).not.toBeFocused()
})

test('a save conflict preserves edits and reload needs explicit confirmation', async ({ page }) => {
  await page.goto(`${URL}?worker=conflict`)
  await replaceCode(page, 'export const GET = () => ({ keep: "local draft" })')
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  await expect(page.getByRole('alert')).toContainText('Your edits are still here')
  await expect(editor(page)).toContainText('local draft')
  await page.getByRole('button', { name: 'Reload saved version', exact: true }).click()
  await expect(page.getByRole('dialog')).toContainText('Reload the saved version?')
  await page.getByRole('button', { name: 'Cancel', exact: true }).click()
  await expect(editor(page)).toContainText('local draft')
  await page.getByRole('button', { name: 'Reload saved version', exact: true }).click()
  await page.getByRole('button', { name: 'Confirm', exact: true }).click()
  await expect(editor(page)).toContainText('Hello from Berth')
  expect((await writes(page)).filter((r) => r.method === 'PUT')).toHaveLength(1)
})

test('adds shared code, interceptor, dependencies and loads saved history', async ({ page }) => {
  await page.goto(`${URL}?worker=ready`)
  await page.getByRole('button', { name: 'New function', exact: true }).click()
  await page.getByRole('menuitem', { name: 'New shared module', exact: true }).click()
  await page.getByRole('textbox', { name: 'File path', exact: true }).fill('lib/format.ts')
  await page.getByRole('button', { name: 'Confirm', exact: true }).click()
  await expect(editor(page)).toContainText('export const greeting')
  await page.getByRole('button', { name: 'New function', exact: true }).click()
  await page.getByRole('menuitem', { name: 'Add interceptor', exact: true }).click()
  await page.getByRole('button', { name: 'Confirm', exact: true }).click()
  await expect(editor(page)).toContainText('next: Next')
  await page.getByRole('button', { name: 'Add dependency', exact: true }).click()
  await page.getByRole('textbox', { name: 'Package name', exact: true }).fill('zod')
  await page.getByRole('textbox', { name: 'Version', exact: true }).fill('^4.0.0')
  await page.getByRole('button', { name: 'Confirm', exact: true }).click()
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  await expect(page.getByRole('button', { name: 'Save', exact: true })).not.toHaveAttribute('aria-busy', 'true')
  await expect(page.getByRole('button', { name: 'Save', exact: true })).toBeDisabled()
  await expect.poll(async () => (await writes(page)).filter((r) => r.method === 'PUT' && r.path.endsWith('/worker')).length).toBe(1)
  const body = (await writes(page)).find((r) => r.method === 'PUT' && r.path.endsWith('/worker'))!.body
  expect(body.files.map((f: { path: string }) => f.path)).toContain('__interceptor__.ts')
  expect(body.dependencies).toEqual({ zod: '^4.0.0' })
  await page.getByRole('tab', { name: 'Saved versions', exact: true }).click()
  await page.getByRole('button', { name: 'Load into editor', exact: true }).last().click()
  await expect(page.getByRole('button', { name: 'Save', exact: true })).toBeEnabled()
})

test('mobile dark mode switches panes without overflow; viewers cannot mutate or invoke', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  await page.addInitScript(() => { localStorage.setItem('berth_theme', 'dark') })
  await page.goto(`${URL}?worker=ready&role=viewer`)
  await expect(editor(page)).toBeVisible()
  await expect(editor(page)).toHaveAttribute('contenteditable', 'false')
  await expect(page.getByRole('button', { name: 'Save', exact: true })).not.toHaveAttribute('aria-busy', 'true')
  await expect(page.getByRole('button', { name: 'Save', exact: true })).toBeDisabled()
  await page.getByRole('button', { name: 'HTTP debugger', exact: true }).click()
  await expect(page.getByRole('button', { name: 'Send request', exact: true })).toBeDisabled()
  await expect(editor(page)).not.toBeVisible()
  await expectViewportWorkspace(page)
  await page.screenshot({ path: 'test-results/worker-mobile-dark.png', fullPage: true })
})

test('a new project starts empty; its cloud function is added as a service', async ({ page }) => {
  await page.goto('/o/org_harbor')
  await page.getByRole('button', { name: 'Add New…', exact: true }).click()
  await page.getByRole('menuitem', { name: 'New project', exact: true }).click()
  await expect(page.getByRole('dialog').getByRole('radio')).toHaveCount(0)
  await page.getByRole('textbox', { name: 'Project name', exact: true }).fill('Functions QA')
  await page.getByRole('button', { name: 'Create', exact: true }).click()
  await expect(page).toHaveURL(/\/projects\/[^/]+$/)
  expect((await writes(page)).filter((r) => r.path.endsWith('/worker'))).toHaveLength(0)
  // The mock lives in the page: stay in the app rather than reloading.
  await page.locator('a[href$="/new"]').first().click()
  await page.getByRole('radio', { name: /New cloud function/ }).click()
  await page.getByRole('dialog').getByRole('button', { name: 'Create', exact: true }).click()
  await expect(page).toHaveURL(/\/functions$/)
  await expect(editor(page)).toContainText('FunctionContext')
  expect((await writes(page)).filter((r) => r.path.endsWith('/worker') && r.method === 'POST')).toHaveLength(1)
  await expect(page.getByRole('combobox', { name: 'Environment', exact: true })).not.toHaveAttribute('data-value', '')
  await expect(page.getByRole('heading', { name: 'Functions', exact: true })).toBeVisible()
  await expect(page.getByRole('link', { name: 'Back to project', exact: true })).toBeVisible()
  await expectViewportWorkspace(page)
  await page.screenshot({ path: 'test-results/worker-desktop-light.png', fullPage: true })
})

test('desktop fills the viewport with aligned panes and a console confined to the editor', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.goto(`${URL}?worker=ready`)
  await expect(editor(page)).toBeVisible()
  const bounds = async (id: string) => (await page.getByTestId(id).boundingBox())!
  const toolbar = await bounds('worker-toolbar')
  const workspace = await bounds('worker-workbench')
  const sidebar = (await page.locator('.app-sidebar').boundingBox())!
  expect(toolbar.height).toBe(56)
  // The sheet sits beside the sidebar and under the header; the panes fill it inside its 1px border.
  const header = (await page.locator('.app-header').boundingBox())!
  const sheet = (await page.locator('.app-sheet > main').boundingBox())!
  expect(sheet.x).toBe(sidebar.x + sidebar.width)
  expect(sheet.x + sheet.width).toBe(1440 - 12)
  expect(sheet.y).toBe(header.y + header.height + 12)
  expect(sheet.y + sheet.height).toBe(900 - 12)
  expect(toolbar.x).toBe(sheet.x + 1)
  expect(toolbar.y).toBe(workspace.y)
  expect(toolbar.width).toBe(workspace.width)
  expect(toolbar.x + toolbar.width).toBe(sheet.x + sheet.width - 1)
  expect(workspace.y).toBe(sheet.y + 1)
  expect(workspace.y + workspace.height).toBe(sheet.y + sheet.height - 1)
  const headings = await Promise.all(['worker-explorer-heading', 'worker-editor-heading', 'worker-debugger-heading'].map(bounds))
  expect(headings.map(({ y }) => y)).toEqual(Array(3).fill(toolbar.y + toolbar.height))
  expect(headings.map(({ height }) => height)).toEqual([40, 40, 40])
  expect((await bounds('worker-explorer')).width).toBe(232)
  expect((await bounds('worker-debugger-pane')).width).toBe(360)
  for (const control of [page.getByRole('combobox', { name: 'Environment', exact: true }), page.getByRole('combobox', { name: 'Method', exact: true }), page.getByRole('textbox', { name: 'Request path', exact: true }), page.getByRole('button', { name: 'Save', exact: true })]) {
    expect((await control.boundingBox())!.height).toBe(32)
    await expect(control).toHaveCSS('border-radius', '6px')
  }
  const contentBefore = await bounds('worker-editor-content')
  const consoleBefore = await bounds('worker-console')
  const debugBefore = await bounds('worker-debugger-pane')
  expect(consoleBefore.x).toBe(contentBefore.x)
  expect(consoleBefore.width).toBe(contentBefore.width)
  expect(consoleBefore.height).toBe(220)
  expect(consoleBefore.y + consoleBefore.height).toBe(workspace.y + workspace.height)
  expect(debugBefore.y + debugBefore.height).toBe(workspace.y + workspace.height)
  await page.getByRole('tab', { name: 'Saved versions', exact: true }).click()
  await expect(page.getByRole('button', { name: 'Load into editor', exact: true }).first()).toBeVisible()
  await page.getByRole('button', { name: 'Collapse console', exact: true }).click()
  expect((await bounds('worker-editor-content')).height).toBe(contentBefore.height + consoleBefore.height - (await bounds('worker-console')).height + 7)
  expect(await bounds('worker-debugger-pane')).toEqual(debugBefore)
  await page.getByRole('button', { name: 'Expand console', exact: true }).click()
  await expect(page.getByRole('tab', { name: 'Saved versions', exact: true })).toHaveAttribute('aria-selected', 'true')
  await expect(page.getByRole('button', { name: 'Load into editor', exact: true }).first()).toBeVisible()
  await replaceCode(page, `export const GET = () => ({ ok: true })\n${'// Long source stays inside the editor\n'.repeat(160)}`)
  await expectViewportWorkspace(page)
  await page.screenshot({ path: 'test-results/worker-fullscreen-desktop.png', fullPage: true })
})

test('panel resizing saves once on finish and preserves the latest dimensions', async ({ page }) => {
  await page.goto(`${URL}?worker=ready`)
  const files = page.getByRole('separator', { name: 'Resize files panel', exact: true })
  const debug = page.getByRole('separator', { name: 'Resize debugger panel', exact: true })
  await expect(files).toBeVisible()
  await page.evaluate(() => {
    const setItem = Storage.prototype.setItem
    ;(window as any).__panelWrites = []
    Storage.prototype.setItem = function (key, value) {
      if (key === 'berth.worker.panels.v1') (window as any).__panelWrites.push(JSON.parse(value))
      return setItem.call(this, key, value)
    }
  })
  const panelWrites = () => page.evaluate(() => (window as any).__panelWrites as { explorer: number; debug: number; activity: number }[])
  for (const finish of ['pointerup', 'blur', 'Escape'] as const) {
    const box = (await files.boundingBox())!
    const previous = Number(await files.getAttribute('aria-valuenow'))
    const count = (await panelWrites()).length
    await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2)
    await page.mouse.down()
    await page.mouse.move(box.x + box.width / 2 + 20, box.y + box.height / 2, { steps: 8 })
    await expect(files).toHaveAttribute('aria-valuenow', String(previous + 20))
    expect(await panelWrites()).toHaveLength(count)
    if (finish === 'blur') await page.evaluate(() => window.dispatchEvent(new Event('blur')))
    else if (finish === 'Escape') await page.keyboard.press('Escape')
    await page.mouse.up()
    expect(await panelWrites()).toHaveLength(count + 1)
    expect((await panelWrites()).at(-1)?.explorer).toBe(previous + 20)
  }
  const savedExplorer = Number(await files.getAttribute('aria-valuenow'))
  const previousDebug = Number(await debug.getAttribute('aria-valuenow'))
  const count = (await panelWrites()).length
  await debug.press('ArrowLeft')
  expect(await panelWrites()).toHaveLength(count + 1)
  expect((await panelWrites()).at(-1)).toMatchObject({ explorer: savedExplorer, debug: previousDebug + 10 })
  await files.dispatchEvent('dblclick')
  expect(await panelWrites()).toHaveLength(count + 2)
  expect((await panelWrites()).at(-1)).toMatchObject({ explorer: 232, debug: previousDebug + 10 })
  await page.reload()
  await expect(files).toHaveAttribute('aria-valuenow', '232')
  await expect(debug).toHaveAttribute('aria-valuenow', String(previousDebug + 10))
})

test('mobile pane changes preserve edits and debugger inputs without page scrolling', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  await page.goto(`${URL}?worker=ready`)
  await replaceCode(page, 'export const GET = () => ({ message: "mobile draft" })')
  await page.getByRole('button', { name: 'HTTP debugger', exact: true }).click()
  await page.getByRole('textbox', { name: 'Query Key 1', exact: true }).fill('name')
  await page.getByRole('textbox', { name: 'Query Value 1', exact: true }).fill('mobile')
  await page.getByRole('button', { name: 'Explorer', exact: true }).click()
  await expect(page.getByRole('button', { name: 'functions/hello.ts', exact: true })).toHaveAttribute('aria-current', 'true')
  await page.getByRole('button', { name: 'Code', exact: true }).click()
  await expect(editor(page)).toContainText('mobile draft')
  await page.getByRole('button', { name: 'Collapse console', exact: true }).click()
  await expectViewportWorkspace(page)
  await page.getByRole('button', { name: 'HTTP debugger', exact: true }).click()
  await expect(page.getByRole('textbox', { name: 'Query Key 1', exact: true })).toHaveValue('name')
  await expect(page.getByRole('textbox', { name: 'Query Value 1', exact: true })).toHaveValue('mobile')
  await expectViewportWorkspace(page)
})

test('Git Worker exposes source details and publishes without an editor revision', async ({ page }) => {
  await page.goto(`${URL}?worker=git`)
  await expect(page.getByTestId('worker-git-source')).toContainText('https://github.com/acme/fullstack.git')
  await expect(page.getByTestId('worker-git-source')).toContainText('apps/web')
  await expect(editor(page)).toHaveCount(0)
  await expect(page.getByRole('button', { name: 'Save', exact: true })).toHaveCount(0)
  await expect(page.getByRole('tab', { name: 'Saved versions' })).toHaveCount(0)
  await page.getByRole('textbox', { name: 'Commit to deploy (optional)' }).fill('c'.repeat(40))
  await page.getByRole('button', { name: 'Publish preview', exact: true }).click()
  await expect.poll(async () => (await writes(page)).filter((r) => r.path.endsWith('/worker/deploy')).length).toBe(1)
  const deploy = (await writes(page)).find((r) => r.path.endsWith('/worker/deploy'))!
  expect(deploy.body).toEqual({ environment_id: 'env_functions_prj_shop', ref: 'c'.repeat(40) })
  await page.getByRole('button', { name: 'Promote preview', exact: true }).click()
  await page.getByRole('button', { name: 'Confirm', exact: true }).click()
  await expect.poll(async () => (await writes(page)).filter((r) => r.path.endsWith('/worker/deploy')).length).toBe(2)
  const promotion = (await writes(page)).filter((r) => r.path.endsWith('/worker/deploy'))[1]!
  expect(promotion.body).toMatchObject({ environment_id: 'env_shop_prod', source_deployment_id: expect.any(String) })
  expect(promotion.body).not.toHaveProperty('revision')
  expect(promotion.body).not.toHaveProperty('ref')
  await page.getByRole('tab', { name: 'Deployments', exact: true }).click()
  await expect(page.getByRole('button', { name: /Compare source/ })).toHaveCount(0)
})

test('a git template installs a Git Worker', async ({ page }) => {
  await page.goto('/o/org_harbor/projects/prj_shop/new')
  await page.getByRole('radio', { name: /New cloud function/ }).click()
  await page.getByRole('dialog').getByRole('radio', { name: /^Blog/ }).click()
  await page.getByRole('dialog').getByRole('button', { name: 'Next', exact: true }).click()
  await page.getByRole('dialog').locator('#tv-ADMIN_EMAILS').fill('admin@example.com')
  await page.getByRole('dialog').getByRole('button', { name: 'Install', exact: true }).click()
  await expect(page.getByTestId('worker-git-source')).toContainText('berth-template-blog')
  const install = (await writes(page)).find((r) => r.method === 'POST' && r.path.includes('/templates/'))!
  expect(install.body).toMatchObject({ variables: { ADMIN_EMAILS: 'admin@example.com' } })
})

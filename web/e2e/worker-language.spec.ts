import { selectOption } from './select'
import { test, expect, type Page } from '@playwright/test'
import { existsSync, readdirSync, readFileSync } from 'node:fs'

const URL = '/o/org_harbor/projects/prj_shop/functions?worker=ready'
const editor = (page: Page) => page.getByTestId('worker-code-editor')
async function replaceCode(page: Page, content: string) {
  await editor(page).click()
  await page.keyboard.press('ControlOrMeta+a')
  await page.keyboard.insertText(content)
}
test.use({ viewport: { width: 1440, height: 1000 } })
test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => { localStorage.setItem('berth_lang', 'en'); localStorage.setItem('berth_theme', 'light') })
})

test('semantic SDK completion replaces an entire member and exposes its signature', async ({ page }) => {
  await page.goto(URL)
  await expect(page.getByTestId('worker-language-status')).toContainText('TypeScript ready', { timeout: 20_000 })
  await replaceCode(page, "import type { FunctionContext } from '@evumi/berth/worker'\nfunction test(ctx: FunctionContext) { ctx.query }")
  await page.keyboard.press('ControlOrMeta+End')
  for (let i = 0; i < 4; i++) await page.keyboard.press('ArrowLeft')
  await page.keyboard.press('Control+Space')
  await expect(page.getByRole('option', { name: 'query', exact: true })).toBeVisible()
  await expect(page.locator('.cm-completionInfo')).toContainText('URLSearchParams')
  await expect(page.locator('.cm-completionInfo .worker-language-signature')).toHaveAttribute('data-highlighter', 'highlights')
  // CodeMirror intentionally ignores Enter during the first 75ms of a newly opened list.
  await page.waitForTimeout(100)
  await page.keyboard.press('Enter')
  await expect(editor(page)).toContainText('ctx.query }')
  await expect(editor(page)).not.toContainText('ctx.queryry')
  await replaceCode(page, "import { queue } from '@evumi/berth'\nqueue('jobs').send")
  await page.keyboard.press('Control+Space')
  await expect(page.getByRole('option', { name: 'send', exact: true })).toBeVisible()
  await expect(page.locator('.cm-completionInfo')).toContainText('SendOptions')
})

test('diagnoses unsaved cross-file changes, hovers types and opens a project definition with F12', async ({ page }) => {
  await page.goto(URL)
  await expect(page.getByTestId('worker-language-status')).toContainText('TypeScript ready', { timeout: 20_000 })
  await page.getByRole('button', { name: 'lib/greeting.ts', exact: true }).click()
  await replaceCode(page, '/** Unsaved shared value. */\nexport const greeting = { title: "draft" }\n')
  await page.getByRole('button', { name: 'functions/hello.ts', exact: true }).click()
  await replaceCode(page, "import { greeting } from '@/lib/greeting'\nexport const result: number = greeting.title\n")
  await expect(page.locator('.cm-lintRange-error')).toBeVisible()
  await page.locator('.cm-lintRange-error').hover()
  await expect(page.locator('.cm-tooltip-lint')).toContainText("Type 'string' is not assignable to type 'number'")
  await replaceCode(page, "import { greeting } from '@/lib/greeting'\nexport const result: string = greeting.title\n")
  await expect(page.locator('.cm-lintRange-error')).toHaveCount(0)
  await page.locator('.cm-line').filter({ hasText: 'export const result' }).getByText('title', { exact: true }).hover()
  await expect(page.locator('.cm-tooltip')).toContainText('(property) title: string')
  await editor(page).click()
  await page.keyboard.press('ControlOrMeta+End')
  for (let i = 0; i < 9; i++) await page.keyboard.press('ArrowLeft')
  await page.keyboard.press('F12')
  await expect(page.getByTestId('worker-editor-heading')).toContainText('lib/greeting.ts')
  await expect(editor(page)).toContainText('Unsaved shared value')
})

test('completes @/ module paths and keeps third-party type gaps visible', async ({ page }) => {
  await page.goto(URL)
  await expect(page.getByTestId('worker-language-status')).toContainText('TypeScript ready', { timeout: 20_000 })
  await replaceCode(page, "import { greeting } from '@/lib/'")
  await page.keyboard.press('ArrowLeft')
  await page.keyboard.press('Control+Space')
  await expect(page.getByRole('option', { name: 'greeting', exact: true })).toBeVisible()
  await page.waitForTimeout(100)
  await page.keyboard.press('Enter')
  await expect(editor(page)).toContainText("from '@/lib/greeting'")
  await replaceCode(page, "import { z } from 'zod'\nexport const result = z.string()")
  await expect(page.locator('.cm-lintRange-error')).toBeVisible()
  await page.locator('.cm-lintRange-error').hover()
  await expect(page.locator('.cm-tooltip-lint')).toContainText("Cannot find module 'zod'")
  await expect(page.getByText('Built-in types only', { exact: true })).toHaveAttribute('title', /Other npm package types are not loaded/)
})

test('a Worker startup failure leaves basic editing and save available', async ({ page }) => {
  await page.addInitScript(() => { window.Worker = class { constructor() { throw new Error('Worker unavailable') } } as unknown as typeof Worker })
  await page.goto(URL)
  await expect(page.getByTestId('worker-language-status')).toContainText('TypeScript unavailable')
  await replaceCode(page, 'export const GET = () => ({ still: "editable" })')
  await page.keyboard.press('ControlOrMeta+s')
  await expect(page.getByRole('button', { name: 'Save', exact: true })).toBeDisabled()
  await expect(editor(page)).toContainText('still: "editable"')
})

test('Highlights follows main-editor edits and undo, and formats debugger body/response without changing request bytes', async ({ page }) => {
  await page.goto(URL)
  await expect(editor(page)).toHaveAttribute('data-highlighter', 'highlights')
  const original = await editor(page).textContent()
  await replaceCode(page, 'export const colorSample = { message: "hello", count: 2 }\n')
  await expect(page.locator('.cm-line span[style*="var(--hl-keyword)"]').first()).toBeVisible()
  await page.keyboard.press('ControlOrMeta+z')
  await expect(editor(page)).toHaveText(original!)
  await page.keyboard.press('ControlOrMeta+Shift+z')
  await expect(editor(page)).toContainText('colorSample')
  await expect(page.locator('.cm-line span[style*="var(--hl-number)"]').first()).toBeVisible()
  await page.getByRole('tab', { name: 'Body', exact: true }).click()
  const body = page.getByTestId('worker-request-body')
  await expect(body).toBeDisabled()
  await selectOption(page.getByRole('combobox', { name: 'Method', exact: true }), 'POST')
  await body.fill('{"message":"hello","count":2}')
  await expect(page.locator('[data-code-language="json"] span[style*="var(--hl-string)"]').first()).toBeVisible()
  const raw = 'not JSON: preserve this\n'
  await body.fill(raw)
  await page.getByRole('button', { name: 'Send request', exact: true }).click()
  const response = page.getByTestId('worker-response-code')
  await expect(response).toContainText('not JSON: preserve this')
  await expect(response.locator('span[style*="var(--hl-key)"]').first()).toBeVisible()
  const sent = await page.evaluate(() => (window as any).__berthMock.requests.find((request: { path: string }) => request.path.endsWith('/worker/invoke')))
  expect(sent.body.body).toBe(raw)
})

test('Cmd-click and Ctrl-click open the source of project import paths without changing drafts', async ({ page }) => {
  await page.goto(URL)
  await expect(page.getByTestId('worker-language-status')).toContainText('TypeScript ready', { timeout: 20_000 })
  const content = "import { greeting } from '@/lib/greeting'\nexport const GET = () => greeting\n"
  await replaceCode(page, content)
  for (const modifier of ['Meta', 'Control'] as const) {
    await page.locator('.cm-line').getByText("'@/lib/greeting'", { exact: true }).click({ modifiers: [modifier] })
    await expect(page.getByTestId('worker-editor-heading')).toContainText('lib/greeting.ts')
    await page.getByRole('button', { name: 'functions/hello.ts', exact: true }).click()
    await expect(editor(page)).toContainText('export const GET = () => greeting')
  }
})

test('ordinary import clicks place the caret and hover offers Open file without a modifier', async ({ page }) => {
  await page.goto(URL)
  await expect(page.getByTestId('worker-language-status')).toContainText('TypeScript ready', { timeout: 20_000 })
  await replaceCode(page, "import { greeting } from '@/lib/greeting'\nexport const GET = () => greeting\n")
  const imported = page.locator('.cm-line').getByText("'@/lib/greeting'", { exact: true })
  await imported.click()
  await expect(editor(page)).toBeFocused()
  await expect(page.getByTestId('worker-editor-heading')).toContainText('functions/hello.ts')
  await expect(page.getByTestId('worker-language-status')).toContainText('Ctrl/⌘-click or hover to open')
  await imported.hover()
  const open = page.getByRole('button', { name: 'Open file', exact: true })
  await expect(open).toBeVisible()
  await expect(page.locator('.cm-tooltip')).toContainText('lib/greeting.ts')
  await open.click()
  await expect(page.getByTestId('worker-editor-heading')).toContainText('lib/greeting.ts')
})

test('SDK module paths and symbols open real read-only declarations while keeping the unsaved source', async ({ page }) => {
  await page.goto(URL)
  await expect(page.getByTestId('worker-language-status')).toContainText('TypeScript ready', { timeout: 20_000 })
  const source = "import { openBunDocumentStore } from '@evumi/berth/documents/bun'\nexport const GET = () => ({ keep: 'unsaved draft' })\n"
  await replaceCode(page, source)
  const sdk = page.locator('.cm-line').getByText("'@evumi/berth/documents/bun'", { exact: true })
  await sdk.hover()
  await expect(page.getByRole('button', { name: 'Open file', exact: true })).toBeVisible()
  await sdk.click({ modifiers: ['Meta'] })
  const dialog = page.getByRole('dialog')
  await expect(dialog).toContainText('@evumi/berth/documents/bun.d.ts')
  await expect(dialog).toContainText('openBunDocumentStore(filename: string): Promise<OwnedDocumentStore>')
  await expect(dialog).toContainText('read only')
  await expect(dialog.locator('textarea, input, [contenteditable="true"]')).toHaveCount(0)
  await expect(dialog.getByRole('button', { name: 'Save', exact: true })).toHaveCount(0)
  await dialog.getByRole('button', { name: 'Back to source', exact: true }).click()
  await expect(page.getByTestId('worker-editor-heading')).toContainText('functions/hello.ts')
  await expect(editor(page)).toContainText('unsaved draft')
  const importLine = page.locator('.cm-line').filter({ hasText: "import { openBunDocumentStore } from" })
  const position = await importLine.evaluate((line) => {
    const walker = document.createTreeWalker(line, NodeFilter.SHOW_TEXT)
    while (walker.nextNode()) {
      const node = walker.currentNode
      const start = node.textContent?.indexOf('openBunDocumentStore') ?? -1
      if (start < 0) continue
      const range = document.createRange(); range.setStart(node, start); range.setEnd(node, start + 'openBunDocumentStore'.length)
      const bounds = range.getBoundingClientRect(); const parent = line.getBoundingClientRect()
      return { x: bounds.x - parent.x + bounds.width / 2, y: bounds.y - parent.y + bounds.height / 2 }
    }
    throw new Error('SDK import symbol is not rendered')
  })
  await importLine.click({ position, modifiers: ['Control'] })
  await expect(dialog).toContainText('openBunDocumentStore(filename: string)')
  await dialog.getByRole('button', { name: 'Back to source', exact: true }).click()
  await expect(editor(page)).toContainText('unsaved draft')
  const writes = await page.evaluate(() => (window as any).__berthMock.requests.filter((request: { method: string }) => request.method === 'PUT'))
  expect(writes).toHaveLength(0)
  await replaceCode(page, "import { z } from 'zod'\nexport const GET = () => z.string()")
  await expect(page.locator('.cm-lintRange-error')).toBeVisible()
  await page.locator('.cm-line').getByText("'zod'", { exact: true }).hover()
  await expect(page.locator('.cm-tooltip-lint')).toContainText("Cannot find module 'zod'")
  await expect(page.getByRole('button', { name: 'Open file', exact: true })).toHaveCount(0)
  await page.locator('.cm-line').getByText("'zod'", { exact: true }).click({ modifiers: ['Meta'] })
  await expect(dialog).toHaveCount(0)
})

for (const scheme of ['light', 'dark'] as const) {
  test(`Highlights renders quoted multiline property types safely in ${scheme} mode`, async ({ page }) => {
    await page.addInitScript((theme) => localStorage.setItem('berth_theme', theme), scheme)
    await page.goto(URL)
    await expect(page.getByTestId('worker-language-status')).toContainText('TypeScript ready', { timeout: 20_000 })
    await replaceCode(page, '\n\n\n\n\n\nconst rules = {"eventJson.markers.responseBuiltAt": {$exists: true}}\nexport { rules }\n')
    const property = page.locator('.cm-line').getByText('"eventJson.markers.responseBuiltAt"', { exact: true })
    await property.hover()
    const signature = page.locator('.cm-tooltip-hover .worker-language-signature')
    await expect(signature).toHaveAttribute('data-highlighter', 'highlights')
    expect(await signature.textContent()).toBe('(property) "eventJson.markers.responseBuiltAt": {\n    $exists: boolean;\n}')
    await expect(signature).toHaveCSS('white-space', 'pre')
    const exists = signature.getByText('$exists', { exact: true })
    const keyword = signature.getByText('boolean', { exact: true })
    await expect(exists).toHaveAttribute('style', /var\(--hl-key\)/)
    await expect(keyword).toHaveAttribute('style', /var\(--hl-keyword\)/)
    expect(await keyword.evaluate((node) => getComputedStyle(node).color)).not.toBe(await signature.evaluate((node) => getComputedStyle(node).color))
    await expect(page.locator('.cm-tooltip-hover')).toHaveCSS('border-radius', '6px')
    await expect(page.locator('.worker-language-documentation')).toHaveCount(0)
    await page.getByTestId('worker-editor-content').screenshot({ path: `test-results/worker-type-hover-${scheme}.png` })
    await replaceCode(page, 'const rules = {\n/** Response timestamp <img src=x onerror=alert(1)>. */\n"eventJson.markers.responseBuiltAt": {$exists: true}\n}\nexport { rules }\n')
    await property.hover()
    const documentation = page.locator('.worker-language-documentation')
    await expect(documentation).toContainText('Response timestamp <img src=x onerror=alert(1)>.')
    await expect(documentation).toHaveCSS('border-top-width', '1px')
    await expect(page.locator('.cm-tooltip-hover img')).toHaveCount(0)
  })
}

test('the production compiler Worker starts without eval and reports local analysis timings', async ({ page }) => {
  const assets = 'dist/client/assets'
  const worker = existsSync(assets) ? readdirSync(assets).find((name) => /^language\.worker-.*\.js$/.test(name)) : undefined
  test.skip(!worker, 'Build the web app first to measure the production compiler Worker')
  const csp = "default-src 'self'; script-src 'self'; worker-src 'self'; connect-src 'self'"
  await page.route('**/__language-csp-test', (route) => route.fulfill({ contentType: 'text/html', headers: { 'content-security-policy': csp }, body: '<!doctype html><title>Compiler Worker test</title>' }))
  const builtFiles = new Set(readdirSync(assets))
  await page.context().route('**/assets/*', async route => {
    const name = new globalThis.URL(route.request().url()).pathname.split('/').at(-1)!
    if (!builtFiles.has(name)) return route.continue()
    await route.fulfill({ body: readFileSync(`${assets}/${name}`), contentType: name.endsWith('.json') ? 'application/json' : 'text/javascript', headers: { 'content-security-policy': csp } })
  })
  await page.goto('/__language-csp-test')
  const timings = await page.evaluate(async (path) => {
    const started = performance.now()
    const worker = new Worker(path, { type: 'module' })
    const pending = new Map<number, (value: any) => void>()
    await new Promise<void>((resolve, reject) => {
      const timeout = setTimeout(() => reject(new Error('Worker startup timeout')), 15_000)
      worker.onmessage = ({ data }) => {
        if (data.ready) { clearTimeout(timeout); resolve() }
        else if (data.failed) { clearTimeout(timeout); reject(new Error('Worker startup failed')) }
        else pending.get(data.id)?.(data)
      }
      worker.onerror = (error) => { clearTimeout(timeout); reject(error) }
    })
    const cold = performance.now() - started
    let sequence = 0
    const call = (operation: string, content: string, revision: number, update: boolean) => new Promise<number>((resolve, reject) => {
      const id = ++sequence; const begin = performance.now()
      const timeout = setTimeout(() => reject(new Error('Analysis timeout')), 8000)
      pending.set(id, (data) => { clearTimeout(timeout); if (data.error) reject(new Error('Analysis failed')); else resolve(performance.now() - begin) })
      worker.postMessage({ id, revision, operation, path: 'functions/main.ts', position: content.length, ...(update ? { project: { files: [{ path: 'functions/main.ts', content }], dependencies: {} } } : {}) })
    })
    const source = "import type { FunctionContext } from '@evumi/berth/worker'\nexport function GET(ctx: FunctionContext) { return ctx.query.get('name') }\n"
    const firstDiagnostics = await call('diagnostics', source, 1, true)
    const editDiagnostics = await call('diagnostics', source.replace("'name'", "'updated'"), 2, true)
    const completionSource = source + 'Bun.'
    const completion = await call('completions', completionSource, 3, true)
    worker.terminate()
    return { cold, firstDiagnostics, editDiagnostics, completion }
  }, `/assets/${worker!}`)
  console.log('Worker language timings (ms)', JSON.stringify(timings))
  expect(timings.cold).toBeLessThan(15_000)
  expect(timings.firstDiagnostics).toBeLessThan(8_000)
})

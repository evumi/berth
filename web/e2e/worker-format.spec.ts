import { expect, test, type Page } from '@playwright/test'

const URL = '/o/org_harbor/projects/prj_shop/functions'
const editor = (page: Page) => page.getByTestId('worker-code-editor')
const saves = (page: Page) => page.evaluate(() => (window as any).__berthMock.requests.filter((request: any) => request.method === 'PUT' && request.path.endsWith('/worker')))

test.use({ viewport: { width: 1440, height: 1000 } })

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => { localStorage.setItem('berth_lang', 'en'); localStorage.setItem('berth_theme', 'light') })
})

test('formatted initial source stays editable and clean; undo and whole-project saves retain untouched original files', async ({ page }) => {
  await page.goto(`${URL}?worker=ready`)
  await expect(editor(page)).toBeVisible()
  await expect(editor(page)).toHaveAttribute('contenteditable', 'true')
  const original = await page.evaluate(async () => { const module = '/src/lib/worker.ts'; return (await import(module)).workerApi.get('org_harbor', 'prj_shop') })
  const displayed = await editor(page).innerText()
  expect(displayed).toContain("message: 'Hello from Berth'")
  expect(original.files[0].content).toContain('message: "Hello from Berth"')
  await expect(page.getByRole('button', { name: 'Save', exact: true })).toBeDisabled()
  expect(await saves(page)).toHaveLength(0)
  await page.getByRole('button', { name: 'lib/greeting.ts', exact: true }).click()
  await page.getByRole('button', { name: 'functions/hello.ts', exact: true }).click()
  await expect(page.getByRole('button', { name: 'Save', exact: true })).toBeDisabled()
  await editor(page).click()
  await page.keyboard.press('ControlOrMeta+End')
  await page.keyboard.insertText('\n// local edit\n')
  await expect(page.getByRole('button', { name: 'Save', exact: true })).toBeEnabled()
  await page.keyboard.press('ControlOrMeta+z')
  await expect(page.getByRole('button', { name: 'Save', exact: true })).toBeDisabled()
  expect(await saves(page)).toHaveLength(0)
  await page.keyboard.press('ControlOrMeta+Shift+z')
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  await expect(page.getByRole('button', { name: 'Save', exact: true })).toBeDisabled()
  await expect.poll(() => saves(page)).toHaveLength(1)
  const writes = await saves(page)
  expect(writes).toHaveLength(1)
  expect(writes[0].body.files.find((f: any) => f.path === 'lib/greeting.ts').content).toBe(original.files.find((f: any) => f.path === 'lib/greeting.ts').content)
  expect(writes[0].body.files.find((f: any) => f.path === 'functions/hello.ts').content).toContain('// local edit')
  await page.getByRole('link', { name: 'Back to project', exact: true }).click()
  await page.goBack()
  await expect(editor(page)).toContainText('// local edit')
  await expect(page.getByRole('button', { name: 'Save', exact: true })).toBeDisabled()
  expect(await saves(page)).toHaveLength(1)
})

test('TanStack TSX opens expanded without edits and switching template files never saves', async ({ page }) => {
  await page.goto(`${URL}?worker=app`)
  await expect(editor(page)).toBeVisible()
  const original = await page.evaluate(async () => { const module = '/src/lib/worker.ts'; return (await import(module)).workerApi.get('org_harbor', 'prj_shop') })
  await page.getByRole('button', { name: 'routes', exact: true }).click()
  await page.getByRole('button', { name: 'src/routes/index.tsx', exact: true }).click()
  await expect(editor(page)).toHaveAttribute('contenteditable', 'true')
  const displayed = await editor(page).innerText()
  expect(displayed).toContain('<article key={post.id}>\n')
  await page.screenshot({ path: 'screenshots/prettier-local-tanstack.png', fullPage: true })
  expect(original.files.find((f: any) => f.path === 'src/routes/index.tsx').content).toContain('<article key={post.id}><h2>')
  for (const path of ['package.json', 'README.md', 'src/styles.css', 'tsconfig.json', 'src/routes/index.tsx']) {
    await page.getByRole('button', { name: path, exact: true }).click()
    await expect(editor(page)).toHaveAttribute('contenteditable', 'true')
    await expect(page.getByRole('button', { name: 'Save', exact: true })).toBeDisabled()
  }
  expect(await saves(page)).toHaveLength(0)
  await page.reload()
  await expect(editor(page)).toBeVisible()
  await expect(page.getByRole('button', { name: 'Save', exact: true })).toBeDisabled()
  expect(await saves(page)).toHaveLength(0)
})

test('mixed TanStack files use their own parsers without changing saved bytes until an actual edit', async ({ page }) => {
  await page.goto(`${URL}?worker=app-format`)
  await expect(editor(page)).toBeVisible({ timeout: 20_000 })
  const original = await page.evaluate(async () => { const module = '/src/lib/worker.ts'; return (await import(module)).workerApi.get('org_harbor', 'prj_shop') })
  const samples = [
    ['package.json', '"name": "format-fixture"'],
    ['numbers.json', '"large": 9007199254740993'],
    ['tsconfig.json', '/* keep config comment */'],
    ['settings.jsonc', '// keep comment'],
    ['src/styles.css', '  color: red;'],
    ['theme.scss', '  &:hover {'],
    ['index.html', '  <h1>Title</h1>'],
    ['README.md', '# Title\n'],
    ['config.yaml', 'items: [first, second]'],
  ] as const
  for (const [path, expected] of samples) {
    await page.getByRole('button', { name: path, exact: true }).click()
    await expect(editor(page)).toHaveAttribute('contenteditable', 'true')
    const displayed = await editor(page).innerText()
    expect(displayed).toContain(expected)
    expect(displayed.trim()).not.toBe(original.files.find((file: any) => file.path === path).content.trim())
    await expect(page.getByRole('button', { name: 'Save', exact: true })).toBeDisabled()
  }
  await page.getByRole('button', { name: 'invalid.json', exact: true }).click()
  expect((await editor(page).innerText()).trim()).toBe('{"broken":}')
  await expect(editor(page)).toHaveAttribute('contenteditable', 'true')
  expect(await saves(page)).toHaveLength(0)
  await page.getByRole('button', { name: 'src/styles.css', exact: true }).click()
  await page.screenshot({ path: 'screenshots/prettier-local-mixed-formats.png', fullPage: true })
  await editor(page).click()
  await page.keyboard.press('ControlOrMeta+End')
  await page.keyboard.insertText('\n/* actual edit */\n')
  await expect(page.getByRole('button', { name: 'Save', exact: true })).toBeEnabled()
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  await expect.poll(() => saves(page)).toHaveLength(1)
  const [saved] = await saves(page)
  for (const file of original.files) {
    const sent = saved.body.files.find((candidate: any) => candidate.path === file.path)
    if (file.path === 'src/styles.css') expect(sent.content).toContain('/* actual edit */')
    else expect(sent.content).toBe(file.content)
  }
  await expect(page.getByRole('button', { name: 'Save', exact: true })).toBeDisabled()
})

test('restoring a historical version equal to the formatted display saves its exact bytes', async ({ page }) => {
  await page.goto(`${URL}?worker=format-restore`)
  await expect(editor(page)).toBeVisible()
  const initiallyDisplayed = await editor(page).innerText()
  const original = await page.evaluate(async () => { const module = '/src/lib/worker.ts'; return (await import(module)).workerApi.get('org_harbor', 'prj_shop') })
  expect(initiallyDisplayed.trim()).toBe('export const GET = () => ({ ok: true })')
  expect(original.files[0].content).toBe('export const GET=()=>({ok:true})')
  await expect(page.getByRole('button', { name: 'Save', exact: true })).toBeDisabled()
  await page.getByRole('tab', { name: 'Saved versions', exact: true }).click()
  await page.locator(`[data-worker-revision="${'a'.repeat(64)}"]`).getByRole('button', { name: 'Load into editor', exact: true }).click()
  await expect(editor(page)).toHaveText(initiallyDisplayed)
  await expect(page.getByRole('button', { name: 'Save', exact: true })).toBeEnabled()
  expect(await saves(page)).toHaveLength(0)
  await editor(page).click()
  await page.keyboard.press('ControlOrMeta+End')
  await page.keyboard.insertText('\n// edited historical version\n')
  await page.keyboard.press('ControlOrMeta+z')
  await expect(page.getByRole('button', { name: 'Save', exact: true })).toBeEnabled()
  await page.keyboard.press('ControlOrMeta+z')
  await expect(editor(page)).toHaveText(initiallyDisplayed)
  await expect(page.getByRole('button', { name: 'Save', exact: true })).toBeDisabled()
  await page.keyboard.press('ControlOrMeta+Shift+z')
  await expect(page.getByRole('button', { name: 'Save', exact: true })).toBeEnabled()
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  await expect.poll(() => saves(page)).toHaveLength(1)
  const [saved] = await saves(page)
  expect(saved.body.files[0].content).toBe('export const GET = () => ({ ok: true })\n')
  expect(saved.body.files[1]).toEqual(original.files[1])
  await expect(page.getByRole('button', { name: 'Save', exact: true })).toBeDisabled()
  await editor(page).click()
  await page.keyboard.press('ControlOrMeta+z')
  await expect(page.getByRole('button', { name: 'Save', exact: true })).toBeEnabled()
  await page.keyboard.press('ControlOrMeta+Shift+z')
  await expect(page.getByRole('button', { name: 'Save', exact: true })).toBeDisabled()
})

test('a stalled formatter falls back quickly and a late response cannot overwrite editing', async ({ page }) => {
  await page.addInitScript(() => {
    const NativeWorker = window.Worker
    window.Worker = class {
      onmessage: ((event: MessageEvent) => void) | null = null
      onerror: Worker['onerror'] = null
      onmessageerror: Worker['onmessageerror'] = null
      constructor(url: string | URL, options?: WorkerOptions) {
        if (options?.name !== 'berth-format') return new NativeWorker(url, options)
        ;(window as any).__formatStarted = performance.now()
      }
      postMessage(request: any) {
        const listener = this.onmessage
        ;(window as any).__lateFormat = () => listener?.({ data: { id: request.id, files: request.files.map((file: any) => ({ ...file, content: 'late formatter overwrite' })) } } as MessageEvent)
      }
      terminate() { (window as any).__formatTerminated = true }
    } as unknown as typeof Worker
  })
  await page.goto(`${URL}?worker=ready`)
  await expect.poll(() => page.evaluate(() => (window as any).__formatStarted)).toBeTruthy()
  await expect(editor(page)).toBeVisible({ timeout: 3_000 })
  expect(await page.evaluate(() => performance.now() - (window as any).__formatStarted)).toBeLessThan(3_000)
  expect(await page.evaluate(() => (window as any).__formatTerminated)).toBe(true)
  await expect(editor(page)).toHaveAttribute('contenteditable', 'true')
  await expect(editor(page)).toContainText('message: "Hello from Berth"')
  await editor(page).click()
  await page.keyboard.press('ControlOrMeta+End')
  await page.keyboard.insertText('\n// keep this edit\n')
  await page.evaluate(() => (window as any).__lateFormat())
  await expect(editor(page)).toContainText('// keep this edit')
  await expect(editor(page)).not.toContainText('late formatter overwrite')
  await expect(page.getByRole('button', { name: 'Save', exact: true })).toBeEnabled()
  expect(await saves(page)).toHaveLength(0)
})

async function rename(page: Page, path: string) {
  await page.getByRole('button', { name: 'Rename file', exact: true }).click()
  await page.getByRole('textbox', { name: 'File path', exact: true }).fill(path)
  await page.getByRole('button', { name: 'Confirm', exact: true }).click()
}

test('rename round trips remain clean and pure renames save raw bytes while edits save new text', async ({ page }) => {
  await page.goto(`${URL}?worker=ready`)
  await expect(editor(page)).toBeVisible()
  const original = await page.evaluate(async () => { const module = '/src/lib/worker.ts'; return (await import(module)).workerApi.get('org_harbor', 'prj_shop') })
  const save = page.getByRole('button', { name: 'Save', exact: true })
  await rename(page, 'functions/renamed.ts')
  await expect(save).toBeEnabled()
  await rename(page, 'functions/hello.ts')
  await expect(save).toBeDisabled()
  await rename(page, 'functions/renamed.ts')
  await save.click()
  await expect(save).toBeDisabled()
  await expect.poll(() => saves(page)).toHaveLength(1)
  const [renamed] = await saves(page)
  expect(renamed.body.files.find((file: any) => file.path === 'functions/renamed.ts').content).toBe(original.files[0].content)
  await rename(page, 'functions/edited.ts')
  await editor(page).click()
  await page.keyboard.press('ControlOrMeta+End')
  await page.keyboard.insertText('\n// renamed and edited\n')
  await save.click()
  await expect(save).toBeDisabled()
  await expect.poll(() => saves(page)).toHaveLength(2)
  const writes = await saves(page)
  expect(writes).toHaveLength(2)
  expect(writes[1].body.files.find((file: any) => file.path === 'functions/edited.ts').content).toContain('// renamed and edited')
  expect(writes[1].body.files.find((file: any) => file.path === 'lib/greeting.ts')).toEqual(original.files[1])
})

test('undo a text-changing restore recovers prior edits and then their clean provenance', async ({ page }) => {
  await page.goto(`${URL}?worker=format-restore`)
  await expect(editor(page)).toBeVisible()
  const initial = await editor(page).innerText()
  const save = page.getByRole('button', { name: 'Save', exact: true })
  await editor(page).click()
  await page.keyboard.press('ControlOrMeta+End')
  await page.keyboard.insertText('\n// before restore\n')
  await page.getByRole('tab', { name: 'Saved versions', exact: true }).click()
  await page.locator(`[data-worker-revision="${'a'.repeat(64)}"]`).getByRole('button', { name: 'Load into editor', exact: true }).click()
  await page.getByRole('button', { name: 'Confirm', exact: true }).click()
  await expect(editor(page)).toHaveText(initial)
  await editor(page).click()
  await page.keyboard.press('ControlOrMeta+z')
  await expect(editor(page)).toContainText('// before restore')
  await expect(save).toBeEnabled()
  await page.keyboard.press('ControlOrMeta+z')
  await expect(editor(page)).toHaveText(initial)
  await expect(save).toBeDisabled()
  expect(await saves(page)).toHaveLength(0)
})

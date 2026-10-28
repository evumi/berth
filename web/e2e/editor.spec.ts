import { test, expect, type Page } from '@playwright/test'
import { zh } from '../src/i18n/zh'

// The code editor (components/code-editor.tsx), the diff view and the variables page's raw
// (.env) mode, against the mock backend. No screenshots.

const ORG = '/o/org_harbor'
const MASK = '••••'

type MockReq = { method: string; path: string; body: any }
const requests = (page: Page) => page.evaluate(() => (window as any).__berthMock.requests as MockReq[])
const writes = async (page: Page, method: string, path: RegExp) => (await requests(page)).filter((r) => r.method === method && path.test(r.path))

test.use({ viewport: { width: 1440, height: 900 } })

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => {
    localStorage.setItem('berth_theme', 'light')
    localStorage.setItem('berth_lang', 'zh')
  })
})

/** Puts the caret at `offset` in a textarea. */
const caret = (page: Page, testId: string, offset: number) =>
  page.getByTestId(testId).evaluate((el, o) => {
    const ta = el as HTMLTextAreaElement
    ta.focus()
    ta.setSelectionRange(o, o)
  }, offset)

test('config editor: Enter keeps indentation, brackets and quotes pair, Tab indents, Esc then Tab leaves', async ({ page }) => {
  await page.goto(`${ORG}/projects/prj_shop/config`)
  const editor = page.getByTestId('config-editor')
  await editor.fill('{}')
  await caret(page, 'config-editor', 1)
  await page.keyboard.press('Enter')
  await expect(editor).toHaveValue('{\n  \n}')
  await page.keyboard.type('"site": {')
  await expect(editor).toHaveValue('{\n  "site": {}\n}')
  await page.keyboard.press('Enter')
  await page.keyboard.type('"name": "Shop"')
  await expect(editor).toHaveValue('{\n  "site": {\n    "name": "Shop"\n  }\n}')

  // Tab and Shift-Tab on the caret line; the browser's undo still works after an edit.
  await caret(page, 'config-editor', '{\n  "site": {\n'.length)
  await page.keyboard.press('Tab')
  await expect(editor).toHaveValue('{\n  "site": {\n      "name": "Shop"\n  }\n}')
  await page.keyboard.press('Shift+Tab')
  await page.keyboard.press('Shift+Tab')
  await expect(editor).toHaveValue('{\n  "site": {\n  "name": "Shop"\n  }\n}')
  await page.keyboard.press('ControlOrMeta+z')
  await expect(editor).toHaveValue('{\n  "site": {\n    "name": "Shop"\n  }\n}')

  // Highlighting arrived from the WebAssembly engine: the keys carry the key colour.
  const layer = page.locator('[data-code-language="json"]').first()
  await expect(layer.locator('span[style*="--hl-key"]', { hasText: '"name"' })).toBeVisible()
  await expect(layer.locator('span[style*="--hl-string"]', { hasText: '"Shop"' })).toBeVisible()

  // No keyboard trap: Esc hands Tab back to the page.
  await editor.focus()
  await page.keyboard.press('Escape')
  await page.keyboard.press('Tab')
  await expect(editor).not.toBeFocused()
  await expect(editor).toHaveValue('{\n  "site": {\n    "name": "Shop"\n  }\n}')
})

test('config editor: a JSON error marks its line and blocks the review', async ({ page }) => {
  await page.goto(`${ORG}/projects/prj_shop/config`)
  const editor = page.getByTestId('config-editor')
  await editor.fill('{\n  "a": 1,\n  "b" 2\n}')
  await expect(page.getByTestId('config-problem')).toContainText(zh.editor.line(3))
  await expect(editor).toHaveAttribute('aria-invalid', 'true')
  // The gutter number of line 3 carries the marker (and the message as its title).
  const marked = page.locator('[data-code-language="json"] [title]').filter({ hasText: /^3$/ })
  await expect(marked).toHaveCount(1)
  await expect(marked).toHaveClass(/text-danger-fg/)
  await expect(page.getByRole('button', { name: zh.config.review })).toBeDisabled()

  await editor.fill('{\n  "a": 1,\n  "b": 2\n}')
  await expect(page.getByTestId('config-problem')).toHaveCount(0)
  await expect(editor).not.toHaveAttribute('aria-invalid', 'true')
  await expect(page.getByRole('button', { name: zh.config.review })).toBeEnabled()
})

test('config review: the diff view renders side by side, highlighted', async ({ page }) => {
  await page.goto(`${ORG}/projects/prj_shop/config`)
  const editor = page.getByTestId('config-editor')
  const doc = JSON.parse(await editor.inputValue())
  doc.e2e_flag = { enabled: true }
  await editor.fill(JSON.stringify(doc, null, 2))
  await page.getByRole('button', { name: zh.config.review }).click()
  const diff = page.getByRole('dialog').getByTestId('config-diff')
  await expect(diff).toHaveAttribute('data-layout', 'split')
  // @pierre/diffs renders into a shadow root; Playwright's locators pierce it.
  await expect(diff.locator('diffs-container')).toHaveCount(1)
  await expect(diff).toContainText('"e2e_flag"')
  await expect(diff.locator('[data-line-type="change-addition"]').first()).toBeVisible()
  // Same engine and theme as the editor: token colours are the --hl-* variables.
  await expect(diff.locator('span[style*="--hl-key"]', { hasText: '"e2e_flag"' }).first()).toBeVisible()
  // Counts by kind and the changed JSON paths beside the diff.
  const dlg = page.getByRole('dialog')
  await expect(dlg.getByTestId('config-diff-summary')).toHaveText(zh.editor.diffAdded(1))
  await expect(dlg.getByTestId('config-diff-paths').getByRole('listitem')).toHaveCount(1)
  await expect(dlg.getByTestId('config-diff-paths')).toContainText('/e2e_flag')
  await expect(dlg.getByTestId('config-diff-paths')).toContainText('{"enabled":true}')
  await expect(dlg.getByTestId('config-diff-counts')).toHaveText('-0+3')
  // Stacked and wrapped on request.
  await dlg.getByRole('radio', { name: zh.editor.stacked }).click()
  await expect(diff).toHaveAttribute('data-layout', 'unified')
  const wrap = dlg.getByRole('button', { name: zh.editor.wrap })
  await wrap.click()
  await expect(wrap).toHaveAttribute('aria-pressed', 'true')
  await expect(diff.locator('[data-overflow="wrap"]').first()).toBeAttached()
  await page.keyboard.press('Escape')

  // A saved version compares against the current one in the same view.
  await page.getByRole('tab', { name: zh.config.history, exact: true }).click()
  await page.getByTestId('config-history').getByRole('listitem').filter({ hasText: zh.config.versionLabel(2) }).getByRole('button', { name: zh.config.view }).click()
  const dialog = page.getByRole('dialog')
  await expect(dialog.getByTestId('config-version')).toBeVisible()
  await dialog.getByRole('radio', { name: /对比/ }).click()
  await expect(dialog.getByTestId('config-version-diff').locator('diffs-container')).toHaveCount(1)
  await expect(dialog.getByTestId('config-version-diff').locator('[data-line-type]').first()).toBeVisible()
})

test('variables raw mode: paste a .env, see per-line errors, review, apply', async ({ page }) => {
  await page.goto(`${ORG}/services/svc_web/variables`)
  await page.getByRole('radio', { name: zh.variables.modeRaw }).click()
  const editor = page.getByTestId('variables-raw')
  await expect(editor).toHaveValue(`NEXT_PUBLIC_SITE_URL=${MASK}.com\nSENTRY_AUTH_TOKEN=${MASK}f00d\nSESSION_SECRET=${MASK}Zk3P\n`)
  // Shared variables live in the other scope.
  await expect(editor).not.toHaveValue(/DATABASE_URL/)

  // Replace one value, delete one line, then paste a .env at the end (with one bad line).
  const typed = 'new-session-secret-value'
  await editor.fill(`SENTRY_AUTH_TOKEN=${MASK}f00d\nSESSION_SECRET=${typed}\n`)
  await caret(page, 'variables-raw', (await editor.inputValue()).length)
  await page.keyboard.insertText('# pasted\nexport NEW_KEY="hello\\nworld"\nBERTH_TOKEN=x\n')
  const markers = page.getByTestId('variables-raw-markers')
  await expect(markers).toContainText(zh.editor.line(5))
  await expect(markers).toContainText(zh.variables.rawErr.reserved('BERTH_TOKEN'))
  await expect(page.getByRole('button', { name: zh.variables.rawReview })).toBeDisabled()

  await editor.fill(`SENTRY_AUTH_TOKEN=${MASK}f00d\nSESSION_SECRET=${typed}\n# pasted\nexport NEW_KEY="hello\\nworld"\n`)
  await expect(markers).toHaveCount(0)
  await expect(page.getByTestId('variables-raw-status')).toHaveText(zh.variables.rawSummary(1, 1, 1))
  await page.getByRole('button', { name: zh.variables.rawReview }).click()

  const dialog = page.getByRole('dialog')
  const review = dialog.getByTestId('variables-raw-review')
  await expect(review).toContainText('NEW_KEY')
  await expect(review).toContainText('SESSION_SECRET')
  await expect(review).toContainText('NEXT_PUBLIC_SITE_URL')
  await expect(dialog).not.toContainText(typed)
  // Deleting needs an explicit confirmation.
  const apply = dialog.getByRole('button', { name: zh.variables.apply(3) })
  await expect(apply).toBeDisabled()
  await dialog.getByRole('checkbox', { name: zh.variables.reviewConfirmRemove(1) }).check()
  await apply.click()
  await expect(page.getByText(zh.variables.applyOk(3))).toBeVisible()

  const puts = await writes(page, 'PUT', /\/environments\/env_shop_prod\/variables$/)
  expect(puts.map((p) => p.body.items)).toEqual([
    [
      { key: 'NEW_KEY', value: 'hello\nworld', service_id: 'svc_web', build_time: false },
      { key: 'SESSION_SECRET', value: typed, service_id: 'svc_web', build_time: false },
    ],
  ])
  const dels = await writes(page, 'DELETE', /\/variables\/[^/]+$/)
  expect(dels).toHaveLength(1)

  // Back to the server's state, masked; what was typed is gone from the page.
  await expect(editor).toHaveValue(`NEW_KEY=${MASK}orld\nSENTRY_AUTH_TOKEN=${MASK}f00d\nSESSION_SECRET=${MASK}alue\n`)
  expect(await page.content()).not.toContain(typed)
  expect(await page.content()).not.toContain('hello\nworld')
})

test('variables raw mode: a stored value is never revealed, and copy holds masked values only', async ({ page, context }) => {
  await context.grantPermissions(['clipboard-read', 'clipboard-write'])
  await page.goto(`${ORG}/services/svc_web/variables`)
  await page.getByRole('radio', { name: zh.variables.modeRaw }).click()
  const editor = page.getByTestId('variables-raw')
  await expect(editor).toHaveValue(/SESSION_SECRET=••••Zk3P/)
  // Editing the placeholder partly is an error, not a value.
  await editor.fill(`NEXT_PUBLIC_SITE_URL=${MASK}.com\nSENTRY_AUTH_TOKEN=${MASK}f00\nSESSION_SECRET=${MASK}Zk3P\n`)
  await expect(page.getByTestId('variables-raw-markers')).toContainText(zh.variables.rawErr.maskEdited('SENTRY_AUTH_TOKEN'))

  const secret = 'sk_live_TYPED_SECRET_123456'
  await editor.fill(`NEXT_PUBLIC_SITE_URL=${MASK}.com\nSENTRY_AUTH_TOKEN=${MASK}f00d\nSESSION_SECRET=${MASK}Zk3P\nSTRIPE_KEY=${secret}\n`)
  await page.getByRole('button', { name: zh.variables.rawCopy }).click()
  await expect.poll(() => page.evaluate(() => navigator.clipboard.readText())).not.toBe('')
  const copied = await page.evaluate(() => navigator.clipboard.readText())
  expect(copied).toBe(`NEXT_PUBLIC_SITE_URL=${MASK}.com\nSENTRY_AUTH_TOKEN=${MASK}f00d\nSESSION_SECRET=${MASK}Zk3P\nSTRIPE_KEY=${MASK}\n`)
  expect(copied).not.toContain(secret)

  // The variables API never sent a value to begin with.
  const gets = await page.evaluate(() => (window as any).__berthMock.gets as string[])
  expect(gets.some((g) => g.includes('/variables'))).toBe(true)
  // Leaving raw mode with changes asks first; discarding drops the typed value.
  await page.getByRole('radio', { name: zh.variables.modeTable }).click()
  await page.getByRole('alertdialog').or(page.getByRole('dialog')).getByRole('button', { name: zh.variables.discardConfirm }).click()
  await expect(page.getByRole('radio', { name: zh.variables.modeTable })).toHaveAttribute('aria-checked', 'true')
  expect(await page.content()).not.toContain(secret)
})

test('kv editor: JSON values are highlighted, and the first Esc releases Tab instead of closing the dialog', async ({ page }) => {
  await page.goto(`${ORG}/projects/prj_shop/kv`)
  await page.getByRole('button', { name: zh.kv.add }).first().click()
  const dialog = page.getByRole('dialog')
  await dialog.locator('#kv-key').fill('settings:e2e')
  const value = dialog.getByTestId('kv-value')
  await value.fill('{"theme": "dark", "beta": true}')
  await expect(dialog.locator('[data-code-language="json"]')).toHaveCount(1)
  await expect(dialog.locator('span[style*="--hl-key"]', { hasText: '"theme"' })).toBeVisible()
  await value.fill('plain text')
  await expect(dialog.locator('[data-code-language="plain"]')).toHaveCount(1)

  await value.focus()
  await page.keyboard.press('Escape')
  await expect(dialog).toBeVisible()
  await expect(value).toHaveAttribute('data-code-editor', 'released')
  await page.keyboard.press('Tab')
  await expect(value).not.toBeFocused()
  await expect(dialog).toBeVisible()

  // Refocusing captures Tab again; two consecutive Esc presses still close the dialog.
  await value.focus()
  await page.keyboard.press('Escape')
  await expect(dialog).toBeVisible()
  await page.keyboard.press('Escape')
  await expect(dialog).toHaveCount(0)
})

test('code examples are highlighted in each language they are written in', async ({ page }) => {
  const hl = (testId: string, token: string, text: string) => page.getByTestId(testId).locator(`span[style*="--hl-${token}"]`, { hasText: text }).first()
  await page.goto(`${ORG}/projects/prj_shop/kv`)
  await page.getByRole('tab', { name: '连接', exact: true }).click()
  await expect(hl('kv-snippet', 'keyword', 'import')).toBeVisible() // javascript
  await page.getByTestId('kv-connect').getByRole('radio', { name: 'go-redis' }).click()
  await expect(hl('kv-snippet', 'string', '"BERTH_KV_URL"')).toBeVisible() // go
  await page.getByTestId('kv-connect').getByRole('radio', { name: 'Python' }).click()
  await expect(hl('kv-snippet', 'keyword', 'import')).toBeVisible() // python
  await expect(hl('kv-snippet', 'string', '"BERTH_KV_URL"')).toBeVisible()

  await page.goto(`${ORG}/projects/prj_shop/queues?view=docs`)
  await page.getByTestId('queue-usage').getByRole('radio', { name: 'curl' }).first().click()
  await expect(hl('queue-snippet', 'string', 'Content-Type')).toBeVisible() // bash

  await page.goto(`${ORG}/projects/prj_shop/cron?cron=on`)
  await page.getByRole('tab', { name: '文档', exact: true }).click()
  await expect(hl('cron-snippet', 'key', '"crons"')).toBeVisible() // json
})

test('compose import and command arguments use the code views', async ({ page }) => {
  await page.goto(`${ORG}/projects/prj_shop/compose`)
  const yaml = page.getByLabel('docker-compose.yml')
  await yaml.fill('services:\n  web:\n    image: nginx:1.27')
  await expect(page.locator('[data-code-language="yaml"] span[style*="--hl-key"]', { hasText: 'image' })).toBeVisible()

  await page.goto(`${ORG}/services/svc_worker/settings`)
  await expect(page.getByTestId('argv-preview')).toContainText(`$ sh -c 'npm run migrate && npm start'`)
  await expect(page.getByTestId('argv-preview').locator('span[style*="--hl-string"]')).toContainText('npm run migrate')
})

test('dotenv shares Highlights for exports, masked values and multiline strings', async ({ page }) => {
  await page.goto(`${ORG}/services/svc_web/variables`)
  await page.getByRole('radio', { name: zh.variables.modeRaw }).click()
  const editor = page.getByTestId('variables-raw')
  const doc = await editor.inputValue() + '# comment\nexport DISPLAY="first\nsecond"\n'
  await editor.fill(doc)
  const layer = page.locator('[data-code-language="dotenv"]')
  await expect(layer.locator('span[style*="--hl-comment"]', { hasText: '# comment' })).toBeVisible()
  await expect(layer.locator('span[style*="--hl-keyword"]', { hasText: 'export' })).toBeVisible()
  await expect(layer.locator('span[style*="--hl-string"]', { hasText: 'second' })).toBeVisible()
  await expect(editor).toHaveValue(doc)
  await expect(layer).toContainText(`SESSION_SECRET=${MASK}Zk3P`)
  await expect(page.getByTestId('variables-raw-markers')).toHaveCount(0)
})

test('release notes use explicit fenced languages and keep code inert', async ({ page }) => {
  await page.goto(`${ORG}/updates?admin=1`)
  const notes = page.getByTestId('release-notes')
  await expect(notes.locator('[data-code-block="typescript"] span[style*="--hl-keyword"]', { hasText: 'const' })).toBeVisible()
  await expect(notes.locator('[data-code-block="sql"] span[style*="--hl-keyword"]', { hasText: 'SELECT' })).toBeVisible()
  await expect(notes.locator('[data-code-block="typescript"] code')).toHaveText('const example: string = "<script>literal</script>"')
  const unknown = notes.locator('[data-code-block="text"]')
  await expect(unknown).toHaveText('literal <b>code</b>')
  await expect(unknown.locator('span[style]')).toHaveCount(0)
  await expect(notes.locator('script, b')).toHaveCount(0)
})

test('the shared Wasm engine preserves text for every panel language', async ({ page }) => {
  await page.goto(`${ORG}/projects/prj_shop/config`)
  const results = await page.evaluate(async () => {
    const path = '/src/lib/highlight/index.ts'
    const engine = await (await import(/* @vite-ignore */ path)).loadEngine()
    const samples = {
      json: '{"enabled":true}', yaml: 'enabled: true', bash: 'export NAME="first\nsecond"\nMASK=••••ab12 # comment',
      javascript: 'const enabled = true', typescript: 'const enabled: boolean = true', go: 'package main\nvar enabled = true',
      python: 'enabled = True', sql: 'SELECT name FROM services;', toml: '[app]\nenabled = true',
      html: '<div class="hello">Hello</div>', xml: '<message key="hello">Hello</message>', css: '.hello { color: red; }',
      dockerfile: 'FROM node:22\nRUN npm install',
    }
    return Object.entries(samples).map(([lang, code]) => {
      const tokens = engine.tokenize(lang, code)
      return { lang, original: code, rendered: tokens.map((line: { text: string }[]) => line.map((t) => t.text).join('')).join('\n'), styled: tokens.flat().some((t: { color?: string }) => t.color?.includes('--hl-')) }
    })
  })
  for (const result of results) {
    expect(result.rendered, result.lang).toBe(result.original)
    expect(result.styled, result.lang).toBe(true)
  }
})

test.describe('phone', () => {
  test.use({ viewport: { width: 390, height: 844 } })

  test('long lines scroll inside the editor, the page never scrolls sideways; diffs stack', async ({ page }) => {
    await page.goto(`${ORG}/projects/prj_shop/config`)
    const editor = page.getByTestId('config-editor')
    await editor.fill(JSON.stringify({ long_key: 'x'.repeat(400) }, null, 2))
    const overflow = await page.evaluate(() => document.scrollingElement!.scrollWidth - document.scrollingElement!.clientWidth)
    expect(overflow).toBeLessThanOrEqual(0)
    expect(await editor.evaluate((el) => el.scrollWidth > el.clientWidth)).toBe(true)
    await page.getByRole('button', { name: zh.config.review }).click()
    await expect(page.getByRole('dialog').getByTestId('config-diff')).toHaveAttribute('data-layout', 'unified')
  })

  test('variables raw mode fits the phone width', async ({ page }) => {
    await page.goto(`${ORG}/services/svc_web/variables`)
    await page.getByRole('radio', { name: zh.variables.modeRaw }).click()
    const editor = page.getByTestId('variables-raw')
    await editor.fill(`LONG_VALUE=${'v'.repeat(300)}\n`)
    await expect(page.getByTestId('variables-raw-status')).toHaveText(zh.variables.rawSummary(1, 0, 3))
    const overflow = await page.evaluate(() => document.scrollingElement!.scrollWidth - document.scrollingElement!.clientWidth)
    expect(overflow).toBeLessThanOrEqual(0)
    // The header (mode switch, actions) and the editor's buttons stay within the width.
    for (const name of [zh.variables.modeRaw, zh.variables.rawReview]) {
      const box = (await page.getByRole(name === zh.variables.modeRaw ? 'radio' : 'button', { name }).boundingBox())!
      expect(box.x).toBeGreaterThanOrEqual(0)
      expect(box.x + box.width).toBeLessThanOrEqual(390)
    }
  })
})

test('dark mode: highlight colours follow the theme tokens', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_theme', 'dark'))
  await page.goto(`${ORG}/projects/prj_shop/config`)
  await page.getByTestId('config-editor').fill('{"k": "v"}')
  const key = page.locator('[data-code-language="json"] span[style*="--hl-key"]', { hasText: '"k"' })
  await expect(key).toBeVisible()
  const str = page.locator('[data-code-language="json"] span[style*="--hl-string"]', { hasText: '"v"' })
  // --hl-string is --tty-4: #6fb1ff in dark mode.
  await expect(str).toHaveCSS('color', 'rgb(111, 177, 255)')
})

import { test, expect, type Page } from '@playwright/test'
import { zh } from '../src/i18n/zh'

// The variable editor prefills the current value through one audited reveal (AGENTS.md rule 3).

const ORG = '/o/org_harbor'
const WEB_VARS = `${ORG}/services/svc_web/variables`

test.use({ viewport: { width: 1440, height: 900 } })

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => {
    localStorage.setItem('berth_theme', 'light')
    localStorage.setItem('berth_lang', 'zh')
  })
})

type Req = { method: string; path: string; body: any }
const requests = (page: Page) => page.evaluate(() => (window as any).__berthMock.requests as Req[])
const reveals = async (page: Page) => (await requests(page)).filter((r) => r.method === 'POST' && /\/reveal$/.test(r.path)).map((r) => r.path)

/** Where else the value could hide: query/mutation caches and browser storage. */
const leaks = (page: Page, needle: string) =>
  page.evaluate((needle) => {
    const qc = (window as any).__berthQueryClient
    const queries = qc.getQueryCache().getAll().map((q: any) => q.state.data ?? null)
    const mutations = qc.getMutationCache().getAll().map((m: any) => [m.state.variables ?? null, m.state.data ?? null])
    const store = (s: Storage) => Object.keys(s).map((k) => s.getItem(k))
    return {
      queries: JSON.stringify(queries).includes(needle),
      mutations: JSON.stringify(mutations).includes(needle),
      storage: JSON.stringify([store(localStorage), store(sessionStorage)]).includes(needle),
    }
  }, needle)

const editButton = (page: Page, key: string) => page.getByRole('button', { name: zh.variables.editLabel(key) })

test('editing prefills the current value through one reveal, as visible plain text', async ({ page }) => {
  await page.goto(WEB_VARS)
  await editButton(page, 'SESSION_SECRET').click()
  const dialog = page.getByRole('dialog', { name: zh.variables.editTitle('SESSION_SECRET') })
  const value = dialog.getByRole('textbox', { name: zh.variables.valueOf('SESSION_SECRET') })
  await expect(value).toHaveValue('revealed-fixture-SESSION_SECRET')
  await expect(value).toBeFocused()
  // A plain, monospace, multi-line field that browsers neither fill, remember nor correct.
  await expect(value).toHaveJSProperty('tagName', 'TEXTAREA')
  await expect(value).toHaveClass(/font-mono/)
  for (const [k, v] of [['autocomplete', 'off'], ['autocorrect', 'off'], ['autocapitalize', 'off'], ['spellcheck', 'false'], ['data-1p-ignore', 'true'], ['data-lpignore', 'true']] as const)
    await expect(value).toHaveAttribute(k, v)
  await expect(dialog.getByText(zh.variables.prefillReady)).toBeVisible()
  expect(await reveals(page)).toEqual(['/orgs/org_harbor/environments/env_shop_prod/variables/var_session_secret_prod/reveal'])

  // Unchanged: nothing to save. Changed: saved with the variable's own scope.
  const save = dialog.getByRole('button', { name: zh.common.save, exact: true })
  await expect(save).toBeDisabled()
  await value.fill('line-1\nline-2')
  await save.click()
  await expect(dialog).toHaveCount(0)
  const put = (await requests(page)).filter((r) => r.method === 'PUT' && /\/variables$/.test(r.path))
  expect(put.map((r) => r.body)).toEqual([{ items: [{ key: 'SESSION_SECRET', value: 'line-1\nline-2', service_id: 'svc_web', build_time: false }] }])
  await expect.poll(() => leaks(page, 'revealed-fixture-SESSION_SECRET')).toEqual({ queries: false, mutations: false, storage: false })
  await expect.poll(() => leaks(page, 'line-1')).toEqual({ queries: false, mutations: false, storage: false })
})

test('closing drops the value, and reopening reveals again (nothing cached)', async ({ page }) => {
  await page.goto(WEB_VARS)
  await editButton(page, 'DATABASE_URL').click()
  const dialog = page.getByRole('dialog')
  await expect(dialog.getByRole('textbox', { name: zh.variables.valueOf('DATABASE_URL') })).toHaveValue('revealed-fixture-DATABASE_URL')
  await dialog.getByRole('button', { name: zh.common.cancel }).click()
  await expect(dialog).toHaveCount(0)
  // The list keeps its own masked view; the value is gone from the page and every cache.
  await expect(page.getByText('revealed-fixture-DATABASE_URL')).toHaveCount(0)
  await expect(page.getByTestId('saved-variable-var_database_url_prod').filter({ visible: true })).toContainText('••••a1b2')
  expect(await leaks(page, 'revealed-fixture-DATABASE_URL')).toEqual({ queries: false, mutations: false, storage: false })
  await editButton(page, 'DATABASE_URL').click()
  await expect(page.getByRole('dialog').getByRole('textbox')).toHaveValue('revealed-fixture-DATABASE_URL')
  expect(await reveals(page)).toHaveLength(2)
  // Escape closes it as well.
  await page.keyboard.press('Escape')
  await expect(page.getByRole('dialog')).toHaveCount(0)
  await expect(page.getByText('revealed-fixture-DATABASE_URL')).toHaveCount(0)
})

test('a variable that disappears while its editor is open takes the value with it', async ({ page }) => {
  await page.goto(WEB_VARS)
  await editButton(page, 'SESSION_SECRET').click()
  await expect(page.getByRole('dialog').getByRole('textbox')).toHaveValue('revealed-fixture-SESSION_SECRET')
  // Another member deletes it: the next list no longer has it, and the dialog goes.
  const key = ['org', 'org_harbor', 'env', 'env_shop_prod', 'variables']
  const saved = await page.evaluate((key) => {
    const qc = (window as any).__berthQueryClient
    const before = qc.getQueryData(key)
    qc.setQueryData(key, { ...before, items: before.items.filter((v: any) => v.key !== 'SESSION_SECRET') })
    return before
  }, key)
  await expect(page.getByRole('dialog')).toHaveCount(0)
  // Back in the list (undo, a refetch): the editor does not come back holding the old value.
  await page.evaluate(([key, saved]) => (window as any).__berthQueryClient.setQueryData(key, saved), [key, saved] as const)
  await expect(page.getByText('SESSION_SECRET', { exact: true }).first()).toBeVisible()
  await expect(page.getByRole('dialog')).toHaveCount(0)
  await expect(page.getByText('revealed-fixture-SESSION_SECRET')).toHaveCount(0)
})

for (const [mode, note] of [['limited', zh.variables.prefillRateLimited], ['fail', zh.variables.prefillFailed]] as const)
  test(`a ${mode} reveal opens the editor empty with a note; only a new value can be saved`, async ({ page }) => {
    await page.goto(`${WEB_VARS}?reveal=${mode}`)
    await editButton(page, 'SESSION_SECRET').click()
    const dialog = page.getByRole('dialog')
    const value = dialog.getByRole('textbox', { name: zh.variables.valueOf('SESSION_SECRET') })
    await expect(dialog.getByText(note)).toBeVisible()
    await expect(value).toBeEnabled()
    await expect(value).toHaveValue('')
    await expect(value).toHaveAttribute('placeholder', zh.variables.newValuePlaceholder)
    await expect(dialog.getByRole('button', { name: zh.common.save, exact: true })).toBeDisabled()
    await value.fill('new-value')
    await dialog.getByRole('button', { name: zh.common.save, exact: true }).click()
    await expect(dialog).toHaveCount(0)
  })

test('a database service\'s own credentials are not prefilled', async ({ page }) => {
  await page.goto(`${ORG}/services/svc_pg/variables`)
  await editButton(page, 'POSTGRES_PASSWORD').click()
  const dialog = page.getByRole('dialog')
  await expect(dialog.getByText(zh.variables.prefillDatabase)).toBeVisible()
  await expect(dialog.getByRole('textbox')).toHaveValue('')
  expect(await reveals(page)).toEqual([])
})

test('viewers keep the read-only list: no editor, no reveal', async ({ page }) => {
  await page.goto(`${WEB_VARS}?role=viewer`)
  await expect(page.getByText('SESSION_SECRET')).toBeVisible()
  await expect(page.getByRole('button', { name: zh.variables.editLabel('SESSION_SECRET') })).toHaveCount(0)
  await expect(page.getByRole('button', { name: zh.variables.revealSaved('SESSION_SECRET') })).toHaveCount(0)
  expect(await reveals(page)).toEqual([])
})

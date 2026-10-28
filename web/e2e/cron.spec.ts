import { selectOption } from './select'
import { test, expect, type Page } from '@playwright/test'
import { zh } from '../src/i18n/zh'

// The Cron page against the mock backend: prj_shop has jobs from the UI, berth.json and
// vercel.json; ?cron=on turns the capability on there (it is off by default).

const ORG = '/o/org_harbor'
const PAGE = `${ORG}/projects/prj_shop/cron`
const c = zh.cron

type MockReq = { method: string; path: string; body: any }
async function mockRequest(page: Page, method: string, path: RegExp): Promise<MockReq> {
  let found: MockReq | undefined
  await expect
    .poll(async () => {
      const reqs = await page.evaluate(() => (window as unknown as { __berthMock: { requests: MockReq[] } }).__berthMock.requests)
      found = reqs.find((r) => r.method === method && path.test(r.path))
      return !!found
    })
    .toBe(true)
  return found!
}

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => {
    localStorage.setItem('berth_theme', 'light')
    localStorage.setItem('berth_lang', 'zh')
  })
})

const jobs = (page: Page) => page.getByTestId('cron-jobs')
const row = (page: Page, name: string) => jobs(page).getByRole('row').filter({ has: page.getByText(name, { exact: true }) })
const dialog = (page: Page) => page.getByRole('dialog')

test.describe('Cron page', () => {
  test.use({ viewport: { width: 1440, height: 900 } })

  test('lists jobs with their source, schedule, target and last run', async ({ page }) => {
    await page.goto(`${PAGE}?cron=on`)
    await expect(row(page, 'cleanup')).toContainText(c.fromFile('berth.json'))
    await expect(row(page, 'cleanup')).toContainText('每天 03:00 UTC')
    await expect(row(page, 'cleanup')).toContainText('scripts/cleanup.js')
    await expect(row(page, 'api-cron-sitemap')).toContainText(c.fromFile('vercel.json'))
    await expect(row(page, 'api-cron-sitemap')).toContainText('GET')
    await expect(row(page, 'digest')).toContainText(c.runStatus.running)
    await expect(row(page, 'digest')).toContainText('下次')
    // The worker has no live deployment; warm-cache is disabled.
    await expect(row(page, 'weekly-report')).toContainText(c.paused.no_deployment)
    await expect(row(page, 'warm-cache')).toContainText(c.paused.disabled)
    await page.getByRole('tab', { name: '文档', exact: true }).click()
    await expect(page.getByTestId('cron-files')).toContainText('"predeploy"')
  })

  test('creates a command job and an HTTP job', async ({ page }) => {
    await page.goto(`${PAGE}?cron=on`)
    await page.getByRole('button', { name: c.add }).click()
    const d = dialog(page)
    await selectOption(d.getByLabel(c.dialog.service), 'svc_api')
    await d.getByLabel(c.dialog.name, { exact: true }).fill('reindex')
    await d.getByRole('button', { name: c.dialog.presets.hourly }).click()
    await expect(d.getByTestId('cron-next-runs').getByRole('listitem')).toHaveCount(5)
    await expect(d.getByText('每小时第 00 分')).toBeVisible()
    await d.getByRole('textbox', { name: zh.wizard.commandArg(1) }).fill('node')
    await d.getByRole('button', { name: zh.wizard.commandAddArg }).click()
    await d.getByRole('textbox', { name: zh.wizard.commandArg(2) }).fill('scripts/reindex.js --all')
    await d.getByLabel(c.dialog.timeout).fill('20m')
    await d.getByRole('button', { name: zh.common.create }).click()
    await expect(dialog(page)).toHaveCount(0)
    const req = await mockRequest(page, 'POST', /\/cron\/jobs$/)
    // One argument with a space stays one argument (never a shell string).
    expect(req.body).toMatchObject({
      service_id: 'svc_api',
      name: 'reindex',
      schedule: '0 * * * *',
      target: { kind: 'command', command: ['node', 'scripts/reindex.js --all'] },
      timeout_seconds: 1200,
      enabled: true,
      previews: false,
    })
    await expect(row(page, 'reindex')).toContainText('每小时第 00 分')

    await page.getByRole('button', { name: c.add }).click()
    await selectOption(d.getByLabel(c.dialog.service), 'svc_web')
    await d.getByLabel(c.dialog.name, { exact: true }).fill('ping')
    await d.getByRole('textbox', { name: c.dialog.schedule }).fill('*/10 * * * *')
    await d.getByRole('radio', { name: c.dialog.kindHttp }).click()
    await d.getByRole('radio', { name: 'GET' }).click()
    await d.getByLabel(c.dialog.path).fill('/api/ping')
    await d.getByRole('switch', { name: c.dialog.previews }).click()
    await d.getByRole('button', { name: zh.common.create }).click()
    await expect(dialog(page)).toHaveCount(0)
    await expect(row(page, 'ping')).toContainText('/api/ping')
    await expect(row(page, 'ping')).toContainText('每 10 分钟')
  })

  test('validation: a bad schedule, and the API refuses commands on a stateful service with volumes', async ({ page }) => {
    await page.goto(`${PAGE}?cron=on`)
    await page.getByRole('button', { name: c.add }).click()
    const d = dialog(page)
    await selectOption(d.getByLabel(c.dialog.service), 'svc_api')
    await d.getByLabel(c.dialog.name, { exact: true }).fill('bad name!')
    await d.getByRole('textbox', { name: c.dialog.schedule }).fill('61 * * * *')
    await expect(d.getByText('minute: 61 is outside 0-59')).toBeVisible()
    await d.getByRole('button', { name: zh.common.create }).click()
    await expect(d.getByText(c.dialog.nameInvalid)).toBeVisible()
    await expect(d.getByText(c.dialog.commandRequired)).toBeVisible()

    // main-db is stateful with volumes: the dialog switches to HTTP and warns; forcing a command
    // gets the API's 422 on target.kind.
    await selectOption(d.getByLabel(c.dialog.service), 'svc_pg')
    await expect(d.getByRole('radio', { name: c.dialog.kindHttp })).toHaveAttribute('aria-checked', 'true')
    await d.getByRole('radio', { name: c.dialog.kindCommand }).click()
    await expect(d.getByText(c.dialog.statefulHint)).toBeVisible()
    await d.getByLabel(c.dialog.name, { exact: true }).fill('vacuum')
    await d.getByRole('textbox', { name: c.dialog.schedule }).fill('@daily')
    await d.getByRole('textbox', { name: zh.wizard.commandArg(1) }).fill('vacuumdb')
    await d.getByRole('button', { name: zh.common.create }).click()
    await expect(d.getByText(/is stateful with volumes, so it cannot run command jobs/)).toBeVisible()
    await expect(dialog(page)).toHaveCount(1)
  })

  test('edits a UI job; file jobs are read-only', async ({ page }) => {
    await page.goto(`${PAGE}?cron=on`)
    await row(page, 'smoke-test').getByRole('button', { name: `${c.actions} smoke-test` }).click()
    await page.getByRole('menuitem', { name: c.edit }).click()
    const d = dialog(page)
    await expect(d.getByLabel(c.dialog.service)).toBeDisabled()
    await d.getByRole('button', { name: c.dialog.presets.daily }).click()
    await d.getByRole('button', { name: zh.common.save }).click()
    await expect(dialog(page)).toHaveCount(0)
    const req = await mockRequest(page, 'PATCH', /\/cron\/jobs\/crj_smoke$/)
    expect(req.body.schedule).toBe('0 3 * * *')
    expect(req.body.service_id).toBeUndefined()
    await expect(row(page, 'smoke-test')).toContainText('每天 03:00 UTC')

    await row(page, 'cleanup').getByRole('button', { name: `${c.actions} cleanup` }).click()
    await expect(page.getByRole('menuitem', { name: c.history })).toBeVisible()
    await expect(page.getByRole('menuitem', { name: c.edit })).toHaveCount(0)
    await expect(page.getByRole('menuitem', { name: c.delete })).toHaveCount(0)
  })

  test('deletes a UI job', async ({ page }) => {
    await page.goto(`${PAGE}?cron=on`)
    await row(page, 'warm-cache').getByRole('button', { name: `${c.actions} warm-cache` }).click()
    await page.getByRole('menuitem', { name: c.delete }).click()
    await expect(dialog(page)).toContainText(c.deleteTitle('warm-cache'))
    await dialog(page).getByRole('button', { name: zh.common.delete }).click()
    await expect(row(page, 'warm-cache')).toHaveCount(0)
    await mockRequest(page, 'DELETE', /\/cron\/jobs\/crj_warm$/)
  })

  test('run now opens the run and follows its log until it ends', async ({ page }) => {
    await page.goto(`${PAGE}?cron=on`)
    await row(page, 'cleanup').getByRole('button', { name: `${c.runNow} cleanup` }).click()
    const runs = page.getByTestId('cron-runs')
    await expect(runs).toBeVisible()
    const detail = page.getByTestId('cron-run-detail')
    await expect(detail.getByTestId('cron-run-status')).toHaveText(c.runStatus.running, { timeout: 5_000 })
    await expect(detail).toContainText('step 1: processed 128 records', { timeout: 5_000 })
    await expect(detail.getByTestId('cron-run-status')).toHaveText(c.runStatus.succeeded, { timeout: 10_000 })
    await expect(detail).toContainText('==> Exited with code 0')
    await expect(detail).toContainText(c.runs.exitCode(0))
    // A second run while one is in progress would be refused; this one is done.
    await mockRequest(page, 'POST', /\/cron\/jobs\/crj_cleanup\/run$/)
  })

  test('cancels a running run', async ({ page }) => {
    await page.goto(`${PAGE}?cron=on`)
    await row(page, 'digest').click()
    const detail = page.getByTestId('cron-run-detail')
    await expect(detail.getByTestId('cron-run-status')).toHaveText(c.runStatus.running)
    await dialog(page).getByRole('button', { name: c.cancelRun }).click()
    await expect(detail.getByTestId('cron-run-status')).toHaveText(c.runStatus.cancelled, { timeout: 8_000 })
    await expect(dialog(page).getByRole('button', { name: c.cancelRun })).toHaveCount(0)
  })

  test('the log viewer: failed, skipped and HTTP runs', async ({ page }) => {
    await page.goto(`${PAGE}?cron=on`)
    await row(page, 'cleanup').click()
    const items = page.getByTestId('cron-run-item')
    await expect(items).toHaveCount(6)
    await items.nth(2).click()
    const detail = page.getByTestId('cron-run-detail')
    await expect(detail.getByTestId('cron-run-status')).toHaveText(c.runStatus.failed)
    await expect(detail).toContainText(c.runs.exitCode(1))
    await expect(detail).toContainText('ECONNREFUSED')
    // Variables come back redacted.
    await expect(detail).toContainText('DATABASE_URL=***')
    await page.keyboard.press('Escape')

    await row(page, 'digest').click()
    await page.getByTestId('cron-run-item').nth(1).click()
    await expect(detail).toContainText(c.runs.skippedNote)
    await page.getByTestId('cron-run-item').nth(3).click()
    await expect(detail.getByTestId('cron-run-status')).toHaveText(c.runStatus.timed_out)
    await expect(detail).toContainText('no response within 30s')
  })

  test('environments: previews show only the jobs that run there', async ({ page }) => {
    await page.goto(`${PAGE}?cron=on`)
    await selectOption(page.getByRole('combobox', { name: /环境|Environment/, exact: true }), 'env_shop_pr42')
    await expect(page).toHaveURL(/env=env_shop_pr42/)
    await expect(page.getByText(c.previewNote)).toBeVisible()
    await expect(row(page, 'smoke-test')).toBeVisible()
    await expect(row(page, 'cleanup')).toHaveCount(0)
    await expect(row(page, 'smoke-test')).toContainText(c.runStatus.succeeded)
    // The sleeping preview has no live deployment of web.
    await selectOption(page.getByRole('combobox', { name: /环境|Environment/, exact: true }), 'env_shop_pr38')
    await expect(row(page, 'smoke-test')).toContainText(c.paused.no_deployment)
  })

  test('viewers read but cannot change or run', async ({ page }) => {
    await page.goto(`${PAGE}?cron=on&role=viewer`)
    await expect(page.getByText(c.viewerHint)).toBeVisible()
    await expect(row(page, 'cleanup')).toBeVisible()
    await expect(page.getByRole('button', { name: c.add })).toHaveCount(0)
    await expect(page.getByRole('button', { name: `${c.runNow} cleanup` })).toHaveCount(0)
    await row(page, 'smoke-test').getByRole('button', { name: `${c.actions} smoke-test` }).click()
    await expect(page.getByRole('menuitem', { name: c.edit })).toHaveCount(0)
    await page.keyboard.press('Escape')
    await row(page, 'smoke-test').click()
    await expect(page.getByTestId('cron-runs')).toBeVisible()
    await expect(dialog(page).getByRole('button', { name: c.runNow })).toHaveCount(0)
  })

  test('capability off: the definitions stay listed read-only', async ({ page }) => {
    await page.goto(PAGE)
    await expect(page.getByTestId('capability-empty')).toBeVisible()
    const off = page.getByTestId('cron-off-jobs')
    await expect(off).toContainText(c.offTitle)
    await expect(off.getByText('cleanup', { exact: true })).toBeVisible()
    await expect(off).toContainText(c.paused.capability_disabled)
    await expect(off.getByRole('button', { name: `${c.runNow} cleanup` })).toHaveCount(0)
    await expect(page.getByRole('button', { name: c.add })).toHaveCount(0)
    // Turning it on from the page brings the editable list back.
    await page.getByRole('button', { name: zh.capPage.cron.enable }).click()
    await expect(page.getByRole('button', { name: c.add })).toBeVisible()
    await expect(row(page, 'cleanup')).not.toContainText(c.paused.capability_disabled)
  })
})

test.describe('Cron page on a phone', () => {
  test.use({ viewport: { width: 360, height: 780 } })
  test('no sideways scroll; the runs dialog fits', async ({ page }) => {
    await page.goto(`${PAGE}?cron=on`)
    await expect(row(page, 'cleanup')).toBeVisible()
    const wide = async () => page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)
    expect(await wide()).toBeLessThanOrEqual(0)
    await row(page, 'cleanup').click()
    await expect(page.getByTestId('cron-run-detail')).toBeVisible()
    expect(await wide()).toBeLessThanOrEqual(0)
  })
})

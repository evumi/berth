import { expectSelectValue, selectOption } from './select'
import { test, expect, type Page } from '@playwright/test'
import { zh } from '../src/i18n/zh'

// Queues and alarms page against the mock backend (no screenshots; see screenshots.spec.ts).

const ORG = '/o/org_harbor'
const PAGE = `${ORG}/projects/prj_shop/queues`
const Q = zh.queues

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => {
    localStorage.setItem('berth_theme', 'light')
    localStorage.setItem('berth_lang', 'zh')
  })
})

type MockReq = { method: string; path: string; body: any }
async function lastRequest(page: Page, method: string, path: RegExp): Promise<MockReq> {
  let found: MockReq | undefined
  await expect
    .poll(async () => {
      const reqs = await page.evaluate(() => (window as unknown as { __berthMock: { requests: MockReq[] } }).__berthMock.requests)
      found = reqs.filter((r) => r.method === method && path.test(r.path)).at(-1)
      return !!found
    })
    .toBe(true)
  return found!
}

const list = (page: Page) => page.getByTestId('queue-list')
const row = (page: Page, name: string) => list(page).getByRole('row').filter({ has: page.getByText(name, { exact: true }) })

async function expectNoHorizontalOverflow(page: Page) {
  const { scroll, client } = await page.evaluate(() => ({ scroll: document.documentElement.scrollWidth, client: document.documentElement.clientWidth }))
  expect(scroll, 'page scrolls sideways').toBeLessThanOrEqual(client)
}

test.describe('queues', () => {
  test.use({ viewport: { width: 1440, height: 900 } })

  test('lists the queues with their numbers and how they deliver; previews have their own', async ({ page }) => {
    await page.goto(PAGE)
    await expect(row(page, 'emails')).toBeVisible()
    await expect(row(page, 'emails')).toContainText('worker')
    await expect(row(page, 'emails')).toContainText('/jobs/emails')
    await expect(row(page, 'emails')).toContainText(Q.mode.push)
    await expect(row(page, 'webhooks-out')).toContainText(Q.mode.pull)
    await expect(row(page, 'webhooks-out')).toContainText('248')
    await expect(list(page).getByText(Q.count(3))).toBeVisible()
    // Usage snippets follow the first queue.
    await page.getByRole('tab', { name: zh.capabilityViews.documentation, exact: true }).click()
    await expect(page.getByTestId('queue-usage').getByTestId('queue-snippet')).toContainText("queue('emails')")
    await expect(page.getByTestId('queue-usage').getByTestId('queue-semantics')).toContainText('2xx')
    await page.getByRole('tab', { name: Q.views.queues, exact: true }).click()

    // PR #42: same names, other numbers.
    await selectOption(page.getByRole('combobox', { name: /环境|Environment/, exact: true }), 'env_shop_pr42')
    await expect(page).toHaveURL(/env=env_shop_pr42/)
    await expect(row(page, 'webhooks-out')).toContainText('7')
    await expect(row(page, 'webhooks-out')).not.toContainText('248')
    // PR #38 has never had queues of its own: production's definitions, no messages.
    await selectOption(page.getByRole('combobox', { name: /环境|Environment/, exact: true }), 'env_shop_pr38')
    await expect(row(page, 'emails')).toBeVisible()
    await expect(row(page, 'emails').getByText('12', { exact: true })).toHaveCount(0)
  })

  test('create checks the form, sends the settings and opens the new queue', async ({ page }) => {
    await page.goto(PAGE)
    await page.getByRole('button', { name: Q.create }).click()
    const dialog = page.getByRole('dialog', { name: Q.form.createTitle })
    await expect(dialog.getByLabel(Q.form.concurrency)).toHaveValue('10')
    await expect(dialog.getByLabel(Q.form.maxAttempts)).toHaveValue('5')
    await expect(dialog.getByLabel(Q.form.timeout)).toHaveValue('30')
    await expect(dialog.getByLabel(Q.form.maxBatchSize)).toHaveValue('10')
    await expect(dialog.getByLabel(Q.form.maxBatchTimeout)).toHaveValue('5')
    await expectSelectValue(dialog.getByLabel(Q.form.retention), '604800')
    // Databases cannot consume.
    await dialog.getByLabel(Q.form.consumer).click()
    await expect(page.getByRole('listbox').getByRole('option')).toHaveText([Q.form.consumerPick, 'web', 'api', 'worker'])
    await page.keyboard.press('Escape')

    await dialog.getByLabel(Q.form.name).fill('Bad Name')
    await dialog.getByRole('button', { name: zh.common.create }).click()
    await expect(dialog.getByText(Q.form.errors.nameFormat)).toBeVisible()
    await dialog.getByLabel(Q.form.name).fill('emails')
    await dialog.getByRole('button', { name: zh.common.create }).click()
    await expect(dialog.getByText(Q.form.errors.consumerRequired)).toBeVisible()
    await selectOption(dialog.getByLabel(Q.form.consumer), { label: 'worker' })
    await dialog.getByLabel(Q.form.path).fill('jobs')
    await dialog.getByRole('button', { name: zh.common.create }).click()
    await expect(dialog.getByText(Q.form.errors.pathFormat)).toBeVisible()
    await dialog.getByLabel(Q.form.path).fill('/jobs/invoices')
    await dialog.getByLabel(Q.form.concurrency).fill('500')
    await dialog.getByRole('button', { name: zh.common.create }).click()
    await expect(dialog.getByText(Q.form.errors.range(1, 100))).toBeVisible()
    await dialog.getByLabel(Q.form.concurrency).fill('4')
    // A taken name comes back from the API as a field error.
    await dialog.getByRole('button', { name: zh.common.create }).click()
    await expect(dialog.getByText(Q.form.errors.nameTaken)).toBeVisible()

    await dialog.getByLabel(Q.form.name).fill('invoices')
    await selectOption(dialog.getByLabel(Q.form.retention), { label: zh.common.days(3) })
    await dialog.getByRole('button', { name: zh.common.create }).click()
    await expect(dialog).toHaveCount(0)
    expect((await lastRequest(page, 'POST', /\/queues$/)).body).toEqual({
      name: 'invoices',
      mode: 'push',
      consumer_service_id: 'svc_worker',
      path: '/jobs/invoices',
      max_batch_size: 10,
      max_batch_timeout: 5,
      concurrency: 4,
      max_attempts: 5,
      timeout_seconds: 30,
      retention_seconds: 259200,
    })
    await expect(page).toHaveURL(/queue=invoices/)
    await expect(page.getByRole('heading', { name: 'invoices' })).toBeVisible()
    await page.getByRole('button', { name: Q.detail.back }).click()
    await expect(row(page, 'invoices')).toBeVisible()
  })

  test('edit sends only what changed; a pull queue drops its consumer', async ({ page }) => {
    await page.goto(PAGE)
    await page.getByRole('button', { name: `${Q.edit} thumbnails` }).click()
    let dialog = page.getByRole('dialog', { name: Q.form.editTitle('thumbnails') })
    await expect(dialog.getByLabel(Q.form.name)).toHaveCount(0)
    await expect(dialog.getByLabel(Q.form.path)).toHaveValue('/internal/thumbnails?size=640')
    await dialog.getByLabel(Q.form.maxAttempts).fill('7')
    await dialog.getByRole('button', { name: zh.common.save }).click()
    await expect(dialog).toHaveCount(0)
    expect((await lastRequest(page, 'PATCH', /\/queues\/thumbnails$/)).body).toEqual({ max_attempts: 7 })

    await page.getByRole('button', { name: `${Q.edit} thumbnails` }).click()
    dialog = page.getByRole('dialog', { name: Q.form.editTitle('thumbnails') })
    await expect(dialog.getByLabel(Q.form.maxAttempts)).toHaveValue('7')
    await dialog.getByRole('radio', { name: Q.mode.pull }).click()
    await expect(dialog.getByLabel(Q.form.path)).toHaveCount(0)
    await dialog.getByRole('button', { name: zh.common.save }).click()
    await expect(dialog).toHaveCount(0)
    expect((await lastRequest(page, 'PATCH', /\/queues\/thumbnails$/)).body).toEqual({ mode: 'pull' })
    await expect(row(page, 'thumbnails')).toContainText(Q.pullHint)
  })

  test('delete asks for the queue name', async ({ page }) => {
    await page.goto(PAGE)
    await page.getByRole('button', { name: `${zh.common.delete} thumbnails` }).click()
    const dialog = page.getByRole('dialog', { name: Q.remove.title('thumbnails') })
    const go = dialog.getByRole('button', { name: Q.remove.action })
    await expect(go).toBeDisabled()
    await dialog.getByRole('textbox').fill('thumb')
    await expect(go).toBeDisabled()
    await dialog.getByRole('textbox').fill('thumbnails')
    await go.click()
    await expect(dialog).toHaveCount(0)
    await expect(row(page, 'thumbnails')).toHaveCount(0)
    await expect(list(page).getByText(Q.count(2))).toBeVisible()
  })

  test('detail: numbers, chart, settings and deliveries', async ({ page }) => {
    await page.goto(PAGE)
    await row(page, 'emails').click()
    await expect(page).toHaveURL(/queue=emails/)
    const detail = page.getByTestId('queue-detail')
    await expect(detail.getByRole('heading', { name: 'emails' })).toBeVisible()
    await expect(page.getByTestId('queue-stats')).toContainText('12')
    await expect(page.getByTestId('queue-chart').locator('svg').first()).toBeVisible()
    await expect(page.getByTestId('queue-settings')).toContainText(Q.detail.batchValue(10, 5))
    await expect(page.getByTestId('queue-settings')).toContainText(zh.common.days(7))
    const d = page.getByTestId('queue-deliveries')
    await expect(d.getByText(Q.deliveries.results.ok).first()).toBeVisible()
    await expect(d.getByText('HTTP 500: smtp relay refused connection').first()).toBeVisible()
    await expect(d.getByText('timeout', { exact: true }).first()).toBeVisible()
    await expect(d.getByText(Q.deliveries.results.dead).first()).toBeVisible()
    // Detail snippets are the queue's own: push → receive is offered, pull is not.
    await expect(page.getByTestId('queue-usage').getByRole('radio', { name: Q.usage.topics.consume })).toBeVisible()
    await expect(page.getByTestId('queue-usage').getByRole('radio', { name: Q.usage.topics.pull })).toHaveCount(0)
    await page.getByTestId('queue-usage').getByRole('radio', { name: Q.usage.topics.consume }).click()
    await expect(page.getByTestId('queue-snippet')).toContainText("app.post('/jobs/emails', toNodeHandler(handler))")
    await page.getByTestId('queue-usage').getByRole('radio', { name: 'Python' }).click()
    await expect(page.getByTestId('queue-snippet')).toContainText('hmac.compare_digest')
    await page.getByTestId('queue-usage').getByRole('radio', { name: 'Go' }).click()
    await expect(page.getByTestId('queue-snippet')).toContainText('github.com/evumi/berth/sdk/go/berth')

    // The same queue in PR #42 stays open.
    await selectOption(page.getByRole('combobox', { name: /环境|Environment/, exact: true }), 'env_shop_pr42')
    await expect(page).toHaveURL(/env=env_shop_pr42.*queue=emails|queue=emails.*env=env_shop_pr42/)
    await expect(page.getByTestId('queue-stats')).toContainText('1')
    // A queue that does not exist says so.
    await page.goto(`${PAGE}?queue=nope`)
    await expect(page.getByText(Q.detail.notFound('nope'))).toBeVisible()
  })

  test('dead letters: read a body, replay one, purge the rest', async ({ page }) => {
    await page.goto(`${PAGE}?queue=emails`)
    await page.getByRole('radio', { name: new RegExp(Q.detail.tabs.dlq) }).click()
    const dlq = page.getByTestId('queue-dlq')
    await expect(dlq.getByRole('row')).toHaveCount(4) // header + 3
    await dlq.getByRole('button', { name: /^查看 / }).first().click()
    const msg = page.getByTestId('queue-message')
    await expect(msg.getByTestId('message-body')).toContainText('"template"')
    await expect(msg.getByTestId('message-body').locator('span[style*="--hl-key"]', { hasText: '"template"' })).toBeVisible()
    await expect(msg.getByText(Q.message.secretNote)).toBeVisible()
    await page.keyboard.press('Escape')

    await dlq.getByRole('checkbox', { name: /^选择 / }).first().check()
    await dlq.getByRole('button', { name: Q.dlq.replaySelected(1) }).click()
    await page.getByRole('dialog', { name: Q.dlq.replayTitle(1) }).getByRole('button', { name: Q.dlq.replay }).click()
    await expect(page.getByText(Q.dlq.replayed(1))).toBeVisible()
    expect((await lastRequest(page, 'POST', /\/dlq\/replay$/)).body.ids).toHaveLength(1)
    await expect(dlq.getByRole('row')).toHaveCount(3)

    await dlq.getByRole('button', { name: Q.dlq.purgeAll }).click()
    await page.getByRole('dialog', { name: Q.dlq.purgeTitle('all') }).getByRole('button', { name: Q.dlq.purge }).click()
    expect((await lastRequest(page, 'POST', /\/dlq\/purge$/)).body).toEqual({ all: true })
    await expect(dlq.getByText(Q.dlq.empty)).toBeVisible()
    await expect(page.getByRole('radio', { name: new RegExp(Q.detail.tabs.dlq) })).toContainText('0')
  })

  test('send a test message', async ({ page }) => {
    await page.goto(`${PAGE}?queue=emails`)
    await page.getByRole('button', { name: Q.send.action }).click()
    const dialog = page.getByRole('dialog', { name: Q.send.title('emails') })
    await dialog.getByLabel(Q.send.body).fill('{"to": ')
    await dialog.getByRole('button', { name: Q.send.submit }).click()
    await expect(dialog.getByText(Q.send.errors.json)).toBeVisible()
    await dialog.getByLabel(Q.send.body).fill('{"to": "lin@example.com"}')
    await dialog.getByLabel(Q.send.delay).fill('soon')
    await dialog.getByRole('button', { name: Q.send.submit }).click()
    await expect(dialog.getByText(Q.send.errors.delay)).toBeVisible()
    await dialog.getByLabel(Q.send.delay).fill('5m')
    await dialog.getByRole('button', { name: Q.send.submit }).click()
    await expect(dialog).toHaveCount(0)
    await expect(page.getByText(/^已发送 msg_/)).toBeVisible()
    expect((await lastRequest(page, 'POST', /\/queues\/emails\/messages$/)).body).toEqual({ body: { to: 'lin@example.com' }, delay_seconds: 300 })

    await page.getByRole('button', { name: Q.send.action }).click()
    const d2 = page.getByRole('dialog', { name: Q.send.title('emails') })
    await d2.getByRole('radio', { name: Q.send.bytes }).click()
    await d2.getByLabel(Q.send.body).fill('not base64!')
    await d2.getByRole('button', { name: Q.send.submit }).click()
    await expect(d2.getByText(Q.send.errors.base64)).toBeVisible()
    await d2.getByLabel(Q.send.body).fill('aGVsbG8=')
    await d2.getByRole('button', { name: Q.send.submit }).click()
    await expect(d2).toHaveCount(0)
    expect((await lastRequest(page, 'POST', /\/queues\/emails\/messages$/)).body).toEqual({ body: 'aGVsbG8=', content_type: 'bytes' })
  })
})

test.describe('alarms', () => {
  test.use({ viewport: { width: 1440, height: 900 } })

  test('target, pending alarms, cancel, and failed ones', async ({ page }) => {
    await page.goto(PAGE)
    await page.getByRole('tab', { name: Q.views.alarms }).click()
    await expect(page).toHaveURL(/view=alarms/)
    const target = page.getByTestId('alarm-target')
    await expect(target).toContainText('worker')
    await expect(target).toContainText('/alarms')
    const pending = page.getByTestId('alarm-pending')
    await expect(pending.getByText('order:5521:expire')).toBeVisible()
    await expect(pending.getByRole('row')).toHaveCount(8) // header + 7

    await pending.getByRole('button', { name: Q.alarms.cancelLabel('order:5521:expire') }).click()
    await page.getByRole('dialog', { name: Q.alarms.cancelTitle('order:5521:expire') }).getByRole('button', { name: Q.alarms.cancelAction }).click()
    await expect(pending.getByText('order:5521:expire')).toHaveCount(0)
    await lastRequest(page, 'DELETE', /\/alarms\/order%3A5521%3Aexpire$/)

    // Change the target.
    await target.getByRole('button', { name: Q.alarms.editTarget }).click()
    const dialog = page.getByRole('dialog', { name: Q.alarms.targetDialog })
    await selectOption(dialog.getByLabel(Q.form.consumer), { label: 'api' })
    await dialog.getByLabel(Q.form.path).fill('/internal/alarms')
    await dialog.getByRole('button', { name: zh.common.save }).click()
    await expect(dialog).toHaveCount(0)
    expect((await lastRequest(page, 'PUT', /\/alarms\/target$/)).body).toEqual({ consumer_service_id: 'svc_api', path: '/internal/alarms', timeout_seconds: 30 })
    await expect(target).toContainText('/internal/alarms')

    // Failed alarms: read the data, fire them again.
    await page.getByRole('radio', { name: new RegExp(Q.alarms.tabs.failed) }).click()
    const dead = page.getByTestId('alarm-dead')
    await expect(dead.getByText('order:5400:expire')).toBeVisible()
    await dead.getByRole('button', { name: `查看 order:5400:expire` }).click()
    await expect(page.getByTestId('message-body')).toContainText('close-unpaid')
    await page.keyboard.press('Escape')
    await dead.getByRole('button', { name: Q.dlq.replayAll }).click()
    await page.getByRole('dialog', { name: Q.alarms.replayTitle('all') }).getByRole('button', { name: Q.alarms.replay }).click()
    expect((await lastRequest(page, 'POST', /\/alarms\/dead\/replay$/)).body).toEqual({ all: true })
    await expect(dead.getByText(Q.alarms.failedEmpty)).toBeVisible()

    await page.getByRole('radio', { name: new RegExp(Q.alarms.tabs.deliveries) }).click()
    await expect(page.getByTestId('alarm-deliveries').getByText(Q.deliveries.results.ok).first()).toBeVisible()
    await page.getByRole('tab', { name: zh.capabilityViews.documentation, exact: true }).click()
    await expect(page.getByTestId('alarm-usage').getByTestId('queue-snippet')).toContainText("alarm('order:5521').setAlarm")
  })

  test('a preview without a target says so; removing a target asks first', async ({ page }) => {
    await page.goto(`${PAGE}?env=env_shop_pr42&view=alarms`)
    await expect(page.getByTestId('alarm-target').getByText(Q.alarms.noTarget)).toBeVisible()
    await page.goto(`${PAGE}?view=alarms`)
    await page.getByTestId('alarm-target').getByRole('button', { name: Q.alarms.removeTarget }).click()
    await page.getByRole('dialog', { name: Q.alarms.removeTitle }).getByRole('button', { name: Q.alarms.removeTarget }).click()
    await expect(page.getByTestId('alarm-target').getByText(Q.alarms.noTarget)).toBeVisible()
    await lastRequest(page, 'DELETE', /\/alarms\/target$/)
  })

  test('with alarms off the view says how to turn them on; queues off likewise', async ({ page }) => {
    // The mock keeps its state per page load: move around inside the app, no reloads.
    const nav = page.getByRole('navigation', { name: zh.nav.services })
    await page.goto(`${ORG}/projects/prj_shop/settings/capabilities`)
    await page.getByRole('switch', { name: zh.caps.names.alarms }).click()
    await expect(page.getByRole('switch', { name: zh.caps.names.alarms })).not.toBeChecked()
    await nav.getByRole('link', { name: zh.nav.queues }).click()
    await page.getByRole('tab', { name: Q.views.alarms }).click()
    await expect(page.getByTestId('alarms-off')).toBeVisible()
    await expect(page.getByRole('link', { name: Q.openSettings })).toBeVisible()

    // Alarms on, queues off: the page stays (it hosts alarms) and offers to turn queues on.
    await page.getByRole('link', { name: Q.openSettings }).click()
    await page.getByRole('switch', { name: zh.caps.names.alarms }).click()
    await expect(page.getByRole('switch', { name: zh.caps.names.alarms })).toBeChecked()
    await page.getByRole('switch', { name: zh.caps.names.queues }).click()
    await expect(page.getByRole('switch', { name: zh.caps.names.queues })).not.toBeChecked()
    await nav.getByRole('link', { name: zh.nav.queues }).click()
    await expect(page.getByTestId('alarms-view')).toBeVisible()
    await page.getByRole('tab', { name: Q.views.queues }).click()
    await expect(page.getByTestId('queues-off')).toBeVisible()
    await page.getByRole('button', { name: Q.enable }).click()
    await expect(row(page, 'emails')).toBeVisible()
  })
})

test.describe('read-only and not ready', () => {
  test.use({ viewport: { width: 1440, height: 900 } })

  test('viewers see everything read-only and no message bodies', async ({ page }) => {
    await page.goto(`${PAGE}?role=viewer`)
    await expect(page.getByText(Q.viewerHint)).toBeVisible()
    await expect(row(page, 'emails')).toBeVisible()
    await expect(page.getByRole('button', { name: Q.create })).toHaveCount(0)
    await expect(page.getByRole('button', { name: `${Q.edit} emails` })).toHaveCount(0)
    await row(page, 'emails').click()
    await expect(page.getByTestId('queue-stats')).toContainText('12')
    await expect(page.getByRole('button', { name: Q.send.action })).toHaveCount(0)
    await expect(page.getByRole('button', { name: Q.edit })).toHaveCount(0)
    await page.getByRole('radio', { name: new RegExp(Q.detail.tabs.dlq) }).click()
    const dlq = page.getByTestId('queue-dlq')
    await expect(dlq.getByRole('row')).toHaveCount(4)
    await expect(dlq.getByRole('checkbox')).toHaveCount(0)
    await expect(dlq.getByRole('button')).toHaveCount(0)
    await dlq.getByRole('row').nth(1).click()
    await expect(page.getByRole('dialog')).toHaveCount(0)

    await page.goto(`${PAGE}?view=alarms`)
    await expect(page.getByTestId('alarm-pending').getByText('order:5521:expire')).toBeVisible()
    await expect(page.getByTestId('alarm-pending').getByRole('button')).toHaveCount(0)
    await expect(page.getByTestId('alarm-target').getByRole('button')).toHaveCount(0)
  })

  test('while the Valkey is being created, definitions show and message data waits', async ({ page }) => {
    await page.goto(`${PAGE}?valkey=provisioning`)
    await expect(page.getByText(Q.provisioning)).toBeVisible()
    await expect(row(page, 'emails')).toBeVisible()
    await expect(row(page, 'emails').getByText('—').first()).toBeVisible()
    await row(page, 'emails').click()
    await expect(page.getByTestId('queue-deliveries').getByText(Q.unavailable)).toBeVisible()
    await page.getByRole('radio', { name: new RegExp(Q.detail.tabs.dlq) }).click()
    await expect(page.getByTestId('queue-dlq').getByText(Q.unavailable)).toBeVisible()
    await page.goto(`${PAGE}?view=alarms`)
    await expect(page.getByTestId('alarm-target')).toContainText('/alarms')
    await expect(page.getByTestId('alarm-pending').getByText(Q.unavailable)).toBeVisible()
  })
})

test.describe('phone', () => {
  test.use({ viewport: { width: 390, height: 844 } })

  test('list, detail and alarms fit the screen', async ({ page }) => {
    await page.goto(PAGE)
    await expect(row(page, 'emails')).toBeVisible()
    await expectNoHorizontalOverflow(page)
    await row(page, 'emails').click()
    await expect(page.getByTestId('queue-deliveries').getByText(Q.deliveries.results.ok).first()).toBeVisible()
    await expectNoHorizontalOverflow(page)
    await page.getByRole('radio', { name: new RegExp(Q.detail.tabs.dlq) }).click()
    await expect(page.getByTestId('queue-dlq').getByRole('row')).toHaveCount(4)
    await expectNoHorizontalOverflow(page)
    await page.goto(`${PAGE}?view=alarms`)
    await expect(page.getByTestId('alarm-pending').getByText('order:5521:expire')).toBeVisible()
    await expectNoHorizontalOverflow(page)
  })
})

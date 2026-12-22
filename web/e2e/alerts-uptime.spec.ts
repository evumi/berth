import { test, expect, type Page } from '@playwright/test'

// Alert rules, incident history and uptime monitors against the mock backend (src/mock/alerts.ts).

async function noHorizontalScroll(page: Page) {
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)
  expect(overflow).toBeLessThanOrEqual(0)
}

function watchErrors(page: Page) {
  const errors: string[] = []
  page.on('pageerror', (e) => errors.push(e.message))
  page.on('console', (m) => m.type() === 'error' && errors.push(m.text()))
  return errors
}

test('rules: grouped by kind, overrides labelled, edit validates and saves, override added and deleted', async ({ page }) => {
  const errors = watchErrors(page)
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto('/o/org_harbor/alerts?mock=in')
  await expect(page.getByRole('link', { name: 'Alerts', exact: true }).first()).toBeVisible()
  for (const kind of ['crash_loop', 'oom', 'health_check', 'uptime', 'http_5xx', 'cpu', 'memory', 'node_disk'])
    await expect(page.getByTestId(`alert-kind-${kind}`)).toBeVisible()
  const cpu = page.getByTestId('alert-kind-cpu')
  await expect(cpu).toContainText('Service 在线商城 / api')
  await expect(page.getByTestId('alert-kind-crash_loop')).toContainText('Silenced here')
  await expect(page.getByTestId('alert-kind-http_5xx')).toContainText('Project 技术博客')

  // Edit the team default: an out-of-range window is caught before sending.
  await cpu.getByRole('button', { name: 'Edit rule: CPU over limit' }).click()
  const dialog = page.getByRole('dialog')
  await dialog.locator('#rule-window').fill('1')
  await expect(dialog.getByText('Must be between 2 and 120')).toBeVisible()
  await dialog.locator('#rule-window').fill('15')
  await dialog.locator('#rule-threshold').fill('85')
  await dialog.getByRole('button', { name: 'Save', exact: true }).click()
  await expect(page.getByText('Alert rule saved')).toBeVisible()
  await expect(cpu).toContainText('CPU ≥ 85% of the limit for 15 min')

  // Add a service override, then delete it.
  await cpu.getByRole('button', { name: 'Add override' }).click()
  await expect(dialog).toContainText('Add an override for “CPU over limit”')
  await dialog.getByRole('button', { name: 'Add', exact: true }).click()
  await expect(page.getByText('Override added')).toBeVisible()
  await expect(cpu).toContainText('Service 在线商城 / web')
  await cpu.getByRole('button', { name: 'Delete override: Service 在线商城 / web' }).click()
  await page.getByRole('dialog').getByRole('button', { name: 'Delete', exact: true }).click()
  await expect(page.getByText('Override deleted')).toBeVisible()
  await expect(cpu).not.toContainText('Service 在线商城 / web')
  expect(errors).toEqual([])
})

test('rules are read-only for members', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto('/o/org_harbor/alerts?mock=in&role=member')
  await expect(page.getByText('Only owners can change alert rules; you can view them.')).toBeVisible()
  await expect(page.getByRole('button', { name: 'Add override' })).toHaveCount(0)
  await expect(page.getByRole('switch', { name: 'Enable “CPU over limit”' })).toBeDisabled()
})

test('incidents: firing and resolved, state and kind filters, pagination', async ({ page }) => {
  const errors = watchErrors(page)
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto('/o/org_harbor/alerts?tab=incidents&mock=in')
  const rows = page.getByTestId('incident-row')
  await expect(rows.first()).toBeVisible()
  await expect(page.locator('[data-testid="incident-row"][data-state="firing"]')).toHaveCount(5)
  await expect(page.locator('[data-testid="incident-row"][data-state="resolved"]').first()).toBeVisible()
  await expect(page.getByText('92.4% (threshold 75%)')).toBeVisible()
  await page.getByRole('radio', { name: 'Firing' }).click()
  await expect(rows).toHaveCount(5)
  await page.getByRole('radio', { name: 'All' }).click()
  await page.getByRole('button', { name: 'Next' }).click()
  await expect(page.getByText('Page 2')).toBeVisible()
  await page.getByRole('radio', { name: 'Resolved' }).click()
  await page.getByRole('searchbox', { name: 'Search targets' }).fill('no-such-target')
  await expect(page.getByText('Nothing matches these filters.')).toBeVisible()
  expect(errors).toEqual([])
})

test('incidents: acknowledging one updates the list and both counts at once and keeps the record', async ({ page }) => {
  const errors = watchErrors(page)
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto('/o/org_harbor/alerts?tab=incidents&mock=in')
  const rows = page.getByTestId('incident-row')
  const tab = page.getByTestId('alerts-tabs').getByRole('link', { name: /Incidents/ })
  const nav = page.getByRole('navigation').getByRole('link', { name: /^Alerts/ }).first()
  await expect(tab).toContainText('5 firing')
  await expect(nav).toContainText('5')
  await page.getByRole('radio', { name: 'Firing' }).click()
  await expect(rows).toHaveCount(5)

  const flapping = rows.filter({ hasText: 'Node connection unstable' })
  await expect(flapping).toContainText('14 drops (threshold 3)')
  await flapping.getByRole('button', { name: /^Acknowledge alert/ }).click()
  const dialog = page.getByRole('dialog')
  await expect(dialog).toContainText('not that it is resolved')
  await expect(dialog).toContainText('it alerts again')
  // Cancelling changes nothing.
  await dialog.getByRole('button', { name: 'Cancel' }).click()
  await expect(rows).toHaveCount(5)
  await flapping.getByRole('button', { name: /^Acknowledge alert/ }).click()
  await dialog.getByRole('button', { name: 'Acknowledge', exact: true }).click()
  await expect(dialog).toHaveCount(0)
  await expect(page.getByText('Alert acknowledged')).toBeVisible()
  await expect(rows).toHaveCount(4)
  await expect(flapping).toHaveCount(0)
  await expect(tab).toContainText('4 firing')
  await expect(nav).toContainText('4')

  await page.getByRole('radio', { name: 'Acknowledged' }).click()
  await expect(rows).toHaveCount(1)
  await page.getByRole('radio', { name: 'All' }).click()
  await expect(flapping).toHaveAttribute('data-state', 'acknowledged')
  await expect(flapping.getByTestId('incident-ack')).toContainText('Acknowledged by 林小舟')
  await expect(flapping).toContainText('14 drops (threshold 3)')
  await expect(flapping.getByRole('button')).toHaveCount(0)
  await noHorizontalScroll(page)
  expect(errors).toEqual([])
})

test('incidents: viewers see no acknowledge button', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto('/o/org_harbor/alerts?tab=incidents&mock=in&role=viewer')
  await expect(page.locator('[data-testid="incident-row"][data-state="firing"]').first()).toBeVisible()
  await expect(page.getByRole('button', { name: /^Acknowledge alert/ })).toHaveCount(0)
})

test('incidents: empty and error states', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto('/o/org_harbor/alerts?tab=incidents&mock=in&alerts=empty')
  await expect(page.getByText('All quiet')).toBeVisible()
  await page.goto('/o/org_harbor/alerts?mock=in&alerts=error')
  await expect(page.getByRole('alert').getByRole('button', { name: 'Try again' })).toBeVisible()
})

test('uptime: every status, add with server URL error inline, edit, pause, delete', async ({ page }) => {
  const errors = watchErrors(page)
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto('/o/org_harbor/uptime?mock=in&alerts=default&uptime=default')
  const monitors = page.getByTestId('uptime-monitor')
  await expect(monitors).toHaveCount(5)
  for (const s of ['up', 'degraded', 'down', 'paused', 'pending']) await expect(page.locator(`[data-testid="uptime-monitor"][data-status="${s}"]`)).toHaveCount(1)

  await page.getByRole('button', { name: 'Add monitor' }).first().click()
  const dialog = page.getByRole('dialog')
  await dialog.locator('#mon-url').fill('http://10.0.0.5/health')
  await dialog.getByRole('button', { name: 'Add', exact: true }).click()
  await expect(dialog.getByText(/resolves to a private, local or metadata address/)).toBeVisible()
  await dialog.locator('#mon-url').fill('https://checkout.example.com/health')
  await dialog.locator('#mon-keyword').fill('ok')
  await dialog.getByRole('button', { name: 'Add', exact: true }).click()
  await expect(page.getByText('Monitor added; checks start in a few seconds')).toBeVisible()
  await expect(monitors).toHaveCount(6)

  const added = monitors.filter({ hasText: 'checkout.example.com' })
  await added.getByRole('button', { name: 'Actions for checkout.example.com' }).click()
  await page.getByRole('menuitem', { name: 'Pause' }).click()
  await expect(page.getByText('checkout.example.com paused')).toBeVisible()
  await added.getByRole('button', { name: 'Actions for checkout.example.com' }).click()
  await page.getByRole('menuitem', { name: 'Delete' }).click()
  await page.getByRole('dialog').getByRole('button', { name: 'Delete', exact: true }).click()
  await expect(monitors).toHaveCount(5)

  // Details show recent checks.
  await page.getByRole('button', { name: 'api · api.harbor.dev', exact: true }).click()
  await expect(page.getByRole('dialog').getByText('TLS certificate error').first()).toBeVisible()
  expect(errors).toEqual([])
})

test('uptime: empty and error states', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto('/o/org_harbor/uptime?mock=in&uptime=empty')
  await expect(page.getByText('No uptime monitors yet')).toBeVisible()
  await page.goto('/o/org_harbor/uptime?mock=in&uptime=error')
  await expect(page.getByRole('button', { name: 'Try again' })).toBeVisible()
})

test('service domains: monitor this domain pre-fills the dialog; metrics shows the uptime card', async ({ page }) => {
  const errors = watchErrors(page)
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto('/o/org_harbor/services/svc_web/domains?mock=in&uptime=default')
  await expect(page.getByRole('link', { name: 'Monitored' }).first()).toBeVisible()
  await page.getByRole('button', { name: 'Monitor www.harbor-shop.cn' }).click()
  const dialog = page.getByRole('dialog')
  await expect(dialog.locator('#mon-url')).toHaveValue('https://www.harbor-shop.cn/')
  await expect(dialog.locator('#mon-name')).toHaveValue('web · www.harbor-shop.cn')
  await dialog.getByRole('button', { name: 'Add', exact: true }).click()
  await expect(page.getByRole('button', { name: 'Monitor www.harbor-shop.cn' })).toHaveCount(0)

  await page.goto('/o/org_harbor/services/svc_web/metrics?view=probes&mock=in')
  const card = page.getByTestId('service-uptime')
  await expect(card).toContainText('web · shop.harbor.dev')
  await expect(card).toContainText('99.95%')
  expect(errors).toEqual([])
})

test('notification channels offer the alert events', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto('/o/org_harbor/settings/notifications?mock=in')
  await expect(page.getByText('Uptime probe failing').first()).toBeVisible()
  await page.getByRole('button', { name: 'Edit Slack' }).click()
  const dialog = page.getByRole('dialog')
  for (const label of ['OOM kill', 'Health check failing', 'HTTP 5xx ratio high', 'CPU near limit', 'Memory near limit', 'Uptime probe failing', 'Node disk filling up'])
    await expect(dialog.getByRole('checkbox', { name: label })).toBeVisible()
})

test.describe('phone width', () => {
  test.use({ viewport: { width: 390, height: 844 } })
  for (const path of ['/o/org_harbor/alerts', '/o/org_harbor/alerts?tab=incidents', '/o/org_harbor/uptime', '/o/org_harbor/services/svc_web/domains', '/o/org_harbor/services/svc_web/metrics']) {
    test(`no horizontal scroll: ${path}`, async ({ page }) => {
      await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
      await page.goto(`${path}${path.includes('?') ? '&' : '?'}mock=in`)
      await expect(page.locator('main#content')).toBeVisible()
      await page.waitForLoadState('networkidle')
      await noHorizontalScroll(page)
    })
  }
})

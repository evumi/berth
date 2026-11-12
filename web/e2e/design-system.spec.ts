import { test, expect } from '@playwright/test'
import { zh } from '../src/i18n/zh'

const org = '/o/org_harbor'

for (const theme of ['light', 'dark'] as const) {
  for (const width of [390, 1440]) {
    test(`cards and update rows: ${theme} ${width}`, async ({ page }, testInfo) => {
      await page.setViewportSize({ width, height: 900 })
      await page.addInitScript((theme) => {
        localStorage.setItem('berth_theme', theme)
        localStorage.setItem('berth_lang', 'zh')
      }, theme)
      await page.goto(org)
      const card = page.getByTestId('project-card').first()
      await expect(card).toBeVisible()
      await expect(card).not.toHaveAttribute('aria-busy', 'true')
      await expect(card.getByRole('link', { name: '在线商城', exact: true })).toBeVisible()
      const styles = await card.evaluate((element) => {
        const style = getComputedStyle(element)
        return { border: style.borderTopWidth, radius: style.borderRadius, shadow: style.boxShadow }
      })
      expect(styles.border).toBe('1px')
      expect(styles.radius).toBe('16px')
      expect(styles.shadow).not.toBe('none')
      await page.screenshot({ path: testInfo.outputPath('projects.png'), fullPage: true })
      await card.getByRole('link', { name: '在线商城', exact: true }).click()
      await expect(page).toHaveURL(/projects\/prj_shop$/)
      const service = page.getByTestId('service-card').filter({ has: page.getByRole('link', { name: 'web', exact: true }) })
      await expect(service).toBeVisible()
      await expect(service.locator('a[href^="https://"]')).toHaveAttribute('target', '_blank')
      expect(await service.locator('a a, a button').count()).toBe(0)
      await page.screenshot({ path: testInfo.outputPath('services.png'), fullPage: true })
      await page.goto(`${org}/updates`)
      const versions = page.getByTestId('update-versions')
      await expect(versions.getByText(zh.updates.current, { exact: true })).toBeVisible()
      for (const row of await versions.locator(':scope > div').all()) {
        expect(await row.evaluate((element) => getComputedStyle(element).boxShadow)).toBe('none')
        expect(await row.evaluate((element) => getComputedStyle(element).borderRadius)).toBe('0px')
      }
      await page.screenshot({ path: testInfo.outputPath('updates.png'), fullPage: true })
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    })
  }
}

for (const theme of ['light', 'dark']) test(`flat content regions and bucket alignment: ${theme}`, async ({ page }, testInfo) => {
  await page.addInitScript((theme) => {
    localStorage.setItem('berth_theme', theme)
    localStorage.setItem('berth_lang', 'zh')
  }, theme)
  for (const width of [390, 1440]) {
    await page.setViewportSize({ width, height: 900 })
    for (const path of ['projects/prj_shop/storage', 'services/svc_web', 'projects/prj_shop/queues']) {
      await page.goto(`${org}/${path}`)
      await expect(page.getByRole('main')).toBeVisible()
      await page.waitForLoadState('networkidle')
      const header = page.getByRole('banner')
      // Team switching lives in the sidebar; only service pages carry project/service switchers,
      // inside the header breadcrumb, which shows from md up (below that the back link does it).
      const switchers = /切换团队|切换项目|切换服务/
      const crumbs = width >= 768 && path.startsWith('services/') ? 2 : 0
      await expect(header.getByRole('button', { name: switchers })).toHaveCount(crumbs)
      await expect(header.getByRole('navigation', { name: zh.nav.breadcrumb }).getByRole('button', { name: switchers })).toHaveCount(crumbs)
      expect(await header.evaluate((el) => getComputedStyle(el).borderBottomWidth)).toBe('0px')
      if (path.endsWith('/storage')) {
        const toolbar = page.getByTestId('bucket-toolbar')
        const badge = toolbar.getByText(zh.storage.private, { exact: true })
        await expect(badge).toBeVisible()
        const select = await toolbar.getByRole('combobox').boundingBox()
        const rect = await badge.boundingBox()
        expect(Math.abs(rect!.y + rect!.height / 2 - select!.y - select!.height / 2)).toBeLessThan(1)
      }
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
      await page.screenshot({ path: testInfo.outputPath(`${width}-${path.replaceAll('/', '-')}.png`), fullPage: true, animations: 'disabled' })
    }
  }
})

test('failed card details show an error and retry without navigating', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'zh'))
  await page.goto(org)
  const card = page.getByTestId('project-card').filter({ has: page.getByRole('link', { name: '在线商城', exact: true }) })
  await expect(card.getByText('shop.harbor.dev', { exact: true })).toBeVisible()
  await page.evaluate(() => {
    const query = (window as any).__berthQueryClient.getQueryCache().find({ queryKey: ['org', 'org_harbor', 'project', 'prj_shop', 'services'] })
    query.setState({ data: undefined, status: 'error', error: new Error('Unavailable'), fetchStatus: 'idle' })
  })
  await expect(card.getByText(zh.projects.statusRetry)).toBeVisible({ timeout: 15_000 })
  await expect(card.getByText(zh.project.emptyTitle)).toHaveCount(0)
  await expect(card.getByText(zh.projects.services(0), { exact: true })).toHaveCount(0)
  await card.getByRole('button', { name: zh.common.retry }).click()
  await expect(card.getByText('shop.harbor.dev', { exact: true })).toBeVisible()
  await expect(page).toHaveURL(/\/o\/org_harbor$/)
})

test('a stale project card keeps row footers aligned and can retry', async ({ page }, testInfo) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'zh'))
  await page.goto(org)
  const cards = page.getByTestId('project-card')
  await expect(cards.first().getByText('shop.harbor.dev', { exact: true })).toBeVisible()
  const initialHeight = (await cards.first().boundingBox())!.height
  await page.evaluate(() => {
    const query = (window as any).__berthQueryClient.getQueryCache().find({ queryKey: ['org', 'org_harbor', 'project', 'prj_shop', 'services'] })
    query.setState({ status: 'error', error: new Error('Unavailable'), fetchStatus: 'idle' })
  })
  const retry = cards.first().getByRole('button', { name: zh.common.retry })
  await expect(retry).toBeVisible()
  await expect(retry).toHaveAttribute('aria-description', zh.projects.statusStale)
  await expect(cards.first().getByText(zh.projects.refreshFailed, { exact: true })).toHaveAttribute('title', zh.projects.statusStale)
  expect(Math.abs((await cards.first().boundingBox())!.height - initialHeight)).toBeLessThan(1)
  const rows = await cards.evaluateAll((elements) => elements.map((element) => {
    const card = element.getBoundingClientRect()
    const footer = element.lastElementChild!.getBoundingClientRect()
    return { top: card.top, bottom: card.bottom, footer: footer.top }
  }))
  const row = rows.filter((r) => r.top === rows[0]!.top)
  expect(row.length).toBeGreaterThan(1)
  for (const r of row) {
    expect(Math.abs(r.bottom - row[0]!.bottom)).toBeLessThan(1)
    expect(Math.abs(r.footer - row[0]!.footer)).toBeLessThan(1)
  }
  await page.screenshot({ path: testInfo.outputPath('stale-projects.png'), fullPage: true })
  await page.setViewportSize({ width: 390, height: 900 })
  await expect(retry).toBeVisible()
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  await cards.first().getByRole('button', { name: zh.common.retry }).click()
  await expect(retry).toHaveCount(0)
  await expect(page).toHaveURL(/\/o\/org_harbor$/)
})

test('database connection controls wait for a healthy live deployment', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'zh'))
  await page.goto(`${org}/services/svc_pg/connection`)
  const internal = page.getByTestId('db-internal')
  await expect(page.getByTestId('db-internal-url')).toBeVisible()
  await page.evaluate(() => {
    const qc = (window as any).__berthQueryClient
    qc.setQueryData(['org', 'org_harbor', 'service', 'svc_pg', 'connection', 'env_shop_prod'], (data: any) => ({ ...data, internal: { ...data.internal, ready: false } }))
  })
  await expect(internal.getByText(zh.dbConn.notReady)).toBeVisible()
  await expect(internal.getByRole('button')).toHaveCount(0)
  await expect(page.getByTestId('db-internal-url')).toHaveCount(0)
  await expect(page.getByTestId('db-external-url')).toHaveCount(0)
  await page.evaluate(() => (window as any).__berthQueryClient.invalidateQueries({ queryKey: ['org', 'org_harbor', 'service', 'svc_pg', 'connection'] }))
  await expect(page.getByTestId('db-internal-url')).toBeVisible()
})

test('project cards retain keyboard navigation at narrow breakpoints', async ({ page }) => {
  await page.goto(org)
  for (const width of [360, 767, 768, 769, 1024, 1280]) {
    await page.setViewportSize({ width, height: 600 })
    const link = page.getByTestId('project-card').first().getByRole('link')
    await link.focus()
    await expect(link).toBeFocused()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  }
  await page.keyboard.press('Enter')
  await expect(page).toHaveURL(/projects\/prj_shop$/)
})

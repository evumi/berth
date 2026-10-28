import { test, expect, type Page } from '@playwright/test'

const ROOT = '/o/org_harbor/services'
const OUT = '/tmp/berth-review-services/after'

async function capture(page: Page, name: string) {
  await expect(page.locator('main .skeleton')).toHaveCount(0)
  await page.evaluate(() => document.fonts.ready)
  await page.evaluate(() => window.scrollTo(0, 0))
  await page.screenshot({ path: `${OUT}/${name}.png`, fullPage: true, animations: 'disabled' })
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(page.viewportSize()!.width)
}

for (const [size, viewport] of Object.entries({ desktop: { width: 1440, height: 900 }, mobile: { width: 390, height: 844 } })) {
  for (const theme of ['light', 'dark'] as const) {
    test.describe(`${size} ${theme}`, () => {
      test.use({ viewport })
      test.beforeEach(async ({ page }) => {
        await page.addInitScript((theme) => {
          localStorage.setItem('berth_theme', theme)
          localStorage.setItem('berth_lang', 'zh')
        }, theme)
      })

      test('variable scope remains visible beside masked values', async ({ page }) => {
        await page.goto(`${ROOT}/svc_web/variables`)
        const shared = page.getByRole('row').filter({ hasText: 'DATABASE_URL' })
        await expect(shared.getByText('共享', { exact: true }).filter({ visible: true })).toBeVisible()
        const build = page.getByRole('row').filter({ hasText: 'SENTRY_AUTH_TOKEN' })
        await expect(build.getByText('仅此服务', { exact: true }).filter({ visible: true })).toBeVisible()
        await expect(build.getByText('构建时可用', { exact: true }).filter({ visible: true })).toBeVisible()
        expect(await page.evaluate(() => (window as any).__berthMock.requests.filter((r: any) => r.path.endsWith('/reveal')))).toEqual([])
        await capture(page, `variables-${size}-${theme}`)
      })

      test('backup file can be identified and copied on mobile', async ({ page }) => {
        await page.addInitScript(() => {
          Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText: async (value: string) => { (window as any).__copiedBackup = value } } })
        })
        await page.goto(`${ROOT}/svc_pg/backups`)
        const row = page.getByRole('row').filter({ hasText: '成功' }).first()
        const file = row.getByText(/^berth\/org_harbor\/svc_pg\/.*\.sql\.gz$/).filter({ visible: true })
        await expect(file).toBeVisible()
        await expect(row.getByText(/46 MB/).filter({ visible: true })).toBeVisible()
        const key = await file.innerText()
        await row.getByRole('button', { name: '复制', exact: true }).filter({ visible: true }).click()
        await expect.poll(() => page.evaluate(() => (window as any).__copiedBackup)).toBe(key)
        await capture(page, `backups-${size}-${theme}`)
      })

      test('external access has a visible label', async ({ page }) => {
        await page.goto(`${ROOT}/svc_pg/connection`)
        const section = page.getByTestId('db-external')
        await expect(section.getByText('开启外部访问', { exact: true })).toBeVisible()
        const label = section.getByText('开启外部访问', { exact: true })
        expect((await label.boundingBox())!.width).toBeGreaterThan(50)
        await expect(section.getByRole('switch', { name: '开启外部访问' })).toBeChecked()
        await capture(page, `connection-${size}-${theme}`)
      })

      test('overview leads with real deployment details', async ({ page }) => {
        await page.goto(`${ROOT}/svc_web`)
        const current = page.getByText('当前部署', { exact: true })
        await expect(current).toBeVisible()
        expect((await current.boundingBox())!.y).toBeLessThan(viewport.height)
        await expect(page.locator('main .pearl')).toHaveCount(0)
        await capture(page, `overview-${size}-${theme}`)
      })

      test('pending fork empty state explains approval', async ({ page }) => {
        await page.goto(`${ROOT}/svc_web?env=env_shop_pr45`)
        const empty = page.getByText('还没有部署过', { exact: true }).locator('..')
        await expect(empty).toContainText('来自 fork 的 PR，批准后才会部署；批准前请先看代码')
        await expect(page.getByText('点「部署」把最新代码上线，整个过程不会停机。', { exact: true })).toHaveCount(0)
        await expect(page.getByRole('button', { name: '部署', exact: true })).toBeDisabled()
        await capture(page, `overview-pending-${size}-${theme}`)
      })
    })
  }
}

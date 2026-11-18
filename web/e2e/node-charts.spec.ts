import { test, expect, type Page } from '@playwright/test'
import { nodeChartText as text } from '../src/i18n/node-charts-text'

// The nodes page charts: a status donut with a text legend, cluster and per-node meters coloured
// by threshold, and trends (memory from the stored history, CPU and disk sampled while polling).
const SHOTS = process.env.NODE_CHARTS_SHOTS

async function open(page: Page, lang: 'en' | 'zh', theme: 'light' | 'dark' = 'light') {
  await page.addInitScript(
    ([l, th]) => {
      localStorage.setItem('berth_lang', l)
      localStorage.setItem('berth_theme', th)
    },
    [lang, theme] as const,
  )
  await page.goto('/o/org_harbor/nodes?tab=overview')
}

for (const lang of ['en', 'zh'] as const) {
  test(`${lang}: status donut, legend and threshold meters`, async ({ page }) => {
    const t = text(lang)
    await open(page, lang)
    const summary = page.getByTestId('node-summary')
    // Mock fleet: tokyo-1 and tokyo-2 healthy, home-nas with warnings, singapore-1 offline.
    const donut = summary.getByTestId('node-status-donut')
    await expect(donut).toHaveAttribute('aria-label', t.statusChart(`${t.health.healthy} 2, ${t.health.attention} 1, ${t.health.joining} 0, ${t.health.offline} 1`))
    await expect(donut.locator('circle[data-health]')).toHaveCount(3)
    await expect(summary.getByTestId('node-health-healthy')).toHaveText('2')
    await expect(summary.getByTestId('node-health-offline')).toHaveText('1')
    await expect(summary).toContainText(t.online(3, 4))

    // Cluster usage sums the online nodes; numbers stay readable as text.
    const fleet = page.getByTestId('node-fleet-usage')
    await expect(fleet.getByRole('meter', { name: t.cpu })).toHaveAttribute('aria-valuenow', /^\d+$/)
    await expect(fleet.getByTestId('meter-memory')).toContainText('%')

    const home = page.getByTestId('node-usage-node_home')
    await expect(home.getByTestId('meter-disk')).toHaveAttribute('data-level', 'critical')
    await expect(home.getByRole('meter', { name: t.disk })).toHaveAttribute('aria-valuetext', new RegExp(t.level.critical))
    await expect(page.getByTestId('node-usage-node_tokyo2').getByTestId('meter-disk')).toHaveAttribute('data-level', 'ok')
    await expect(page.getByTestId('node-usage-node_sg1')).toContainText(t.noLive)
    await expect(page.getByTestId('node-usage-node_sg1').getByRole('meter')).toHaveCount(0)

    // Memory has stored history: its trend draws at once, and the breakdown dialog opens from it.
    const tokyo1 = page.getByTestId('node-usage-node_tokyo1')
    await expect(tokyo1.getByTestId('meter-memory').locator('..').getByTestId('sparkline')).toBeVisible()
    await tokyo1.getByRole('button', { name: t.openMemory('tokyo-1') }).click()
    await expect(page.getByRole('dialog').getByTestId('node-memory')).toBeVisible()
  })
}

test('CPU and disk trends build up from polling', async ({ page }) => {
  await page.clock.install()
  const t = text('en')
  await open(page, 'en')
  const row = page.getByTestId('node-usage-node_tokyo1')
  await expect(row.getByTestId('meter-cpu')).toBeVisible()
  await expect(row.getByText(t.collecting).first()).toBeVisible()
  // Two more heartbeats (15 s apart) arrive through the 15 s poll.
  for (let i = 0; i < 2; i++) await page.clock.runFor(15_500)
  await expect(row.getByRole('img', { name: new RegExp(`^${t.cpu} trend`) })).toBeVisible()
  await expect(row.getByRole('img', { name: new RegExp(`^${t.disk} trend`) })).toBeVisible()
})

for (const theme of ['light', 'dark'] as const) {
  test(`mobile ${theme}: charts fit without horizontal scroll`, async ({ page }) => {
    await page.setViewportSize({ width: 375, height: 812 })
    await open(page, 'zh', theme)
    await expect(page.getByTestId('node-usage-node_home')).toBeVisible()
    const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)
    expect(overflow).toBeLessThanOrEqual(0)
    if (SHOTS) await page.screenshot({ path: `${SHOTS}/nodes-mobile-${theme}.png`, fullPage: false })
  })
}

test('desktop screenshots', async ({ page }) => {
  test.skip(!SHOTS, 'set NODE_CHARTS_SHOTS to a directory to capture')
  await page.setViewportSize({ width: 1440, height: 1000 })
  for (const theme of ['light', 'dark'] as const) {
    await open(page, 'en', theme)
    await expect(page.getByTestId('node-usage-node_home')).toBeVisible()
    await page.waitForTimeout(600)
    await page.screenshot({ path: `${SHOTS}/nodes-desktop-${theme}.png`, fullPage: false })
  }
})

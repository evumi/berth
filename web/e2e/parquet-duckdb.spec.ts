import { test, expect } from '@playwright/test'
import path from 'node:path'

const shotDir = process.env.DUCKDB_SHOT_DIR

test('platform telemetry settings displays HLL precision, 100% raw Parquet ingest, and DuckDB plugin', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 960 })
  await page.addInitScript(() => {
    localStorage.setItem('berth_lang', 'zh')
    localStorage.setItem('berth_theme', 'light')
  })
  await page.goto('/o/org_harbor/settings/platform?section=telemetry')

  const root = page.getByTestId('platform-telemetry')
  await expect(root).toBeVisible()
  await expect(page.locator('#telemetry-edge-hll')).toBeVisible()
  await expect(page.getByTestId('platform-telemetry-raw-ingest')).toBeVisible()
  await expect(page.getByTestId('platform-telemetry-duckdb')).toBeVisible()
  await expect(page.getByText(/v2\.0\.1/)).toBeVisible()

  if (shotDir) {
    await page.locator('#telemetry-edge-hll').scrollIntoViewIfNeeded()
    await page.screenshot({ path: path.join(shotDir, 'ui-platform-telemetry-hll.png'), fullPage: false })
    await page.getByTestId('platform-telemetry-raw-ingest').scrollIntoViewIfNeeded()
    await page.screenshot({ path: path.join(shotDir, 'ui-platform-telemetry-raw-duckdb.png'), fullPage: false })
  }
})

test('edge analytics renders cold Parquet archives, DuckDB deep explorer, and compaction', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 960 })
  await page.addInitScript(() => {
    localStorage.setItem('berth_lang', 'zh')
    localStorage.setItem('berth_theme', 'light')
  })
  await page.goto('/o/org_harbor/services/svc_web/analytics')

  const coldCard = page.getByTestId('cold-archive-edge-events')
  await expect(coldCard).toBeVisible()
  const explorer = page.getByTestId('duck-query-edge-events')
  await expect(explorer).toBeVisible()
  await expect(explorer.locator('input[type="date"]')).toHaveCount(0)

  // Execute Summary KPI query via DuckDB Explorer
  await explorer.getByRole('button', { name: '执行 DuckDB 查询' }).click()
  await expect(explorer.getByText('4,612,340')).toBeVisible()

  if (shotDir) {
    await coldCard.scrollIntoViewIfNeeded()
    await coldCard.screenshot({ path: path.join(shotDir, 'ui-edge-duckdb-summary.png') })
  }

  // Switch to Breakdown mode and run query
  await explorer.getByRole('combobox', { name: '分析模式' }).click()
  await page.getByRole('option', { name: '多维 Top 分组' }).click()
  await explorer.getByRole('button', { name: '执行 DuckDB 查询' }).click()
  await expect(explorer.getByText('/products/:id')).toBeVisible()

  if (shotDir) {
    await coldCard.screenshot({ path: path.join(shotDir, 'ui-edge-duckdb-breakdown.png') })
  }

  // Trigger manual compaction of micro-parts
  await coldCard.getByRole('button', { name: '立即合并分片' }).click()
  await expect(coldCard.getByText('已合并').first()).toBeVisible()
})

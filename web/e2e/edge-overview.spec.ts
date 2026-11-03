import { test, expect } from '@playwright/test'

// Edge overview (docs/EDGE-OVERVIEW.md): one row per ingress node with what its edge is doing,
// the cache capacity header, "unknown" for what an older or disconnected agent cannot report,
// and the HTTP cache tab. WAF and geo routing stay on the plugins page.
for (const lang of ['zh', 'en'] as const) {
  test(`${lang}: overview lists ingress nodes with their edge state`, async ({ page }) => {
    await page.addInitScript((l) => localStorage.setItem('berth_lang', l), lang)
    await page.goto('/o/org_harbor/edge?mock=in')
    await expect(page.getByTestId('edge-total-ingress')).toHaveText('3')
    await expect(page.getByTestId('edge-total-connected')).toHaveText('2')
    // Cache capacity sums the reporting nodes against the platform limits.
    const capacity = page.getByTestId('edge-cache-capacity')
    await expect(capacity).toContainText('1934')
    await expect(capacity).toContainText(lang === 'zh' ? '80.0 MiB / 256.0 MiB' : '80.0 MiB of 256.0 MiB')
    await expect(capacity).toContainText(lang === 'zh' ? '384.0 MiB / 2.0 GiB' : '384.0 MiB of 2.0 GiB')
    // A current agent: everything known.
    const tokyo = page.getByTestId('edge-node-node_tokyo1')
    await expect(page.getByTestId('edge-node-state-node_tokyo1')).toHaveText(lang === 'zh' ? '服务中' : 'Serving')
    await expect(page.getByTestId('edge-node-http3-node_tokyo1')).toHaveAttribute('data-state', 'on')
    await expect(page.getByTestId('edge-node-compression-node_tokyo1')).toHaveAttribute('data-state', 'on')
    await expect(page.getByTestId('edge-node-control-node_tokyo1')).toContainText('100.64.0.1:51822')
    await expect(page.getByTestId('edge-node-cache-node_tokyo1')).toContainText(lang === 'zh' ? '命中率 88.9%' : 'Hit rate 88.9%')
    await expect(page.getByTestId('edge-node-waf-node_tokyo1')).toContainText(lang === 'zh' ? '24 小时拦截 37' : '37 blocked in 24 h')
    await expect(page.getByTestId('edge-node-waf-node_tokyo1')).toContainText(lang === 'zh' ? '4 个规则集' : '4 profiles')
    await expect(page.getByTestId('edge-node-geo-node_tokyo1')).toContainText(lang === 'zh' ? '数据库加载于 1 天前' : 'database loaded 1 day ago')
    await expect(page.getByTestId('edge-node-rate-node_tokyo1')).toContainText(lang === 'zh' ? '12 请求/秒' : '12 req/s')
    await expect(tokyo).toContainText('0.4.2')
  })
}

test('older and offline agents show unknown rather than zero', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto('/o/org_harbor/edge?mock=in')
  // osaka-1 is connected on an agent that predates HTTP/3, the cache, the 24 h block count
  // and the geo load time.
  await expect(page.getByTestId('edge-node-state-node_osaka1')).toHaveText('Edge not running')
  await expect(page.getByTestId('edge-node-edge-node_osaka1')).toContainText('port busy')
  await expect(page.getByTestId('edge-node-http3-node_osaka1')).toHaveAttribute('data-state', 'unknown')
  await expect(page.getByTestId('edge-node-http3-node_osaka1')).toHaveText('Unknown')
  await expect(page.getByTestId('edge-node-compression-node_osaka1')).toHaveAttribute('data-state', 'on')
  await expect(page.getByTestId('edge-node-control-node_osaka1')).toContainText('198.51.100.31:50122')
  await expect(page.getByTestId('edge-node-cache-node_osaka1')).toHaveText('Unknown')
  await expect(page.getByTestId('edge-node-waf-node_osaka1')).toContainText('24 h blocks unknown')
  await expect(page.getByTestId('edge-node-waf-node_osaka1')).not.toContainText('profile')
  await expect(page.getByTestId('edge-node-geo-node_osaka1')).toContainText('database load time unknown')
  await expect(page.getByTestId('edge-node-rate-node_osaka1')).toHaveText('Unknown')
  // singapore-1 is offline: nothing live at all.
  await expect(page.getByTestId('edge-node-state-node_sg1')).toHaveText('Offline')
  await expect(page.getByTestId('edge-node-edge-node_sg1')).toHaveText('Unknown')
  await expect(page.getByTestId('edge-node-control-node_sg1')).toHaveText('Unknown')
  await expect(page.getByTestId('edge-node-compression-node_sg1')).toHaveAttribute('data-state', 'unknown')
  await expect(page.getByTestId('edge-node-geo-node_sg1')).toContainText('Offline')
  // Worker nodes are not edge nodes and have no row.
  await expect(page.getByTestId('edge-node-node_tokyo2')).toHaveCount(0)
  await expect(page.getByTestId('edge-node-node_home')).toHaveCount(0)
})

test('the cache tab holds the cache settings and the plugins page keeps WAF and geo', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto('/o/org_harbor/edge?mock=in')
  await expect(page.getByTestId('edge-tab-overview')).toHaveAttribute('aria-current', 'page')
  await expect(page.getByTestId('edge-tabs').getByRole('link')).toHaveCount(2)
  await page.getByTestId('edge-cache-settings-link').click()
  await expect(page).toHaveURL(/\/edge\?tab=cache/)
  await expect(page.getByTestId('edge-tab-cache')).toHaveAttribute('aria-current', 'page')
  await expect(page.locator('#edge-cache-enabled')).toHaveAttribute('aria-checked', 'true')
  await expect(page.getByTestId('edge-cache-nodes')).toContainText('tokyo-1')
  // WAF and geo routing are plugins: not tabs here.
  await expect(page.getByTestId('edge-tab-waf')).toHaveCount(0)
  await expect(page.getByTestId('edge-tab-geo')).toHaveCount(0)
  await page.goto('/o/org_harbor/edge?mock=in&tab=waf')
  await expect(page.getByTestId('edge-overview')).toBeVisible()
  // The plugins page keeps WAF, scripts and geo. Its old cache tab falls back to the default.
  await page.goto('/o/org_harbor/plugins?plugin=waf&mock=in')
  await expect(page.locator('#waf-platform-enabled')).toBeVisible()
  await page.goto('/o/org_harbor/plugins?plugin=cache&mock=in')
  await expect(page.locator('#geo-enabled')).toBeVisible()
  await expect(page.locator('#edge-cache-enabled')).toHaveCount(0)
})

test('members without platform admin see the admin-only note', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto('/o/org_harbor/edge?mock=in&admin=0')
  await expect(page.getByText('Only platform administrators')).toBeVisible()
})

// The Traffic block: a flow canvas per overview that reports its state, so the picture can be
// checked without reading pixels. tokyo-1 serves at 12 req/s (live), osaka-1 has no running
// edge and singapore-1 is offline (nothing moves on their lanes).
test('the traffic flow runs at the nodes\' rates and pauses on demand', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto('/o/org_harbor/edge?mock=in')
  const canvas = page.getByTestId('edge-flow-canvas')
  await expect(canvas).toHaveAttribute('data-flow-state', 'live')
  await expect(page.getByTestId('edge-flow-rate-node_tokyo1')).toHaveText('Traefik · 12 req/s')
  await expect(page.getByTestId('edge-flow-rate-node_osaka1')).toHaveText('Edge not running')
  await expect(page.getByTestId('edge-flow-rate-node_sg1')).toHaveText('Offline')
  await expect(page.getByTestId('edge-flow')).toContainText('Cache hits 89%')
  await expect(page.getByTestId('edge-flow')).toContainText('WAF blocks 37')
  const toggle = page.getByTestId('edge-flow-toggle')
  await toggle.click()
  await expect(toggle).toHaveAttribute('aria-pressed', 'false')
  await expect(canvas).toHaveAttribute('data-flow-state', 'paused')
  await toggle.click()
  await expect(canvas).toHaveAttribute('data-flow-state', 'live')
})

test('the traffic flow is a static picture under reduced motion', async ({ page }) => {
  await page.emulateMedia({ reducedMotion: 'reduce' })
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'zh'))
  await page.goto('/o/org_harbor/edge?mock=in')
  await expect(page.getByTestId('edge-flow-canvas')).toHaveAttribute('data-flow-state', 'reduced')
  await expect(page.getByTestId('edge-flow')).toContainText('已按系统设置关闭动画')
  await expect(page.getByTestId('edge-flow-toggle')).toBeHidden()
})

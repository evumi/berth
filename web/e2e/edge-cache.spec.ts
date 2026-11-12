import { test, expect } from '@playwright/test'

// Edge HTTP response cache (docs/EDGE-CACHE.md): the Edge page cache tab, the service switch
// and purge button, and the node page hit rate.
for (const lang of ['zh', 'en'] as const) {
  test(`${lang}: platform cache settings save and show node stats`, async ({ page }) => {
    await page.addInitScript((l) => localStorage.setItem('berth_lang', l), lang)
    await page.goto('/o/org_harbor/edge?tab=cache&mock=in')
    const enabled = page.locator('#edge-cache-enabled')
    await expect(enabled).toHaveAttribute('aria-checked', 'true')
    const nodes = page.getByTestId('edge-cache-nodes')
    await expect(nodes).toContainText('tokyo-1')
    await expect(nodes).toContainText(lang === 'zh' ? '命中率 88.9%' : 'Hit rate 88.9%')
    await expect(nodes).toContainText('80.0 MiB')
    await page.locator('#edge-cache-memory_mb').fill('8')
    await page.getByRole('button', { name: lang === 'zh' ? '保存' : 'Save', exact: true }).click()
    await expect(page.locator('#edge-cache-memory_mb')).toHaveAttribute('aria-invalid', 'true')
    await page.locator('#edge-cache-memory_mb').fill('512')
    await page.locator('#edge-cache-disk_mb').fill('0')
    await enabled.click()
    await page.getByRole('button', { name: lang === 'zh' ? '保存' : 'Save', exact: true }).click()
    await expect(page.getByText(lang === 'zh' ? '设置已保存' : 'Settings saved')).toBeVisible()
    await expect(nodes).toContainText(lang === 'zh' ? '节点上已关闭' : 'Off on this node')
    // The saved view came back from the mock with the new values.
    await expect(page.locator('#edge-cache-memory_mb')).toHaveValue('512')
    await expect(page.locator('#edge-cache-disk_mb')).toHaveValue('0')
    await expect(enabled).toHaveAttribute('aria-checked', 'false')
  })
}

test('service cache switch and purge button', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto('/o/org_harbor/services/svc_web/settings?mock=in&tab=networking')
  const sw = page.locator('#edge-cache-service')
  await expect(sw).toHaveAttribute('aria-checked', 'true')
  await sw.click()
  await expect(sw).toHaveAttribute('aria-checked', 'false')
  await expect(page.getByText('Settings saved')).toBeVisible()
  // An invalid prefix disables the button; a valid one purges and reports the hostnames.
  const purge = page.getByRole('button', { name: 'Purge cache', exact: true })
  await page.locator('#edge-cache-prefix').fill('img/')
  await expect(purge).toBeDisabled()
  await page.locator('#edge-cache-prefix').fill('/img/')
  await purge.click()
  // The mock answers 202 with svc_web's two hostnames only for a valid prefix.
  await expect(page.getByText('Purge sent to the ingress nodes for 2 hostnames')).toBeVisible()
})

test('node page shows the cache hit rate of ingress nodes', async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('berth_lang', 'en'))
  await page.goto('/o/org_harbor/nodes?mock=in')
  const row = page.getByTestId('node-cache-node_tokyo1').first()
  await expect(row).toContainText('Hit rate 88.9%')
  await expect(row).toContainText('80.0 MiB + 384.0 MiB')
  // A worker and an ingress node without a report carry no cache row.
  await expect(page.getByTestId('node-cache-node_tokyo2')).toHaveCount(0)
  await expect(page.getByTestId('node-cache-node_sg1')).toHaveCount(0)
})
